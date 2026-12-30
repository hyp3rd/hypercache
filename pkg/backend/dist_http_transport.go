package backend

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"
	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// DistHTTPTransport implements DistTransport over HTTP JSON.
type DistHTTPTransport struct {
	client    *http.Client
	baseURLFn func(nodeID string) (string, bool)
	// respBodyLimit caps response bodies so a malicious or compromised
	// peer cannot OOM the requester via a giant response. <=0 disables.
	respBodyLimit int64
	// auth (zero-value = disabled) decorates outgoing requests with a
	// bearer token or custom signing function. Server-side validation
	// lives on distHTTPServer; the two share the same DistHTTPAuth
	// struct when constructed via NewDistHTTPTransportWithAuth.
	auth DistHTTPAuth
	// compressionThreshold is the body-size byte threshold above
	// which Set request bodies are gzip-compressed. <=0 disables —
	// matches the pre-Phase-B wire format byte-for-byte.
	compressionThreshold int
	// gzipWriters recycles compressors. A gzip.Writer carries about a
	// megabyte of state, far more than the bodies it is used on, so one
	// per request made compression cost more memory than it saved
	// bandwidth.
	gzipWriters sync.Pool
	// scheme is how a peer known only by its address is dialed (Join):
	// https when the transport carries a TLS configuration, http
	// otherwise. Peers known by ID go through baseURLFn.
	scheme string
	// values is how this node writes and reads the values that have no
	// wire tag of their own. Its zero value sends them as plain JSON.
	values wireValues
}

const statusThreshold = 300

// errBodySnippetBytes caps how much of a peer's error body is quoted in
// the error returned to callers.
const errBodySnippetBytes = 512

// Peer connection pool sizing. Every node talks to a small, fixed set of
// peers and sends each of them a steady stream of small requests, so the
// pool keeps many warm connections per peer. net/http's default of two
// idle connections per host makes a busy node redial constantly.
const (
	peerMaxIdleConnsPerHost = 128
	peerDialTimeout         = 3 * time.Second
	peerKeepAlive           = 30 * time.Second
	peerTLSHandshakeTimeout = 5 * time.Second
	// peerIdleFraction keeps client connections idle for less time than
	// the server does (3/4 of its idle timeout), so the client drops an
	// idle connection before the server closes it under a request.
	peerIdleNumerator   = 3
	peerIdleDenominator = 4
)

var (
	errGetResponseWithoutItem = ewrap.New("forward get: response marked found carries no item")
	errEmptyPeerAddress       = ewrap.New("join: empty peer address")
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
)

// newPeerHTTPClient builds the HTTP client the dist transport uses to
// talk to peers. It owns its transport instead of borrowing the
// process-wide default: peers are dialed directly (an ambient HTTP_PROXY
// must not capture cluster traffic), redirects are never followed (a
// redirect would resend the peer credential somewhere else), and the
// connection pool is sized for node-to-node traffic.
func newPeerHTTPClient(limits DistHTTPLimits) *http.Client {
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: peerDialTimeout, KeepAlive: peerKeepAlive}).DialContext,
		MaxIdleConnsPerHost: peerMaxIdleConnsPerHost,
		IdleConnTimeout:     limits.IdleTimeout * peerIdleNumerator / peerIdleDenominator,
		TLSHandshakeTimeout: peerTLSHandshakeTimeout,
		// The dist HTTP server is fiber+fasthttp, which speaks HTTP/1.1
		// only. An empty TLSNextProto map stops the client from
		// negotiating h2 and then failing on the first response.
		ForceAttemptHTTP2: false,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
	}

	if limits.TLSConfig != nil {
		tlsConf := limits.TLSConfig.Clone()
		if len(tlsConf.NextProtos) == 0 {
			tlsConf.NextProtos = []string{"http/1.1"}
		}

		transport.TLSClientConfig = tlsConf
	}

	return &http.Client{
		Timeout:   limits.ClientTimeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// NewDistHTTPTransport constructs a DistHTTPTransport with the given timeout and
// nodeID->baseURL resolver. Timeout <=0 defaults to defaultDistHTTPClientTimeout.
// Response bodies are bounded by defaultDistHTTPResponseLimit; use
// NewDistHTTPTransportWithLimits to override.
func NewDistHTTPTransport(timeout time.Duration, resolver func(string) (string, bool)) *DistHTTPTransport {
	if timeout <= 0 {
		timeout = defaultDistHTTPClientTimeout
	}

	return &DistHTTPTransport{
		client:        newPeerHTTPClient(DistHTTPLimits{ClientTimeout: timeout}.withDefaults()),
		baseURLFn:     resolver,
		respBodyLimit: defaultDistHTTPResponseLimit,
		scheme:        schemeHTTP,
	}
}

// NewDistHTTPTransportWithLimits is the explicit-limits variant. Use it when
// the caller needs to raise/lower the response-body cap or align the client
// timeout with custom DistHTTPLimits applied to the server.
func NewDistHTTPTransportWithLimits(limits DistHTTPLimits, resolver func(string) (string, bool)) *DistHTTPTransport {
	return NewDistHTTPTransportWithAuth(limits, DistHTTPAuth{}, resolver)
}

// NewDistHTTPTransportWithAuth combines explicit limits and auth policy in
// a single constructor. DistMemory uses this when WithDistHTTPAuth is set
// so the auto-created HTTP client signs requests with the same token the
// server validates against.
//
// If limits.TLSConfig is non-nil, the underlying http.Transport is
// configured with the same *tls.Config used by the server, so client
// connections to peer https:// endpoints handshake against the same
// roots and certificates.
func NewDistHTTPTransportWithAuth(limits DistHTTPLimits, auth DistHTTPAuth, resolver func(string) (string, bool)) *DistHTTPTransport {
	limits = limits.withDefaults()

	scheme := schemeHTTP
	if limits.TLSConfig != nil {
		scheme = schemeHTTPS
	}

	return &DistHTTPTransport{
		client:               newPeerHTTPClient(limits),
		baseURLFn:            resolver,
		respBodyLimit:        limits.ResponseLimit,
		auth:                 auth,
		compressionThreshold: limits.CompressionThreshold,
		scheme:               scheme,
	}
}

// drainBody consumes any remaining bytes (so the connection can be reused
// from the keep-alive pool) and closes the body. Centralizes the drain+close
// pattern so each call site stays a one-line defer. Errors are intentionally
// dropped — the connection is being recycled either way.
func drainBody(body io.ReadCloser) {
	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()
}

// readAndUnmarshal reads the entire bounded body into memory, then
// json.Unmarshals it into dst. We pre-read so that an *http.MaxBytesError
// from the limited body surfaces cleanly to the caller — the goccy/go-json
// streaming decoder swallows it as io.EOF / "unexpected end of JSON input",
// which would mask the real "peer sent too much" failure mode behind a
// generic parse error. Read cost is bounded by respBodyLimit.
func readAndUnmarshal(body io.Reader, dst any) error {
	buf, err := io.ReadAll(body)
	if err != nil {
		return ewrap.Wrap(err, "read response body")
	}

	err = json.Unmarshal(buf, dst)
	if err != nil {
		return ewrap.Wrap(err, "unmarshal response body")
	}

	return nil
}

const (
	errMsgNewRequest = "new request"
	errMsgDoRequest  = "do request"
)

// SetSerializer makes the transport send the values that have no wire
// tag of their own through serializer, and restore with it the ones it
// receives. A nil serializer goes back to plain JSON.
//
// The transport a node creates for itself follows WithDistSerializer.
// This method is for a transport built by the caller and handed over
// with WithDistTransport, whose configuration is the caller's: give it
// the serializer of the node it serves, before the node uses it.
func (t *DistHTTPTransport) SetSerializer(serializer Serializer) {
	t.values = wireValues{serializer: serializer}
}

// ForwardSet sends a Set/Replicate request to a remote node.
func (t *DistHTTPTransport) ForwardSet(ctx context.Context, nodeID string, item *cache.Item, replicate bool) error {
	wire, err := t.values.toWireItem(item)
	if err != nil {
		return err
	}

	reqBody := httpSetRequest{wireItem: wire, Replicate: replicate}

	payloadBytes, err := json.Marshal(&reqBody)
	if err != nil {
		return ewrap.Wrap(err, "marshal set request")
	}

	reqBodyReader, gzipped, err := t.maybeGzip(payloadBytes)
	if err != nil {
		return ewrap.Wrap(err, "gzip set body")
	}

	// prefer canonical endpoint; legacy /internal/cache/set still served
	hreq, err := t.newNodeRequest(ctx, http.MethodPost, nodeID, "/internal/set", nil, reqBodyReader)
	if err != nil {
		return ewrap.Wrap(err, errMsgNewRequest)
	}

	hreq.Header.Set("Content-Type", "application/json")

	if gzipped {
		hreq.Header.Set("Content-Encoding", "gzip")
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return err
	}

	body := t.limitedBody(resp)
	defer drainBody(body)

	if resp.StatusCode == http.StatusNotFound {
		return sentinel.ErrBackendNotFound
	}

	refused := notOwnerOrNil(resp.StatusCode)
	if refused != nil {
		return refused
	}

	if resp.StatusCode >= statusThreshold {
		// Keep only the head of the body: it ends up in logs and spans.
		errBody, rerr := io.ReadAll(io.LimitReader(body, errBodySnippetBytes))
		if rerr != nil {
			return ewrap.Wrap(rerr, "read error body")
		}

		return ewrap.Newf("forward set status %d body %s", resp.StatusCode, string(errBody))
	}

	return nil
}

// ForwardGet fetches a single item from a remote node.
func (t *DistHTTPTransport) ForwardGet(ctx context.Context, nodeID, key string) (*cache.Item, bool, error) {
	// prefer canonical endpoint
	hreq, err := t.newNodeRequest(ctx, http.MethodGet, nodeID, "/internal/get", url.Values{
		"key": {key},
	}, nil)
	if err != nil {
		return nil, false, ewrap.Wrap(err, errMsgNewRequest)
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return nil, false, err
	}

	body := t.limitedBody(resp)
	defer drainBody(body)

	switch resp.StatusCode {
	case http.StatusOK:
		return t.values.decodeGetBody(body, key)
	case http.StatusNotFound:
		return nil, false, sentinel.ErrBackendNotFound
	case http.StatusServiceUnavailable:
		return nil, false, sentinel.ErrNodeCatchingUp
	default:
		return nil, false, ewrap.Newf("forward get status %d", resp.StatusCode)
	}
}

// decodeGetBody decodes an internal read response in one pass: a live
// item (found), a tombstone (not found, item-shaped marker carrying the
// delete's stamp), or nothing.
func (v wireValues) decodeGetBody(r io.Reader, key string) (*cache.Item, bool, error) {
	var resp httpGetResponseIn

	err := readAndUnmarshal(r, &resp)
	if err != nil {
		return nil, false, err
	}

	if !resp.Found {
		if resp.Tombstone != nil {
			return tombstoneItem(key, writeStamp{version: resp.Tombstone.Version, origin: resp.Tombstone.Origin}), false, nil
		}

		return nil, false, nil
	}

	if resp.Item == nil {
		return nil, false, errGetResponseWithoutItem
	}

	item, err := v.toItem(resp.Item, time.Now(), true)
	if err != nil {
		return nil, false, err
	}

	return item, true, nil
}

// ForwardRemove propagates a versioned delete to a remote node.
func (t *DistHTTPTransport) ForwardRemove(
	ctx context.Context,
	nodeID, key string,
	version uint64,
	origin string,
	replicate bool,
) error {
	// prefer canonical endpoint
	hreq, err := t.newNodeRequest(ctx, http.MethodDelete, nodeID, "/internal/del", url.Values{
		"key":       {key},
		"replicate": {strconv.FormatBool(replicate)},
		"version":   {strconv.FormatUint(version, 10)},
		"origin":    {origin},
	}, nil)
	if err != nil {
		return ewrap.Wrap(err, errMsgNewRequest)
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return err
	}

	defer drainBody(t.limitedBody(resp))

	if resp.StatusCode == http.StatusNotFound {
		return sentinel.ErrBackendNotFound
	}

	refused := notOwnerOrNil(resp.StatusCode)
	if refused != nil {
		return refused
	}

	if resp.StatusCode >= statusThreshold {
		return ewrap.Newf("forward remove status %d", resp.StatusCode)
	}

	return nil
}

// Health probes a remote node on its peer-liveness route and checks that
// the node that answered is the one asked for. The route answers while
// the node drains, so a node on its way out is not reported as failing.
func (t *DistHTTPTransport) Health(ctx context.Context, nodeID string) error {
	hreq, err := t.newNodeRequest(ctx, http.MethodGet, nodeID, "/internal/ping", nil, nil)
	if err != nil {
		return ewrap.Wrap(err, errMsgNewRequest)
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return err
	}

	body := t.limitedBody(resp)
	defer drainBody(body)

	if resp.StatusCode == http.StatusNotFound {
		// A node running a release without the ping route: fall back to
		// the route it does serve.
		return t.legacyHealth(ctx, nodeID)
	}

	if resp.StatusCode >= statusThreshold {
		return ewrap.Newf("ping status %d", resp.StatusCode)
	}

	var ping httpPingResponse

	err = readAndUnmarshal(body, &ping)
	if err != nil {
		return err
	}

	if ping.ID != "" && ping.ID != nodeID {
		return ewrap.Newf("ping: node %q answered at the address of %q", ping.ID, nodeID)
	}

	return nil
}

// IndirectHealth asks the relay node to probe the target on this
// caller's behalf. The dist HTTP server's `/internal/probe?target=<id>`
// endpoint runs a Health() call on its own transport and returns 200 if
// the target is reachable from the relay's vantage point. Used by the
// SWIM indirect-probe path to filter caller-side network blips before
// marking a peer suspect.
func (t *DistHTTPTransport) IndirectHealth(ctx context.Context, relayNodeID, targetNodeID string) error {
	hreq, err := t.newNodeRequest(ctx, http.MethodGet, relayNodeID, "/internal/probe",
		url.Values{"target": []string{targetNodeID}}, nil)
	if err != nil {
		return ewrap.Wrap(err, errMsgNewRequest)
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return err
	}

	defer drainBody(t.limitedBody(resp))

	if resp.StatusCode == http.StatusNotFound {
		return sentinel.ErrBackendNotFound
	}

	if resp.StatusCode >= statusThreshold {
		return ewrap.Newf("indirect probe status %d", resp.StatusCode)
	}

	return nil
}

// Gossip sends the members to the target's `/internal/gossip` route and
// returns the members the target answers with.
func (t *DistHTTPTransport) Gossip(ctx context.Context, targetNodeID string, members []GossipMember) ([]GossipMember, error) {
	base, err := t.nodeBase(targetNodeID)
	if err != nil {
		return nil, ewrap.Wrap(err, errMsgNewRequest)
	}

	return t.exchangeMembers(ctx, base, members)
}

// Join is Gossip sent to an address instead of a known member.
func (t *DistHTTPTransport) Join(ctx context.Context, address string, members []GossipMember) ([]GossipMember, error) {
	if address == "" {
		return nil, errEmptyPeerAddress
	}

	base, err := parseBaseURL(t.scheme+"://"+address, address)
	if err != nil {
		return nil, ewrap.Wrap(err, errMsgNewRequest)
	}

	return t.exchangeMembers(ctx, base, members)
}

// Sync posts one anti-entropy step to the node's `/internal/sync` route.
func (t *DistHTTPTransport) Sync(ctx context.Context, nodeID string, req *SyncRequest) (*SyncResponse, error) {
	payload, err := json.Marshal(t.values.toWireSyncRequest(req))
	if err != nil {
		return nil, ewrap.Wrap(err, "marshal sync request")
	}

	hreq, err := t.newNodeRequest(ctx, http.MethodPost, nodeID, "/internal/sync", nil, bytes.NewReader(payload))
	if err != nil {
		return nil, ewrap.Wrap(err, errMsgNewRequest)
	}

	hreq.Header.Set("Content-Type", "application/json")

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return nil, err
	}

	body := t.limitedBody(resp)
	defer drainBody(body)

	if resp.StatusCode == http.StatusNotFound {
		return nil, sentinel.ErrBackendNotFound
	}

	if resp.StatusCode >= statusThreshold {
		errBody, _ := io.ReadAll(io.LimitReader(body, errBodySnippetBytes))

		return nil, ewrap.Newf("sync %s status %d body %s", req.Op, resp.StatusCode, string(errBody))
	}

	var wire httpSyncResponseIn

	err = readAndUnmarshal(body, &wire)
	if err != nil {
		return nil, err
	}

	return t.values.toSyncResponse(&wire, time.Now())
}

// ListKeys asks a node for one page of its matching keys: the ones that
// sort after `after`, at most limit of them. The node filters, orders
// and cuts the page itself (`GET /internal/keys/after`), so one call
// carries one page whatever the node holds.
//
// A node of an earlier version does not serve the route and answers 404;
// the caller reports it among the nodes that did not answer.
func (t *DistHTTPTransport) ListKeys(ctx context.Context, nodeID, pattern, after string, limit int) (KeyPage, error) {
	query := url.Values{"limit": {strconv.Itoa(limit)}}

	if after != "" {
		query.Set("after", after)
	}

	if pattern != "" {
		query.Set("q", pattern)
	}

	hreq, err := t.newNodeRequest(ctx, http.MethodGet, nodeID, "/internal/keys/after", query, nil)
	if err != nil {
		return KeyPage{}, ewrap.Wrap(err, errMsgNewRequest)
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return KeyPage{}, err
	}

	respBody := t.limitedBody(resp)
	defer drainBody(respBody)

	if resp.StatusCode >= statusThreshold {
		return KeyPage{}, ewrap.Newf("list keys status %d", resp.StatusCode)
	}

	var page httpKeyPage

	unmarshalErr := readAndUnmarshal(respBody, &page)
	if unmarshalErr != nil {
		return KeyPage{}, unmarshalErr
	}

	return KeyPage(page), nil
}

// httpKeyPage is a KeyPage on the wire.
type httpKeyPage struct {
	Keys    []string `json:"keys"`
	More    bool     `json:"more,omitempty"`
	Primary int      `json:"primary"`
}

// limitedBody wraps resp.Body so reads beyond respBodyLimit return
// *http.MaxBytesError. Returns the original body when the limit is <=0.
func (t *DistHTTPTransport) limitedBody(resp *http.Response) io.ReadCloser {
	if t.respBodyLimit <= 0 {
		return resp.Body
	}

	return http.MaxBytesReader(nil, resp.Body, t.respBodyLimit)
}

// maybeGzip returns a reader for the request body and a boolean
// indicating whether the body was gzip-compressed. Compression
// applies when compressionThreshold > 0 and the payload exceeds it.
// Below the threshold the original bytes round-trip unchanged. Errors
// come only from the gzip writer (which closes around an in-memory
// buffer, so they are practically impossible) — propagated for
// completeness.
func (t *DistHTTPTransport) maybeGzip(payload []byte) (io.Reader, bool, error) {
	if t.compressionThreshold <= 0 || len(payload) <= t.compressionThreshold {
		return bytes.NewReader(payload), false, nil
	}

	buf := bytes.NewBuffer(make([]byte, 0, len(payload)/gzipSizeGuess))

	gz, pooled := t.gzipWriters.Get().(*gzip.Writer)
	if pooled {
		gz.Reset(buf)
	} else {
		gz = gzip.NewWriter(buf)
	}

	defer t.gzipWriters.Put(gz)

	_, writeErr := gz.Write(payload)
	if writeErr != nil {
		return nil, false, ewrap.Wrap(writeErr, "gzip write")
	}

	closeErr := gz.Close()
	if closeErr != nil {
		return nil, false, ewrap.Wrap(closeErr, "gzip close")
	}

	return buf, true, nil
}

// gzipSizeGuess sizes the output buffer of a compressed body at a
// fraction of its input: JSON bodies usually shrink by more, and a body
// that does not just grows the buffer.
const gzipSizeGuess = 4

// nodeBase returns the base URL of a member, as resolved by the
// transport's resolver.
func (t *DistHTTPTransport) nodeBase(nodeID string) (*url.URL, error) {
	if t == nil || t.baseURLFn == nil {
		return nil, errNoTransport
	}

	base, ok := t.baseURLFn(nodeID)
	if !ok {
		return nil, sentinel.ErrBackendNotFound
	}

	return parseBaseURL(base, nodeID)
}

// parseBaseURL parses and checks a peer's base URL. label names the peer
// in the error.
func parseBaseURL(base, label string) (*url.URL, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return nil, ewrap.Wrap(err, "parse base url")
	}

	if !parsed.IsAbs() || parsed.Host == "" {
		return nil, ewrap.Newf("invalid base url for node %q", label)
	}

	switch strings.ToLower(parsed.Scheme) {
	case schemeHTTP, schemeHTTPS:
	default:
		return nil, ewrap.Newf("unsupported base url scheme %q", parsed.Scheme)
	}

	return parsed, nil
}

func (t *DistHTTPTransport) newNodeRequest(
	ctx context.Context,
	method, nodeID, endpointPath string,
	query url.Values,
	body io.Reader,
) (*http.Request, error) {
	base, err := t.nodeBase(nodeID)
	if err != nil {
		return nil, err
	}

	return t.newRequest(ctx, method, base, endpointPath, query, body)
}

// newRequest builds a signed request for endpointPath under base. The
// base URL is parsed once by the caller and extended in place; the
// request is created without a URL and given the finished one, so the
// address is not serialized and parsed again on every call.
func (t *DistHTTPTransport) newRequest(
	ctx context.Context,
	method string,
	base *url.URL,
	endpointPath string,
	query url.Values,
	body io.Reader,
) (*http.Request, error) {
	target := *base

	target.Path = strings.TrimRight(base.Path, "/") + endpointPath
	target.RawPath = ""

	if len(query) > 0 {
		target.RawQuery = query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, "", body)
	if err != nil {
		return nil, ewrap.Wrap(err, "create new request")
	}

	req.URL = &target

	err = t.auth.sign(req)
	if err != nil {
		return nil, ewrap.Wrap(err, "sign request")
	}

	return req, nil
}

// exchangeMembers posts members to the gossip route under base and
// returns the peer's reply. A peer running a release that only accepts
// gossip answers with an empty body, which reads as no members.
func (t *DistHTTPTransport) exchangeMembers(ctx context.Context, base *url.URL, members []GossipMember) ([]GossipMember, error) {
	payload, err := json.Marshal(members)
	if err != nil {
		return nil, ewrap.Wrap(err, "marshal gossip payload")
	}

	hreq, err := t.newRequest(ctx, http.MethodPost, base, "/internal/gossip", nil, bytes.NewReader(payload))
	if err != nil {
		return nil, ewrap.Wrap(err, errMsgNewRequest)
	}

	hreq.Header.Set("Content-Type", "application/json")

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return nil, err
	}

	body := t.limitedBody(resp)
	defer drainBody(body)

	if resp.StatusCode == http.StatusNotFound {
		return nil, sentinel.ErrBackendNotFound
	}

	if resp.StatusCode >= statusThreshold {
		return nil, ewrap.Newf("gossip status %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, ewrap.Wrap(err, "read gossip reply")
	}

	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}

	var reply []GossipMember

	err = json.Unmarshal(raw, &reply)
	if err != nil {
		return nil, ewrap.Wrap(err, "unmarshal gossip reply")
	}

	return reply, nil
}

// legacyHealth probes the load-balancer health route. It answers 503
// while the node drains, which for liveness still means the node is up.
func (t *DistHTTPTransport) legacyHealth(ctx context.Context, nodeID string) error {
	hreq, err := t.newNodeRequest(ctx, http.MethodGet, nodeID, "/health", nil, nil)
	if err != nil {
		return ewrap.Wrap(err, errMsgNewRequest)
	}

	resp, err := t.doTrusted(hreq)
	if err != nil {
		return err
	}

	defer drainBody(t.limitedBody(resp))

	switch resp.StatusCode {
	case http.StatusOK, http.StatusServiceUnavailable:
		return nil
	case http.StatusNotFound:
		return sentinel.ErrBackendNotFound
	default:
		return ewrap.Newf("health status %d", resp.StatusCode)
	}
}

func (t *DistHTTPTransport) doTrusted(hreq *http.Request) (*http.Response, error) {
	// URL is built from the internal cluster resolver and scheme/host validated in newNodeRequest.
	resp, err := t.client.Do(hreq) // #nosec G704 -- trusted cluster node URL, not user-supplied arbitrary endpoint
	if err != nil {
		return nil, ewrap.Wrap(withoutQuery(err), errMsgDoRequest)
	}

	return resp, nil
}

// withoutQuery returns err with the query string cut from the URL that
// net/http reports a failed request with. Reads and deletes carry the
// key there, and a cache key is often a session or user identifier:
// it must not travel on into logs and traces with the error. The cause
// and the peer's address stay.
func withoutQuery(err error) error {
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}

	path, _, cut := strings.Cut(urlErr.URL, "?")
	if !cut {
		return err
	}

	return &url.Error{Op: urlErr.Op, URL: path, Err: urlErr.Err}
}

// closeIdleConnections releases the pooled peer connections. Called when
// the owning node stops.
func (t *DistHTTPTransport) closeIdleConnections() {
	t.client.CloseIdleConnections()
}
