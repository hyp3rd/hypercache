package backend

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	standalone "github.com/hyp3rd/hypercache/pkg/backend/redis"
	"github.com/hyp3rd/hypercache/pkg/backend/rediscluster"
)

const (
	// tlsTestPassword is long and unlike anything a TLS record contains
	// by chance, so finding it in the captured bytes means it crossed the
	// wire in the clear.
	tlsTestPassword = "correct-horse-battery-staple-4f1c9a"

	// tlsTestSecret is a cached value that must not be readable on the
	// wire either.
	tlsTestSecret = "the-cached-value-is-confidential-too-91be7d"
)

// wiretap is a TCP relay that keeps a copy of every byte a client sends.
// It sits in front of a TLS server and does not terminate TLS, so what it
// records is exactly what an eavesdropper on the network would see.
type wiretap struct {
	addr string

	mu       sync.Mutex
	captured []byte
}

func (w *wiretap) Write(sent []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.captured = append(w.captured, sent...)

	return len(sent), nil
}

func (w *wiretap) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()

	return bytes.Clone(w.captured)
}

// startWiretap relays connections to upstream until the test ends.
func startWiretap(t *testing.T, upstream string) *wiretap {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err, "listen")

	tap := &wiretap{addr: listener.Addr().String()}
	ctx := context.WithoutCancel(t.Context())

	var relays sync.WaitGroup

	relays.Go(func() {
		for {
			client, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			relays.Go(func() { tap.relay(ctx, client, upstream) })
		}
	})

	t.Cleanup(func() {
		_ = listener.Close()

		relays.Wait()
	})

	return tap
}

// relay copies one connection both ways, recording the client's side.
func (w *wiretap) relay(ctx context.Context, client net.Conn, upstream string) {
	defer func() { _ = client.Close() }()

	server, err := (&net.Dialer{Timeout: testDialTimeout}).DialContext(ctx, "tcp", upstream)
	if err != nil {
		return
	}

	defer func() { _ = server.Close() }()

	var answers sync.WaitGroup

	answers.Go(func() {
		_, _ = io.Copy(client, server)

		// The server is done: unblock the copy in the other direction.
		_ = client.Close()
	})

	_, _ = io.Copy(server, io.TeeReader(client, w))

	_ = server.Close()

	answers.Wait()
}

// tlsPair is a server and a client configuration that trust each other
// for connections to 127.0.0.1.
type tlsPair struct {
	server *tls.Config
	client *tls.Config
}

// newTLSPair borrows the certificate net/http/httptest ships for local
// test servers.
func newTLSPair(t *testing.T) tlsPair {
	t.Helper()

	donor := httptest.NewUnstartedServer(nil)
	donor.StartTLS()

	defer donor.Close()

	roots := x509.NewCertPool()
	roots.AddCert(donor.Certificate())

	return tlsPair{
		server: &tls.Config{Certificates: donor.TLS.Certificates, MinVersion: tls.VersionTLS12},
		client: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
}

// startTLSRedis runs a Redis double that accepts only TLS and only
// authenticated commands, behind a wiretap.
func startTLSRedis(t *testing.T, serverTLS *tls.Config) *wiretap {
	t.Helper()

	server := miniredis.NewMiniRedis()
	server.RequireAuth(tlsTestPassword)

	must(t, server.StartTLS(serverTLS), "start the TLS server")
	t.Cleanup(server.Close)

	return startWiretap(t, server.Addr())
}

// onlyNode pins a cluster client to one address. The double reports its
// own address as the only node; pinning keeps every connection on the
// address the test chose.
func onlyNode(addr string) rediscluster.Option {
	return func(opt *redis.ClusterOptions) {
		opt.ClusterSlots = func(context.Context) ([]redis.ClusterSlot, error) {
			return []redis.ClusterSlot{{Start: 0, End: redisSlots - 1, Nodes: []redis.ClusterNode{{Addr: addr}}}}, nil
		}
	}
}

// assertEncryptedOnly fails when the captured client bytes are not a TLS
// session or carry anything secret in the clear.
func assertEncryptedOnly(t *testing.T, captured []byte) {
	t.Helper()

	const tlsHandshakeRecord = 0x16

	if len(captured) == 0 {
		t.Fatal("the client sent nothing")
	}

	if captured[0] != tlsHandshakeRecord {
		t.Errorf("first byte on the wire is %q, want a TLS handshake record: the client spoke plaintext", captured[0])
	}

	lower := bytes.ToLower(captured)

	for _, secret := range []string{tlsTestPassword, tlsTestSecret, "$4\r\nauth\r\n", "$5\r\nhello\r\n"} {
		if bytes.Contains(lower, []byte(secret)) {
			t.Errorf("%q crossed the wire in the clear", secret)
		}
	}
}

// assertRoundTrip stores a secret and reads it back. The server refuses
// plaintext and unauthenticated commands, so this only works through a
// completed TLS handshake with the password sent inside it.
func assertRoundTrip(t *testing.T, backend any) {
	t.Helper()

	cacheBackend, ok := backend.(redisBackend)
	if !ok {
		t.Fatalf("%T is not a Redis backend", backend)
	}

	mustSet(t, cacheBackend, "k", tlsTestSecret, time.Minute)
	assertValue(t, cacheBackend, "k", tlsTestSecret)
}

// TestRedisStore_TLSHandshakeAndNoPlaintextAuth checks a store built with
// a TLS configuration and a password completes a TLS handshake and
// authenticates inside it. The server refuses plaintext and refuses
// unauthenticated commands, so a successful round trip proves both; the
// wiretap proves neither the password nor a cached value left the client
// unencrypted.
func TestRedisStore_TLSHandshakeAndNoPlaintextAuth(t *testing.T) {
	t.Parallel()

	pair := newTLSPair(t)

	t.Run("single node", func(t *testing.T) {
		t.Parallel()

		tap := startTLSRedis(t, pair.server)

		store, err := standalone.New(
			standalone.WithAddr(tap.addr),
			standalone.WithPassword(tlsTestPassword),
			standalone.WithTLSConfig(pair.client),
			standalone.WithMaxRetries(-1),
			standalone.WithMinIdleConns(0),
		)
		must(t, err, "New")
		t.Cleanup(func() { _ = store.Client.Close() })

		backend, err := NewRedis(WithRedisClient(store.Client))
		must(t, err, "NewRedis")

		assertRoundTrip(t, backend)
		assertEncryptedOnly(t, tap.bytes())
	})

	t.Run("cluster", func(t *testing.T) {
		t.Parallel()

		tap := startTLSRedis(t, pair.server)

		store, err := rediscluster.New(
			rediscluster.WithAddrs(tap.addr),
			rediscluster.WithPassword(tlsTestPassword),
			rediscluster.WithTLSConfig(pair.client),
			rediscluster.WithMaxRetries(-1),
			rediscluster.WithMinIdleConns(0),
			onlyNode(tap.addr),
		)
		must(t, err, "New")
		t.Cleanup(func() { _ = store.Client.Close() })

		backend, err := NewRedisCluster(WithRedisClusterClient(store.Client))
		must(t, err, "NewRedisCluster")

		assertRoundTrip(t, backend)
		assertEncryptedOnly(t, tap.bytes())
	})
}

// silentListener accepts connections and never answers, so a TLS
// handshake against it can only end when the dialer gives up.
func silentListener(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err, "listen")

	var (
		mu       sync.Mutex
		accepted []net.Conn
		done     sync.WaitGroup
	)

	done.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			mu.Lock()

			accepted = append(accepted, conn)

			mu.Unlock()
		}
	})

	t.Cleanup(func() {
		_ = listener.Close()

		done.Wait()

		for _, conn := range accepted {
			_ = conn.Close()
		}
	})

	return listener.Addr().String()
}

// assertFailsWithin sends a command and fails the test unless it comes
// back with an error before the deadline.
func assertFailsWithin(t *testing.T, deadline time.Duration, ping func(ctx context.Context) *redis.StatusCmd) {
	t.Helper()

	result := make(chan error, 1)
	ctx := t.Context()

	go func() { result <- ping(ctx).Err() }()

	select {
	case err := <-result:
		assertFails(t, err, "a command against a server that never answers")

		if errors.Is(err, context.Canceled) {
			t.Errorf("command ended by cancellation, not by the dial timeout: %v", err)
		}

	case <-time.After(deadline):
		t.Errorf("command still pending after %v: the dial timeout was not applied to the handshake", deadline)
	}
}

// TestRedisStore_DialTimeoutCoversTheTLSHandshake checks the configured
// dial timeout bounds connection setup, handshake included. The read
// timeout is far longer, so a store that skips the handshake and waits
// for a reply to a plaintext command cannot finish in time.
func TestRedisStore_DialTimeoutCoversTheTLSHandshake(t *testing.T) {
	t.Parallel()

	const (
		dialTimeout = 50 * time.Millisecond
		readTimeout = 30 * time.Second
		// go-redis redials a few times with a short pause; this leaves
		// room for that on a loaded machine while staying far below the
		// read timeout.
		deadline = 10 * time.Second
	)

	pair := newTLSPair(t)

	t.Run("single node", func(t *testing.T) {
		t.Parallel()

		store, err := standalone.New(
			standalone.WithAddr(silentListener(t)),
			standalone.WithTLSConfig(pair.client),
			standalone.WithDialTimeout(dialTimeout),
			standalone.WithReadTimeout(readTimeout),
			standalone.WithMaxRetries(-1),
			standalone.WithMinIdleConns(0),
		)
		must(t, err, "New")
		t.Cleanup(func() { _ = store.Client.Close() })

		assertFailsWithin(t, deadline, store.Client.Ping)
	})

	t.Run("cluster", func(t *testing.T) {
		t.Parallel()

		addr := silentListener(t)

		store, err := rediscluster.New(
			rediscluster.WithAddrs(addr),
			rediscluster.WithTLSConfig(pair.client),
			rediscluster.WithDialTimeout(dialTimeout),
			rediscluster.WithReadTimeout(readTimeout),
			rediscluster.WithMaxRetries(-1),
			rediscluster.WithMinIdleConns(0),
			onlyNode(addr),
		)
		must(t, err, "New")
		t.Cleanup(func() { _ = store.Client.Close() })

		assertFailsWithin(t, deadline, store.Client.Ping)
	})
}
