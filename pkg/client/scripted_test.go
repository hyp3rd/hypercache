package client

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Hosts the scripted tests use. They are never resolved: requests to
// them are answered by a scriptedTransport.
const (
	hostCache = "cache.test"
	hostFirst = "first.test"
	hostOther = "other.test"
	hostIdP   = "idp.test"

	scriptedOK = `{"id":"scripted","scopes":["read"],"capabilities":["cache.read"]}`
)

// syncBuffer is a log sink that the client's background goroutines
// write to while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// bytes.Buffer.Write always returns a nil error.
	n, _ := b.buf.Write(p)

	return n, nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// scriptedHandler answers one request in memory.
type scriptedHandler func(r *http.Request) (*http.Response, error)

// scriptedTransport is an http.RoundTripper that answers from one
// handler per host, without sockets. Tests that depend on time run it
// inside a testing bubble, where the clock is fake and nothing waits.
type scriptedTransport struct {
	mu       sync.Mutex
	handlers map[string]scriptedHandler
	calls    map[string]int
	auth     map[string][]string
	marked   map[string][]bool
}

func newScriptedTransport() *scriptedTransport {
	return &scriptedTransport{
		handlers: map[string]scriptedHandler{},
		calls:    map[string]int{},
		auth:     map[string][]string{},
		marked:   map[string][]bool{},
	}
}

// RoundTrip records the request and hands it to its host's handler.
func (st *scriptedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	handler := st.record(r)
	if handler == nil {
		return scriptedResponse(r, http.StatusNotFound, "text/plain", "Not Found"), nil
	}

	return handler(r)
}

// record notes one request and returns the handler of its host.
func (st *scriptedTransport) record(r *http.Request) scriptedHandler {
	host := r.URL.Host
	_, marked := r.Header[headerIdempotent]

	st.mu.Lock()
	defer st.mu.Unlock()

	st.calls[host]++

	st.auth[host] = append(st.auth[host], r.Header.Get(headerAuthorization))
	st.marked[host] = append(st.marked[host], marked)

	return st.handlers[host]
}

// handle installs the handler for host, replacing the previous one.
func (st *scriptedTransport) handle(host string, handler scriptedHandler) {
	st.mu.Lock()
	defer st.mu.Unlock()

	st.handlers[host] = handler
}

// count returns how many requests host received.
func (st *scriptedTransport) count(host string) int {
	st.mu.Lock()
	defer st.mu.Unlock()

	return st.calls[host]
}

// authorizations returns the Authorization header of every request host
// received, in order.
func (st *scriptedTransport) authorizations(host string) []string {
	st.mu.Lock()
	defer st.mu.Unlock()

	return slices.Clone(st.auth[host])
}

// replayMarks returns, for every request host received, whether it was
// marked as safe for the transport to resend.
func (st *scriptedTransport) replayMarks(host string) []bool {
	st.mu.Lock()
	defer st.mu.Unlock()

	return slices.Clone(st.marked[host])
}

// scriptedResponse builds a response that never touched the network.
func scriptedResponse(r *http.Request, status int, contentType, body string) *http.Response {
	return &http.Response{
		Status:        http.StatusText(status),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{headerContentType: {contentType}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       r,
	}
}

// answerOK is a node that serves the request.
func answerOK(r *http.Request) (*http.Response, error) {
	return scriptedResponse(r, http.StatusOK, contentTypeJSON, scriptedOK), nil
}

// answerDraining is a node that refuses the request because it is
// shutting down.
func answerDraining(r *http.Request) (*http.Response, error) {
	return answerError(http.StatusServiceUnavailable, codeDraining)(r)
}

// answerError returns a handler that answers with the server's error
// envelope.
func answerError(status int, code string) scriptedHandler {
	return func(r *http.Request) (*http.Response, error) {
		return scriptedResponse(r, status, contentTypeJSON, `{"error":"scripted failure","code":"`+code+`"}`), nil
	}
}

// answerText returns a handler that answers with a bare status text, as
// a proxy or an unrelated service does.
func answerText(status int) scriptedHandler {
	return func(r *http.Request) (*http.Response, error) {
		return scriptedResponse(r, status, "text/plain", http.StatusText(status)), nil
	}
}

// answerHang is a node that accepts the request and never answers: it
// returns only when the request is abandoned.
func answerHang(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()

	return nil, fmt.Errorf("request abandoned: %w", r.Context().Err())
}

// failWith returns a handler that fails at the transport level.
func failWith(err error) scriptedHandler {
	return func(*http.Request) (*http.Response, error) { return nil, err }
}

// newScriptedClient builds a client whose requests all go to st. The
// caller closes it: inside a fake-clock bubble that has to happen
// before the bubble ends.
func newScriptedClient(t *testing.T, st *scriptedTransport, httpClient *http.Client, seeds []string, opts ...Option) *Client {
	t.Helper()

	httpClient.Transport = st

	c, err := New(seeds, append([]Option{WithHTTPClient(httpClient)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// startAtFirst makes the next call start with the first seed, so a test
// can decide which endpoint a call meets first.
func startAtFirst(c *Client) {
	c.rotation.Store(int64(len(c.seeds)) - 1)
}

// closeClient closes c at the end of a test body.
func closeClient(t *testing.T, c *Client) {
	t.Helper()

	err := c.Close()
	if err != nil {
		t.Errorf("Close: %v", err)
	}
}
