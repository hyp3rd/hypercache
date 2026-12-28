package client

import (
	"encoding/base64"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/ewrap"
)

// Health memory. An endpoint that failed is left alone for a while, so
// a dead node does not cost every call an attempt; the pause doubles
// with each consecutive failure up to a ceiling.
const (
	// healthBackoffBase is the pause after a first failure: long enough
	// to spare the calls that follow, short enough that a blip costs
	// little.
	healthBackoffBase = 500 * time.Millisecond
	// healthBackoffMax caps the pause, which bounds how long a node
	// that came back stays unused.
	healthBackoffMax = 30 * time.Second
	// healthBackoffSteps is the number of doublings that reach the cap.
	healthBackoffSteps = 6
	// slowFailureThreshold is how many callers in a row must run out
	// of time on an endpoint before it is treated as failed. One slow
	// answer under a tight deadline says more about the deadline than
	// about the endpoint.
	slowFailureThreshold = 2
	// probeTimeout bounds an attempt on an endpoint that is being
	// tried again after a failure, while the call has other endpoints
	// left. A node that is back answers a cache request well within it.
	probeTimeout = time.Second
)

// Endpoint URL validation errors.
var (
	errEndpointSyntax      = ewrap.New("not a valid URL")
	errEndpointScheme      = ewrap.New("scheme must be http or https (a bare host:port needs one in front)")
	errEndpointHost        = ewrap.New("missing host")
	errEndpointExtras      = ewrap.New("must not carry a query string or a fragment")
	errEndpointCredentials = ewrap.New("must not carry credentials")
)

// monotonic is the clock health marks are kept on: nanoseconds since the
// client was built, read from the monotonic clock so that a wall-clock
// adjustment cannot stretch or cut a pause. It never reads zero, which
// the marks use for "no failure on record".
type monotonic struct {
	origin time.Time
}

func (m *monotonic) now() int64 { return int64(time.Since(m.origin)) + 1 }

// admission is what the health memory says about trying an endpoint.
type admission uint8

const (
	// admitHealthy: no recent failure.
	admitHealthy admission = iota
	// admitProbe: the pause after a failure is over and this caller is
	// the one that finds out whether the endpoint is back.
	admitProbe
	// admitDown: failed recently, or another caller is probing it.
	admitDown
)

// endpoint is one base URL the client sends requests to, together with
// the memory of how its recent attempts went.
type endpoint struct {
	// url is scheme://host[:port][/prefix], without credentials and
	// without a trailing slash, so it is safe to print.
	url string
	// auth is the Authorization value built from credentials embedded
	// in a seed URL. It is sent to this endpoint only, and only when no
	// auth option is in effect.
	auth string
	// secure reports an https URL.
	secure bool

	// failures counts consecutive failed attempts since the last
	// success.
	failures atomic.Int32
	// retryAt is zero while the endpoint is in good standing. After a
	// failure it holds the instant, on the client's clock, from which
	// the endpoint may be tried again.
	retryAt atomic.Int64
}

// parseEndpoint validates a base URL and normalizes it. Credentials in
// the URL are accepted only for seeds, which the caller wrote; an
// address learned from the cluster must not bring its own.
//
// The errors never quote the input: it may hold a password.
func parseEndpoint(raw string, allowCredentials bool) (*endpoint, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, errEndpointSyntax
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errEndpointScheme
	}

	if parsed.Hostname() == "" || parsed.Opaque != "" {
		return nil, errEndpointHost
	}

	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, errEndpointExtras
	}

	ep := &endpoint{
		url:    parsed.Scheme + "://" + parsed.Host + strings.TrimRight(parsed.EscapedPath(), "/"),
		secure: parsed.Scheme == "https",
	}

	if parsed.User == nil {
		return ep, nil
	}

	if !allowCredentials {
		return nil, errEndpointCredentials
	}

	password, _ := parsed.User.Password()

	ep.auth = "Basic " + base64.StdEncoding.EncodeToString([]byte(parsed.User.Username()+":"+password))

	return ep, nil
}

// admit reports whether the endpoint should be tried now. The clock is
// read only when the endpoint has a failure on record, which keeps the
// time lookup off the path of a healthy cluster.
func (e *endpoint) admit(clock *monotonic) admission {
	retryAt := e.retryAt.Load()
	if retryAt == 0 {
		return admitHealthy
	}

	now := clock.now()
	if now < retryAt {
		return admitDown
	}

	// The pause is over. Exactly one caller wins the swap and probes;
	// the others keep away until that attempt settles the matter.
	if e.retryAt.CompareAndSwap(retryAt, now+int64(backoffAfter(e.failures.Load()))) {
		return admitProbe
	}

	return admitDown
}

// resting reports whether the endpoint failed recently enough that it
// should not be asked yet. Unlike admit it claims nothing.
func (e *endpoint) resting(clock *monotonic) bool {
	retryAt := e.retryAt.Load()

	return retryAt != 0 && clock.now() < retryAt
}

// markHealthy records a successful attempt.
func (e *endpoint) markHealthy() {
	if e.retryAt.Load() == 0 && e.failures.Load() == 0 {
		return
	}

	e.failures.Store(0)
	e.retryAt.Store(0)
}

// markFailed records an attempt that shows the endpoint cannot serve
// requests right now.
func (e *endpoint) markFailed(now int64) {
	e.retryAt.Store(now + int64(backoffAfter(e.failures.Add(1))))
}

// markSlow records that a caller ran out of time waiting for this
// endpoint. It counts as a failure only once it repeats.
func (e *endpoint) markSlow(now int64) {
	failures := e.failures.Add(1)
	if failures < slowFailureThreshold {
		return
	}

	e.retryAt.Store(now + int64(backoffAfter(failures-slowFailureThreshold+1)))
}

// backoffAfter returns the pause that follows the given number of
// consecutive failures.
func backoffAfter(failures int32) time.Duration {
	if failures <= 1 {
		return healthBackoffBase
	}

	if failures > healthBackoffSteps {
		return healthBackoffMax
	}

	return min(healthBackoffBase<<(failures-1), healthBackoffMax)
}
