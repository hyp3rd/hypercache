package client

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	cachePath = "/v1/cache/"
	// listingRouteName is the path segment that follows cachePath in the
	// route of the key listing, which makes it the one ordinary-looking
	// key the single-key routes cannot carry.
	listingRouteName = "keys"
	mePath           = "/v1/me"
	canPath          = "/v1/me/can"

	// maxTTLMillis is the longest TTL, in milliseconds, that still fits
	// a time.Duration once the server turns it back into one.
	maxTTLMillis = math.MaxInt64 / int64(time.Millisecond)

	// controlBodyLimit caps the answers of the identity routes, which
	// are a few hundred bytes when they come from a cache node.
	controlBodyLimit = 1 << 20
)

// Client speaks the hypercache-server REST API. Construct one with New
// from at least one seed URL, use the command methods, and Close it
// when done.
//
// A Client is safe for concurrent use by multiple goroutines.
type Client struct {
	// seeds are the endpoints given to New. They are part of every
	// view as its last tier and are never dropped.
	seeds []*endpoint
	// tlsOnly reports that every seed is https, which the client then
	// holds every address it learns to.
	tlsOnly bool

	// view is what the client currently knows about the cluster. The
	// request path loads it without locking; a refresh publishes a new
	// one.
	view atomic.Pointer[view]
	// mu serializes the refreshes that build a view. known maps a URL
	// to its endpoint so that an address keeps its health memory from
	// one view to the next.
	mu    sync.Mutex
	known map[string]*endpoint

	// http is the client's own *http.Client: either built by New or a
	// copy of the caller's. It never follows redirects.
	http *http.Client
	// owned is the transport New built, or nil when the caller
	// supplied the HTTP client. Only an owned transport is closed.
	owned *http.Transport

	// authHeader is the fixed Authorization value of a static auth
	// option; tokens supplies it instead when OIDC is in effect.
	authHeader string
	tokens     *tokenSource

	// rotation moves the starting point of each call within a tier.
	rotation atomic.Int64
	clock    monotonic

	logger   *slog.Logger
	settings settings

	// closed turns later calls away. stop ends the work the client
	// does in the background: the refresh loop and a token exchange in
	// progress. loopDone is closed when the refresh loop has returned.
	closed    atomic.Bool
	closeOnce sync.Once
	stop      context.CancelFunc
	loopDone  chan struct{}
}

// New constructs a Client. Each seed is the base URL of a node's client
// API, or of something in front of the cluster, for example
// "https://cache-0.example.com:8080". A seed must be an absolute http
// or https URL; a path prefix is allowed, a query string or fragment is
// not. Blank entries are ignored.
//
// Without an auth option the client sends anonymous requests, unless a
// seed URL carries credentials, which are then presented as Basic auth
// to that seed only.
func New(seeds []string, opts ...Option) (*Client, error) {
	c := &Client{
		logger:   slog.New(slog.DiscardHandler),
		clock:    monotonic{origin: time.Now()},
		known:    map[string]*endpoint{},
		settings: settings{retries: defaultRetries, retryBackoff: defaultRetryBackoff},
	}

	err := c.addSeeds(seeds)
	if err != nil {
		return nil, err
	}

	for _, opt := range opts {
		err = opt(c)
		if err != nil {
			return nil, err
		}
	}

	c.http, c.owned = buildHTTPClient(c.settings.httpClient)
	c.authHeader = c.settings.authHeader
	c.rotation.Store(randomRotation())

	initial := &view{}

	initial.tiers[tierSeed] = c.seeds
	c.view.Store(initial)

	ctx, stop := context.WithCancel(context.Background())

	c.stop = stop

	if c.settings.oidc != nil {
		c.tokens = &tokenSource{
			fetch:  newTokenFetcher(ctx, c.settings.oidc, c.http),
			logger: c.logger,
		}
	}

	if c.settings.refreshInterval > 0 {
		c.loopDone = make(chan struct{})

		go c.refreshLoop(ctx, c.settings.refreshInterval)

		c.logger.Info(
			"client topology refresh started",
			slog.Duration("interval", c.settings.refreshInterval),
			slog.Int("seeds", len(c.seeds)),
		)
	}

	return c, nil
}

// Endpoints returns the endpoints the client currently dials, in order
// of preference: the members a topology refresh reported alive, then
// the ones it reported suspect, then the seeds. Before the first
// refresh that is the seeds alone.
//
// The URLs never include credentials, even when a seed was given with
// some.
func (c *Client) Endpoints() []string {
	endpoints := c.view.Load().endpoints()

	out := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		out = append(out, ep.url)
	}

	return out
}

// Close stops the client's background work and releases the idle
// connections of a transport the client created. It may be called more
// than once and from several goroutines.
//
// Close does not wait for calls in flight and does not cancel them;
// they finish under their own contexts. Calls made after Close fail
// with ErrClosed. An *http.Client supplied through WithHTTPClient is
// left as it is: the caller owns it.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)

		var exchange *tokenFlight

		if c.tokens != nil {
			exchange = c.tokens.shut()
		}

		// Cancelling ends a refresh or a token exchange in progress, so
		// waiting for them to return does not wait for the network.
		c.stop()

		if c.loopDone != nil {
			<-c.loopDone
		}

		if exchange != nil {
			<-exchange.done
		}

		if c.owned != nil {
			c.owned.CloseIdleConnections()
		}
	})

	return nil
}

// Set stores value under key with the given TTL. A TTL of zero or less
// means the entry does not expire. The client sends TTLs in whole
// milliseconds, rounded up, so a positive TTL below one millisecond
// becomes one millisecond rather than "does not expire".
func (c *Client) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	path, err := keyPath(key)
	if err != nil {
		return err
	}

	millis := ttlMillis(ttl)
	if millis > 0 {
		path += "?ttl=" + strconv.FormatInt(millis, 10) + "ms"
	}

	_, err = c.do(ctx, &request{
		method:      http.MethodPut,
		path:        path,
		body:        value,
		hasBody:     true,
		contentType: contentTypeBytes,
		key:         key,
		idempotent:  true,
		discard:     true,
	})

	return err
}

// Get returns the bytes stored under key. A key the cache does not hold
// is reported as ErrNotFound. Use GetItem for the metadata (version,
// owners, expiry) alongside the value.
func (c *Client) Get(ctx context.Context, key string) ([]byte, error) {
	path, err := keyPath(key)
	if err != nil {
		return nil, err
	}

	return c.do(ctx, &request{method: http.MethodGet, path: path, key: key, idempotent: true})
}

// GetItem returns the value under key together with its metadata.
func (c *Client) GetItem(ctx context.Context, key string) (*Item, error) {
	path, err := keyPath(key)
	if err != nil {
		return nil, err
	}

	body, err := c.do(ctx, &request{
		method:     http.MethodGet,
		path:       path,
		accept:     contentTypeJSON,
		key:        key,
		idempotent: true,
	})
	if err != nil {
		return nil, err
	}

	var env itemEnvelope

	err = json.Unmarshal(body, &env)
	if err != nil {
		return nil, fmt.Errorf("decode envelope: %w", err)
	}

	value, err := decodeEnvelopeValue(env)
	if err != nil {
		return nil, err
	}

	return &Item{
		Key:         env.Key,
		Value:       value,
		TTLMs:       env.TTLMs,
		ExpiresAt:   env.ExpiresAt,
		Version:     env.Version,
		Origin:      env.Origin,
		LastUpdated: env.LastUpdated,
		Node:        env.Node,
		Owners:      env.Owners,
	}, nil
}

// Delete removes key from the cluster. Deleting a key that is not there
// succeeds.
func (c *Client) Delete(ctx context.Context, key string) error {
	path, err := keyPath(key)
	if err != nil {
		return err
	}

	_, err = c.do(ctx, &request{
		method:     http.MethodDelete,
		path:       path,
		key:        key,
		idempotent: true,
		discard:    true,
	})

	return err
}

// Identity returns the identity the cluster resolved the client's
// credentials to: the answer of GET /v1/me. Use it at startup to check
// that the credentials work, or to look at capabilities before trying
// an operation that needs one.
func (c *Client) Identity(ctx context.Context) (*Identity, error) {
	body, err := c.do(ctx, &request{
		method:     http.MethodGet,
		path:       mePath,
		idempotent: true,
		maxBody:    controlBodyLimit,
	})
	if err != nil {
		return nil, err
	}

	var out meResponse

	err = json.Unmarshal(body, &out)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", mePath, err)
	}

	return &Identity{
		ID:           out.ID,
		Scopes:       out.Scopes,
		Capabilities: out.Capabilities,
	}, nil
}

// Can reports whether the client's identity holds the given capability,
// without attempting the action it guards.
//
// It returns (true, nil) when the cluster confirms the capability,
// (false, nil) when it confirms the capability is missing, and
// (false, err) when the probe itself failed. An unknown capability
// string is such a failure and matches ErrBadRequest, so a typo does
// not read as "not allowed".
//
//	can, err := c.Can(ctx, "cache.write")
//	if err != nil { log.Fatal(err) }
//	if !can { log.Fatal("this credential cannot write") }
func (c *Client) Can(ctx context.Context, capability string) (bool, error) {
	body, err := c.do(ctx, &request{
		method:     http.MethodGet,
		path:       canPath + "?capability=" + url.QueryEscape(capability),
		idempotent: true,
		maxBody:    controlBodyLimit,
	})
	if err != nil {
		return false, err
	}

	var out struct {
		Capability string `json:"capability"`
		Allowed    bool   `json:"allowed"`
	}

	err = json.Unmarshal(body, &out)
	if err != nil {
		return false, fmt.Errorf("decode %s: %w", canPath, err)
	}

	return out.Allowed, nil
}

// addSeeds validates the seed URLs and records them. A seed that is
// given twice is kept once.
func (c *Client) addSeeds(seeds []string) error {
	c.tlsOnly = true

	for i, raw := range seeds {
		if strings.TrimSpace(raw) == "" {
			continue
		}

		ep, err := parseEndpoint(raw, true)
		if err != nil {
			return fmt.Errorf("hypercache: seed %d: %w", i+1, err)
		}

		if _, dup := c.known[ep.url]; dup {
			continue
		}

		c.known[ep.url] = ep
		c.seeds = append(c.seeds, ep)
		c.tlsOnly = c.tlsOnly && ep.secure
	}

	if len(c.seeds) == 0 {
		return ErrNoEndpoints
	}

	return nil
}

// nextRotation returns a non-negative number that grows by one per
// call.
func (c *Client) nextRotation() int64 {
	return c.rotation.Add(1) & math.MaxInt64
}

// buildHTTPClient returns the HTTP client the Client sends through, and
// the transport it owns when it built one.
//
// A caller's client is copied, never modified: the copy keeps its
// transport, timeout and cookie jar and replaces only the redirect
// policy, which the caller may not relax.
func buildHTTPClient(supplied *http.Client) (*http.Client, *http.Transport) {
	if supplied == nil {
		transport := newTransport()

		return &http.Client{Transport: transport, Timeout: defaultHTTPTimeout, CheckRedirect: refuseRedirect}, transport
	}

	clone := *supplied

	clone.CheckRedirect = refuseRedirect

	return &clone, nil
}

// randomRotation picks where a client starts rotating, so that the
// clients of a fleet started together do not all send their first
// request to the first seed.
func randomRotation() int64 {
	var seed [4]byte

	// crypto/rand.Read does not fail; a zero seed would be fine anyway.
	_, _ = rand.Read(seed[:])

	return int64(binary.LittleEndian.Uint32(seed[:]))
}

// keyPath returns the route of the single-key commands for key. The key
// is escaped as one path segment, which the server decodes again.
//
// Four keys have no such route. An empty one names the collection. "."
// and ".." are resolved as path segments by the server before it looks
// at the route, however they are escaped. And "keys" is the name of the
// listing route: a GET of it answers with the key listing, so the server
// refuses to store a value there. No endpoint can serve them, so they
// are refused here.
func keyPath(key string) (string, error) {
	switch key {
	case "":
		return "", fmt.Errorf("%w: %w", ErrBadRequest, errEmptyKey)
	case ".", "..", listingRouteName:
		return "", fmt.Errorf("%w: %w", ErrBadRequest, errRouteKey)
	default:
		return cachePath + url.PathEscape(key), nil
	}
}

// ttlMillis converts a TTL to the whole milliseconds the wire carries.
// It rounds up, so that a positive TTL never becomes zero, which the
// server reads as "does not expire".
func ttlMillis(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}

	millis := int64(ttl / time.Millisecond)
	if ttl%time.Millisecond != 0 {
		millis++
	}

	return min(millis, maxTTLMillis)
}

// decodeEnvelopeValue returns the raw bytes from an itemEnvelope. The
// server emits base64; any other encoding is passed through as text.
func decodeEnvelopeValue(env itemEnvelope) ([]byte, error) {
	switch env.ValueEncoding {
	case "", "base64":
		decoded, err := base64.StdEncoding.DecodeString(env.Value)
		if err != nil {
			return nil, fmt.Errorf("decode base64 value: %w", err)
		}

		return decoded, nil

	default:
		return []byte(env.Value), nil
	}
}
