package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"time"
)

const (
	// defaultHTTPTimeout bounds one attempt against one endpoint when
	// the client owns its HTTP client. It is long for a cache command
	// on purpose: the caller's context is what bounds a call, and this
	// only keeps a goroutine from waiting on a silent node forever.
	defaultHTTPTimeout = 10 * time.Second

	// Connection pool of the client's own transport. The client talks
	// to a handful of nodes and its callers overlap, so each node gets
	// room for one idle connection per concurrent caller: with the
	// net/http default of two per host, every burst above two callers
	// dials and then discards a connection per request.
	poolIdleConnsPerHost = 256
	poolIdleConns        = 1024
	// poolIdleTimeout is shorter than the server's keep-alive timeout
	// (60 s), so the client retires an idle connection before the
	// server can close it under a request that is being written.
	poolIdleTimeout = 45 * time.Second
	// poolDialTimeout bounds a connection attempt. Nodes sit on the
	// same network as their clients; one that has not accepted within
	// this is better skipped than waited for.
	poolDialTimeout   = 5 * time.Second
	poolDialKeepAlive = 30 * time.Second

	// errBodyLimit caps how much of a non-2xx body is read. The
	// server's envelope is a few hundred bytes; anything longer is some
	// other system's error page.
	errBodyLimit = 64 << 10
	// errMessageLimit caps how much of a body that is not the envelope
	// ends up in StatusError.Message.
	errMessageLimit = 256
	// drainLimit is how much unread response the client swallows to
	// hand a connection back to the pool instead of closing it.
	drainLimit = 256 << 10
	// preallocLimit is the largest response the client sizes a buffer
	// for from the Content-Length alone. Past it the buffer grows with
	// the bytes that actually arrive, so a wrong or hostile length
	// cannot reserve memory by itself.
	preallocLimit = 16 << 20
	// readWindow is how much of a preallocated buffer one read fills.
	readWindow = 32 << 10
	// inlinePlan is the number of endpoints a call can line up without
	// allocating.
	inlinePlan = 16

	// scatterFactor and scatterFold mix the bits of the number a retry
	// wait is spread by: an odd multiplier that carries a change in a low
	// bit into every higher one, and a shift that folds the high half
	// back over the low one.
	scatterFactor = 0x2545F4914F6CDD1D
	scatterFold   = 32

	contentTypeJSON  = "application/json"
	contentTypeBytes = "application/octet-stream"

	headerAuthorization = "Authorization"
	headerContentType   = "Content-Type"
	headerAccept        = "Accept"
	headerLocation      = "Location"
	// headerIdempotent marks a request net/http may resend by itself
	// when a reused connection turns out to be dead. Set to an empty
	// value list, it is honored without being written on the wire.
	headerIdempotent = "X-Idempotency-Key"
)

// request describes one API call, independent of the endpoint that ends
// up serving it.
type request struct {
	method string
	// path is the route with its query string, starting with a slash.
	path string
	// body is sent when hasBody is set; an empty body is still a body.
	body        []byte
	hasBody     bool
	contentType string
	accept      string
	// key, when set, sends the request to the nodes that own it first.
	key string
	// preferred, when set, is the endpoint to ask first, and takes the
	// place of key: a request for several keys cannot name one, so the
	// caller works out where it goes.
	preferred *endpoint
	// idempotent says that delivering the request twice leaves the
	// cluster as delivering it once does. Only such a request goes to
	// another endpoint after a failure that may have reached the first.
	idempotent bool
	// discard drops the response body instead of returning it.
	discard bool
	// maxBody caps the response body; zero means no cap.
	maxBody int64
	// inspect, when set, vets the body of a 2xx answer. An error it
	// returns is treated as that endpoint's answer.
	inspect func(body []byte) error
}

// newTransport returns the transport of a client that owns its HTTP
// client: net/http's defaults with a pool sized for this workload.
func newTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: poolDialTimeout, KeepAlive: poolDialKeepAlive}

	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          poolIdleConns,
		MaxIdleConnsPerHost:   poolIdleConnsPerHost,
		IdleConnTimeout:       poolIdleTimeout,
		TLSHandshakeTimeout:   poolDialTimeout,
		ExpectContinueTimeout: time.Second,
	}
}

// refuseRedirect makes the HTTP client hand a redirect back as the
// response instead of following it.
func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// do sends req to the cluster and returns the body of the answer.
//
// It walks the endpoints in the order plan gives, skipping the ones that
// failed recently while others remain, and stops at the first answer
// that settles the call: a success, or a failure every endpoint would
// repeat. When a whole walk ends without such an answer it waits and
// walks again, as often as the retry setting allows. When the caller's
// context ends, the call ends with it.
//
// The walk over the endpoints in good standing is written out here and
// not in a function of its own. Nearly every call is served by the first
// endpoint it asks, and one more call on the way there was 10 ns in the
// benchmarks, a hundredth of all the client does for a Get.
func (c *Client) do(ctx context.Context, req *request) ([]byte, error) {
	err := c.ready(ctx)
	if err != nil {
		return nil, err
	}

	auth, err := c.authorization(ctx)
	if err != nil {
		return nil, err
	}

	for retry := 0; ; retry++ {
		var (
			planBuf, lateBuf [inlinePlan]*endpoint
			failures         []error
		)

		plan := c.view.Load().plan(req, c.nextRotation(), planBuf[:0])
		resting := lateBuf[:0]

		for i, ep := range plan {
			verdict := ep.admit(&c.clock)
			if verdict == admitDown {
				resting = append(resting, ep)

				continue
			}

			// A probe may not take the whole call with it while another
			// endpoint could still serve it.
			limited := verdict == admitProbe && (i < len(plan)-1 || len(resting) > 0)

			body, settled, attemptErr := c.attempt(ctx, ep, req, auth, limited)
			if settled {
				return body, attemptErr
			}

			failures = append(failures, attemptErr)
		}

		body, settled, lastErr := c.lastResort(ctx, req, auth, resting, failures, retry)
		if settled {
			return body, lastErr
		}
	}
}

// lastResort is what a walk comes to when no endpoint in good standing
// served the call; failures holds what each of those answered. The
// endpoints that were skipped are tried all the same: the reason they
// were skipped may be over. When one of them settles the call,
// lastResort returns its answer and true.
//
// When none does, every endpoint has failed the call. The call then
// either ends, and lastResort returns its error and true, or may walk
// again, and lastResort returns false once it has waited for that. retry
// counts the walks that came before this one.
func (c *Client) lastResort(
	ctx context.Context,
	req *request,
	auth string,
	resting []*endpoint,
	failures []error,
	retry int,
) ([]byte, bool, error) {
	for i, ep := range resting {
		body, settled, attemptErr := c.attempt(ctx, ep, req, auth, i < len(resting)-1)
		if settled {
			return body, true, attemptErr
		}

		failures = append(failures, attemptErr)
	}

	err := c.pause(ctx, req, retry, &allEndpointsError{failures: failures})

	return nil, err != nil, err
}

// pause is what follows a walk in which every endpoint failed. It returns
// nil when the call may go over the endpoints again, after waiting for
// it, and otherwise the error the call ends with.
func (c *Client) pause(ctx context.Context, req *request, retry int, failed *allEndpointsError) error {
	if retry >= c.settings.retries || !walkAgain(req, failed) {
		return failed
	}

	wait := c.retryWait(retry)

	// A wait that lasts until the caller's deadline can only end in a
	// timeout. The failure in hand tells the caller more than that
	// would, and tells it now.
	deadline, bounded := ctx.Deadline()
	if bounded && time.Until(deadline) <= wait {
		return failed
	}

	c.logger.Debug(
		"client retry",
		slog.Int("retry", retry+1),
		slog.Int("of", c.settings.retries),
		slog.Duration("wait", wait),
		slog.String("method", req.method),
		slog.Any("err", failed),
	)

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return callerGone(ctx.Err(), failed)
	}
}

// retryWait returns the pause before the retry numbered retry, counted
// from zero: the configured backoff, doubled once for every retry before
// this one, capped, and then shortened by up to half.
func (c *Client) retryWait(retry int) time.Duration {
	wait := c.settings.retryBackoff

	for range retry {
		if wait >= maxRetryBackoff {
			break
		}

		wait *= 2
	}

	wait = min(wait, maxRetryBackoff)

	return wait - c.scatter(wait/2)
}

// scatter returns a duration from zero to limit that differs from one
// caller to the next, so that callers which failed in the same moment do
// not retry in the same moment.
//
// That is all it has to do, and it needs no random number generator for
// it. The rotation counter is different for every call of this client
// and starts at a random point in every client; the clock tells apart
// what the counter does not. Multiplying and folding spreads a difference
// in either over all the bits of the result.
func (c *Client) scatter(limit time.Duration) time.Duration {
	if limit <= 0 {
		return 0
	}

	mixed := (c.nextRotation()*scatterFactor + c.clock.now()) * scatterFactor
	folded := (mixed ^ (mixed&math.MaxInt64)>>scatterFold) * scatterFactor

	return time.Duration((folded & math.MaxInt64) % (int64(limit) + 1))
}

// walkAgain reports whether req may go over the endpoints once more
// after a walk that ended with failed. Another walk sends the request to
// endpoints that have had it already, so it follows the rule that lets a
// request move from one endpoint to the next: a request that is not safe
// to deliver twice goes again only when no endpoint can have acted on it.
func walkAgain(req *request, failed *allEndpointsError) bool {
	return req.idempotent || !failed.mayHaveLanded()
}

// ready reports why a call cannot start, if it cannot.
func (c *Client) ready(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: %w", ErrBadRequest, errNilContext)
	}

	if c.closed.Load() {
		return ErrClosed
	}

	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("hypercache: %w", err)
	}

	return nil
}

// authorization returns the Authorization value the auth option in
// effect supplies, or the empty string when there is none.
func (c *Client) authorization(ctx context.Context) (string, error) {
	if c.tokens == nil {
		return c.authHeader, nil
	}

	return c.tokens.authorization(ctx)
}

// tokenAfterRefusal returns the Authorization value to repeat a request
// with after the cache refused the one it was sent with, or the empty
// string when the request should not be repeated: the answer was not a
// 401, the client's credential is not a token it can renew, or the
// refused token was fresh.
func (c *Client) tokenAfterRefusal(ctx context.Context, sent string, err error) string {
	if c.tokens == nil || err == nil {
		return ""
	}

	answer, answered := errors.AsType[*StatusError](err)
	if !answered || answer.HTTPStatus != http.StatusUnauthorized || !c.tokens.reject(sent) {
		return ""
	}

	fresh, tokenErr := c.tokens.authorization(ctx)
	if tokenErr != nil || fresh == sent {
		return ""
	}

	return fresh
}

// attempt sends req to one endpoint. settled reports that the call is
// over, with body and err as its result; otherwise err is this
// endpoint's failure and the call moves on.
func (c *Client) attempt(
	ctx context.Context,
	ep *endpoint,
	req *request,
	auth string,
	limited bool,
) ([]byte, bool, error) {
	attemptCtx, cancel := probeContext(ctx, limited)
	body, err := c.roundTrip(attemptCtx, ep, req, auth)

	// A token the cache has stopped accepting is replaced and the same
	// endpoint asked once more: nothing is wrong with the endpoint.
	if fresh := c.tokenAfterRefusal(attemptCtx, auth, err); fresh != "" {
		body, err = c.roundTrip(attemptCtx, ep, req, fresh)
	}

	cancel()

	if err == nil {
		ep.markHealthy()

		return body, true, nil
	}

	ctxErr := ctx.Err()

	retry := c.learn(ep, ctxErr, err)
	if retry == retryNever {
		return nil, true, err
	}

	failure := &endpointError{endpoint: ep.url, err: err}

	if ctxErr != nil {
		return nil, true, callerGone(ctxErr, failure)
	}

	if retry == retryIfIdempotent && !req.idempotent {
		return nil, true, failure
	}

	c.logger.Debug(
		"client failover",
		slog.String("endpoint", ep.url),
		slog.String("method", req.method),
		slog.Any("err", failure),
	)

	return nil, false, failure
}

// learn records what a failed attempt says about its endpoint and
// returns how the call may continue. ctxErr is the state of the
// caller's context after the attempt.
//
// An endpoint that answered is judged by its answer. One that had not
// answered when the caller's context ended is not blamed for a caller
// that cancelled, and is blamed for an expired deadline only when that
// repeats.
func (c *Client) learn(ep *endpoint, ctxErr, err error) retryClass {
	retry, health := classify(err)
	_, answered := errors.AsType[*StatusError](err)

	switch {
	case ctxErr != nil && !answered:
		if retry != retryNever && errors.Is(ctxErr, context.DeadlineExceeded) {
			ep.markSlow(c.clock.now())
		}

	case health == healthGood:
		ep.markHealthy()
	case health == healthBad:
		ep.markFailed(c.clock.now())
	default:
	}

	return retry
}

// callerGone builds the result of a call whose context ended during an
// attempt, or during the wait for a retry: the context's error, with the
// attempt it interrupted or the failure the call was waiting on.
func callerGone(ctxErr, failure error) error {
	if errors.Is(failure, ctxErr) {
		return fmt.Errorf("hypercache: %w", failure)
	}

	return fmt.Errorf("hypercache: %w: %w", ctxErr, failure)
}

// probeContext returns the context for one attempt. A limited attempt
// gets at most half of the time the call has left, and no more than
// probeTimeout, so that what remains can go to another endpoint.
func probeContext(ctx context.Context, limited bool) (context.Context, context.CancelFunc) {
	if !limited {
		return ctx, func() {}
	}

	budget := probeTimeout

	deadline, ok := ctx.Deadline()
	if ok {
		budget = min(budget, time.Until(deadline)/2)
	}

	return context.WithTimeout(ctx, budget)
}

// roundTrip performs one HTTP exchange with ep and returns the body of
// a 2xx answer. Any other outcome is an error: a *StatusError for an
// answer, the transport's error otherwise.
func (c *Client) roundTrip(ctx context.Context, ep *endpoint, req *request, auth string) ([]byte, error) {
	httpReq, err := newHTTPRequest(ctx, ep, req, auth)
	if err != nil {
		return nil, &terminalError{err: err}
	}

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}

	defer drainAndClose(resp)

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= statusRedirectFloor {
		return nil, statusErrorFrom(resp)
	}

	body, err := readBody(resp, req)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if req.inspect != nil {
		err = req.inspect(body)
		if err != nil {
			return nil, err
		}
	}

	return body, nil
}

// newHTTPRequest builds the request for one endpoint. The body is a
// bytes.Reader, which gives the request a known Content-Length and lets
// net/http rewind it when it has to resend.
func newHTTPRequest(ctx context.Context, ep *endpoint, req *request, auth string) (*http.Request, error) {
	var body io.Reader

	if req.hasBody {
		body = bytes.NewReader(req.body)
	}

	httpReq, err := http.NewRequestWithContext(ctx, req.method, ep.url+req.path, body)
	if err != nil {
		return nil, fmt.Errorf("build %s request for %s: %w", req.method, ep.url, err)
	}

	if req.contentType != "" {
		httpReq.Header.Set(headerContentType, req.contentType)
	}

	if req.accept != "" {
		httpReq.Header.Set(headerAccept, req.accept)
	}

	// Credentials from a seed URL belong to that seed and are used only
	// when no auth option speaks for the whole cluster.
	if auth == "" {
		auth = ep.auth
	}

	if auth != "" {
		httpReq.Header.Set(headerAuthorization, auth)
	}

	if req.idempotent && req.method != http.MethodGet {
		httpReq.Header[headerIdempotent] = nil
	}

	return httpReq, nil
}

// readBody reads the body of a 2xx answer as req asks for it.
func readBody(resp *http.Response, req *request) ([]byte, error) {
	if req.discard {
		return nil, nil
	}

	source := io.Reader(resp.Body)

	if req.maxBody > 0 {
		if resp.ContentLength > req.maxBody {
			return nil, errBodyTooLarge
		}

		source = io.LimitReader(resp.Body, req.maxBody+1)
	}

	body, err := readAll(source, resp.ContentLength)
	if err != nil {
		return nil, err
	}

	if req.maxBody > 0 && int64(len(body)) > req.maxBody {
		return nil, errBodyTooLarge
	}

	return body, nil
}

// readAll reads source to its end. When the announced length is known
// and plausible it reads into one buffer of that size instead of
// growing one by doubling: for a large value that is the difference
// between one copy of it and several.
//
// The buffer is filled readWindow bytes at a time. Handing the whole of
// a large buffer to one read is slower than reading it in windows: in
// the benchmarks a 1 MiB value took about a third longer that way.
func readAll(source io.Reader, announced int64) ([]byte, error) {
	if announced < 0 || announced > preallocLimit {
		body, err := io.ReadAll(source)
		if err != nil {
			return nil, fmt.Errorf("read body: %w", err)
		}

		return body, nil
	}

	body := make([]byte, announced)

	for filled := 0; filled < len(body); {
		n, err := io.ReadFull(source, body[filled:min(filled+readWindow, len(body))])
		if err != nil {
			return nil, fmt.Errorf("read body of %d bytes: %w", announced, err)
		}

		filled += n
	}

	return body, nil
}

// drainAndClose reads what is left of a response body, within reason,
// and closes it. A body read to its end lets the connection go back to
// the pool.
func drainAndClose(resp *http.Response) {
	_, _ = io.CopyN(io.Discard, resp.Body, drainLimit)
	_ = resp.Body.Close()
}

// statusErrorFrom turns a non-2xx answer into a *StatusError. The code
// is taken from the body only when the body is the server's envelope;
// what a proxy or another service answered keeps an empty code.
func statusErrorFrom(resp *http.Response) *StatusError {
	out := &StatusError{HTTPStatus: resp.StatusCode}

	if resp.StatusCode < statusClientErrorFloor {
		out.Message = "redirect to " + redirectTarget(resp) + " not followed"

		return out
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyLimit))

	var envelope errorEnvelope

	err := json.Unmarshal(body, &envelope)
	if err != nil || envelope.Code == "" {
		out.Message = truncate(string(body), errMessageLimit)

		return out
	}

	out.Code = envelope.Code
	out.Message = envelope.Error
	out.Details = envelope.Details

	return out
}

// redirectTarget names where a redirect points, without anything that
// could be a secret: credentials, query string and fragment are left
// out.
func redirectTarget(resp *http.Response) string {
	target, err := resp.Location()
	if err != nil {
		return "an unreadable location"
	}

	return target.Scheme + "://" + target.Host + target.EscapedPath()
}

// truncate caps a string taken from a response for use in an error.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "..."
}
