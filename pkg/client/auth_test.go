package client_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/hyp3rd/hypercache/pkg/client"
)

const (
	// oidcIssued is what the identity-provider stub issues for access.
	oidcIssued = "issued-by-the-idp-stub"

	// cacheUser and cachePhrase are the cache's Basic credentials.
	cacheUser   = "svc-cache"
	cachePhrase = "correct-horse"
)

// headerLog records the Authorization header of every request a server
// received.
type headerLog struct {
	mu      sync.Mutex
	headers []string
}

func (l *headerLog) record(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.headers = append(l.headers, r.Header.Get("Authorization"))
}

func (l *headerLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.headers)
}

// identityProvider is a token endpoint stub: it issues oidcIssued and
// records what it was sent.
type identityProvider struct {
	server *httptest.Server
	seen   headerLog
	hits   atomic.Int64
	// gate, when set, holds every token request until it is closed.
	gate chan struct{}
	// reject makes the endpoint refuse the client's credentials.
	reject atomic.Bool
}

func newIdentityProvider(t *testing.T, gated bool) *identityProvider {
	t.Helper()

	idp := &identityProvider{}
	if gated {
		idp.gate = make(chan struct{})
	}

	idp.server = handlerServer(t, func(w http.ResponseWriter, r *http.Request) {
		idp.hits.Add(1)
		idp.seen.record(r)

		if idp.gate != nil {
			select {
			case <-idp.gate:
			case <-r.Context().Done():
				return
			}
		}

		if idp.reject.Load() {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid_client"})

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": oidcIssued, "token_type": "Bearer", "expires_in": 3600,
		})
	})

	return idp
}

// config returns client-credentials settings for this provider. The
// auth style is pinned so one token attempt is one request.
func (idp *identityProvider) config() clientcredentials.Config {
	return clientcredentials.Config{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		TokenURL:     idp.server.URL + "/token",
		AuthStyle:    oauth2.AuthStyleInHeader,
	}
}

// countingTransport is a caller-supplied transport: it counts the
// requests that pass through it.
type countingTransport struct {
	base  http.RoundTripper
	calls atomic.Int64
	idled atomic.Int64
}

func (ct *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	ct.calls.Add(1)

	resp, err := ct.base.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("counting transport: %w", err)
	}

	return resp, nil
}

// CloseIdleConnections counts the calls a client forwards to its
// transport when asked to drop idle connections, and passes them on.
func (ct *countingTransport) CloseIdleConnections() {
	ct.idled.Add(1)

	closer, ok := ct.base.(interface{ CloseIdleConnections() })
	if ok {
		closer.CloseIdleConnections()
	}
}

// cacheBasicHeader is the Authorization value of the cache's Basic
// credentials.
func cacheBasicHeader() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(cacheUser+":"+cachePhrase))
}

// TestAuth_StaticCredentials pins the header each static auth option
// puts on every request.
func TestAuth_StaticCredentials(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opt  client.Option
		want string
	}{
		{"bearer", client.WithBearerAuth("super-secret"), "Bearer super-secret"},
		{"basic", client.WithBasicAuth(cacheUser, cachePhrase), cacheBasicHeader()},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			seen := &headerLog{}
			sc := newStubCluster(t, nodeOne)

			sc.nodes[0].onRequest = seen.record

			c := newClient(t, sc.urls(), tc.opt)

			_, err := c.Identity(context.Background())
			if err != nil {
				t.Fatalf("Identity: %v", err)
			}

			if got := seen.all(); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("Authorization headers = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAuth_LastAuthOptionWins pins that of several auth options the
// last one supplies the credentials.
func TestAuth_LastAuthOptionWins(t *testing.T) {
	t.Parallel()

	seen := &headerLog{}
	sc := newStubCluster(t, nodeOne)

	sc.nodes[0].onRequest = seen.record

	first := newClient(t, sc.urls(), client.WithBearerAuth("tok"), client.WithBasicAuth(cacheUser, cachePhrase))
	second := newClient(t, sc.urls(), client.WithBasicAuth(cacheUser, cachePhrase), client.WithBearerAuth("tok"))

	for _, c := range []*client.Client{first, second} {
		_, err := c.Identity(context.Background())
		if err != nil {
			t.Fatalf("Identity: %v", err)
		}
	}

	want := []string{cacheBasicHeader(), "Bearer tok"}
	if got := seen.all(); !slices.Equal(got, want) {
		t.Errorf("Authorization headers = %q, want %q", got, want)
	}
}

// TestAuth_KeepsTheCallersTransport pins that every auth option sends
// its requests through the HTTP client the caller supplied, whichever
// of the two options comes first.
func TestAuth_KeepsTheCallersTransport(t *testing.T) {
	t.Parallel()

	idp := newIdentityProvider(t, false)

	auths := map[string]struct {
		opt  client.Option
		want string
	}{
		"bearer": {client.WithBearerAuth("tok"), "Bearer tok"},
		"basic":  {client.WithBasicAuth(cacheUser, cachePhrase), cacheBasicHeader()},
		"oidc":   {client.WithOIDCClientCredentials(idp.config()), "Bearer " + oidcIssued},
	}

	for name, auth := range auths {
		for _, authFirst := range []bool{true, false} {
			t.Run(name+orderName(authFirst), func(t *testing.T) {
				t.Parallel()

				checkCallersTransport(t, auth.opt, auth.want, authFirst)
			})
		}
	}
}

// checkCallersTransport builds a client from a caller-supplied HTTP
// client and one auth option, in the given order, and checks that a
// request both passes through the caller's transport and carries the
// credentials.
func checkCallersTransport(t *testing.T, auth client.Option, want string, authFirst bool) {
	t.Helper()

	seen := &headerLog{}
	sc := newStubCluster(t, nodeOne)

	sc.nodes[0].onRequest = seen.record

	transport := &countingTransport{base: privateTransport(t)}
	custom := client.WithHTTPClient(&http.Client{Transport: transport, Timeout: 5 * time.Second})

	opts := []client.Option{custom, auth}
	if authFirst {
		opts = []client.Option{auth, custom}
	}

	c := newClient(t, sc.urls(), opts...)

	_, err := c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	if transport.calls.Load() == 0 {
		t.Error("the caller's transport saw no request: the auth option replaced it")
	}

	if got := seen.all(); !slices.Equal(got, []string{want}) {
		t.Errorf("Authorization headers = %q, want %q", got, want)
	}
}

func orderName(authFirst bool) string {
	if authFirst {
		return "/auth option first"
	}

	return "/http client first"
}

// clientCertificate returns a client certificate and the pool holding
// the authority that signed it.
func clientCertificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate authority key: %v", err)
	}

	authority := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test authority"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}

	caDER, err := x509.CreateCertificate(rand.Reader, authority, authority, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create authority certificate: %v", err)
	}

	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse authority certificate: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}

	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "svc-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create client certificate: %v", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, pool
}

// TestAuth_MutualTLSWithBearer pins that a client certificate and a
// bearer token combine, against a server that demands both. The
// certificate lives in the caller's transport, so the token has to be
// added on top of that transport, not in place of it.
func TestAuth_MutualTLSWithBearer(t *testing.T) {
	t.Parallel()

	cert, authorities := clientCertificate(t)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mtls-token" {
			writeText(w, http.StatusUnauthorized, "Unauthorized")

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"id": r.TLS.PeerCertificates[0].Subject.CommonName})
	}))

	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: authorities, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	base, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatal("the test server's client does not use an *http.Transport")
	}

	for _, authFirst := range []bool{true, false} {
		transport := base.Clone()

		transport.TLSClientConfig.Certificates = []tls.Certificate{cert}
		t.Cleanup(transport.CloseIdleConnections)

		opts := []client.Option{client.WithHTTPClient(&http.Client{Transport: transport}), client.WithBearerAuth("mtls-token")}
		if authFirst {
			slices.Reverse(opts)
		}

		c := newClient(t, []string{srv.URL}, opts...)

		id, err := c.Identity(context.Background())
		if err != nil {
			t.Fatalf("Identity over mTLS with a bearer token (%s): %v", orderName(authFirst), err)
		}

		if id.ID != "svc-client" {
			t.Errorf("the server saw the client certificate of %q, want svc-client", id.ID)
		}
	}
}

// TestAuth_CacheCredentialsNeverReachTheIdentityProvider pins that the
// credentials of one auth option are not carried into another: Basic
// credentials for the cache, followed by OIDC, must not be presented to
// the token endpoint, which is a different host with a different trust
// relationship.
func TestAuth_CacheCredentialsNeverReachTheIdentityProvider(t *testing.T) {
	t.Parallel()

	idp := newIdentityProvider(t, false)
	seen := &headerLog{}
	sc := newStubCluster(t, nodeOne)

	sc.nodes[0].onRequest = seen.record

	c := newClient(
		t, sc.urls(),
		client.WithBasicAuth(cacheUser, cachePhrase),
		client.WithOIDCClientCredentials(idp.config()),
	)

	_, err := c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	leaked := cacheBasicHeader()

	for _, header := range idp.seen.all() {
		if header == leaked {
			t.Errorf("the token endpoint received the cache's Basic credentials")
		}
	}

	if got := seen.all(); !slices.Equal(got, []string{"Bearer " + oidcIssued}) {
		t.Errorf("the cache received %q, want the access token", got)
	}

	// The other order: OIDC is configured but Basic comes last and
	// wins, so the token endpoint is never contacted at all.
	hitsBefore := idp.hits.Load()

	c = newClient(
		t, sc.urls(),
		client.WithOIDCClientCredentials(idp.config()),
		client.WithBasicAuth(cacheUser, cachePhrase),
	)

	_, err = c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	if idp.hits.Load() != hitsBefore {
		t.Error("the token endpoint was contacted although Basic auth is the option in effect")
	}
}

// TestAuth_TokenFailureIsNotRetriedOnEveryEndpoint pins that failing to
// obtain a token ends the call: no endpoint can serve a request that
// has no credentials, and asking the identity provider once per
// endpoint multiplies the load on it for nothing.
func TestAuth_TokenFailureIsNotRetriedOnEveryEndpoint(t *testing.T) {
	t.Parallel()

	idp := newIdentityProvider(t, false)
	idp.reject.Store(true)

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	c := newClient(t, sc.urls(), client.WithOIDCClientCredentials(idp.config()))

	_, err := c.Identity(context.Background())
	if !errors.Is(err, client.ErrTokenAcquisition) {
		t.Errorf("want ErrTokenAcquisition, got %v", err)
	}

	if errors.Is(err, client.ErrAllEndpointsFailed) {
		t.Errorf("a token failure is reported as a cluster failure: %v", err)
	}

	retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err)
	if !ok || retrieveErr.Response.StatusCode != http.StatusUnauthorized {
		t.Errorf("the identity provider's answer is not reachable in %v", err)
	}

	if got := idp.hits.Load(); got != 1 {
		t.Errorf("the token endpoint was asked %d times for one call, want 1", got)
	}

	for _, node := range sc.nodes {
		if got := len(node.requests()); got != 0 {
			t.Errorf("%s received %d requests without a token", node.id, got)
		}
	}
}

// TestOIDC_TokenWaitHonoursTheCallersDeadline pins that a caller waits
// for a token no longer than its own deadline, and that callers do not
// queue behind each other: ten of them, all blocked on one unresponsive
// token endpoint, are all released when their deadlines pass.
func TestOIDC_TokenWaitHonoursTheCallersDeadline(t *testing.T) {
	t.Parallel()

	idp := newIdentityProvider(t, true)
	t.Cleanup(func() { close(idp.gate) })

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	c := newClient(
		t, sc.urls(),
		client.WithHTTPClient(&http.Client{Transport: privateTransport(t), Timeout: 3 * time.Second}),
		client.WithOIDCClientCredentials(idp.config()),
	)

	const callers = 10

	errs := make([]error, callers)
	start := time.Now()

	var wg sync.WaitGroup

	for i := range callers {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()

			_, errs[i] = c.Identity(ctx)
		})
	}

	wg.Wait()

	// Each caller waits 150 ms. Queued behind one another they would
	// need 1.5 s; waiting out the HTTP timeout instead, 3 s each.
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("%d callers with 150 ms deadlines took %v", callers, elapsed)
	}

	for i, err := range errs {
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, client.ErrTokenAcquisition) {
			t.Errorf("caller %d: want the deadline while acquiring a token, got %v", i, err)
		}
	}

	if got := idp.hits.Load(); got != 1 {
		t.Errorf("the token endpoint received %d requests from %d waiting callers, want 1", got, callers)
	}
}

// TestOIDC_ConcurrentCallersShareOneTokenFetch pins the other half:
// callers that need a token while one is being fetched wait for that
// fetch instead of each starting their own.
func TestOIDC_ConcurrentCallersShareOneTokenFetch(t *testing.T) {
	t.Parallel()

	idp := newIdentityProvider(t, true)
	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls(), client.WithOIDCClientCredentials(idp.config()))

	const callers = 20

	errs := make([]error, callers)

	var wg sync.WaitGroup

	for i := range callers {
		wg.Go(func() {
			_, errs[i] = c.Identity(context.Background())
		})
	}

	eventually(t, 5*time.Second, func() bool { return idp.hits.Load() > 0 }, "the token endpoint is asked")
	close(idp.gate)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: %v", i, err)
		}
	}

	if got := idp.hits.Load(); got != 1 {
		t.Errorf("the token endpoint received %d requests, want 1", got)
	}
}

// TestOIDC_SlowFetchOutlivesAnImpatientCaller pins that a token fetch
// belongs to the client, not to the caller that happened to start it:
// when that caller gives up, the fetch carries on and the next caller
// uses its result.
func TestOIDC_SlowFetchOutlivesAnImpatientCaller(t *testing.T) {
	t.Parallel()

	idp := newIdentityProvider(t, true)
	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls(), client.WithOIDCClientCredentials(idp.config()))

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := c.Identity(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the impatient caller: want its deadline, got %v", err)
	}

	close(idp.gate)

	_, err = c.Identity(context.Background())
	if err != nil {
		t.Fatalf("the next caller: %v", err)
	}

	if got := idp.hits.Load(); got != 1 {
		t.Errorf("the token endpoint received %d requests, want the one the first caller started", got)
	}
}

// TestOIDC_LogsEachTokenRotation pins the rotation log: one Info line
// per token actually fetched, none for the calls that reuse it, and the
// same whether the logger option comes before or after the OIDC one.
func TestOIDC_LogsEachTokenRotation(t *testing.T) {
	t.Parallel()

	for _, loggerFirst := range []bool{true, false} {
		idp := newIdentityProvider(t, false)
		sc := newStubCluster(t, nodeOne)
		logs := &lockedBuffer{}

		opts := []client.Option{client.WithLogger(debugLogger(logs)), client.WithOIDCClientCredentials(idp.config())}
		if !loggerFirst {
			slices.Reverse(opts)
		}

		c := newClient(t, sc.urls(), opts...)

		for range 3 {
			_, err := c.Identity(context.Background())
			if err != nil {
				t.Fatalf("Identity: %v", err)
			}
		}

		// The line is written after the callers that waited for the token
		// have been let go, so it can still be on its way here.
		eventually(t, 5*time.Second, func() bool { return strings.Contains(logs.String(), "oidc token rotated") },
			"the rotation is logged")

		if got := strings.Count(logs.String(), "oidc token rotated"); got != 1 {
			t.Errorf("logger first=%v: %d rotation lines for one fetched token:\n%s", loggerFirst, got, logs.String())
		}

		if strings.Contains(logs.String(), oidcIssued) {
			t.Errorf("the access token appears in the log:\n%s", logs.String())
		}
	}
}
