package redis

import (
	"crypto/tls"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
)

// idleListener accepts connections and leaves them alone, so a client
// that keeps idle connections open has somewhere to connect.
func idleListener(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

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

		mu.Lock()
		defer mu.Unlock()

		for _, conn := range accepted {
			_ = conn.Close()
		}
	})

	return listener.Addr().String()
}

// TestNew_RequiresAnAddress checks a store is not built without knowing
// where the server is.
func TestNew_RequiresAnAddress(t *testing.T) {
	t.Parallel()

	for name, options := range map[string][]Option{
		"no options":    nil,
		"empty address": {WithAddr("")},
		"blank address": {WithAddr("  ")},
	} {
		store, err := New(options...)
		if err == nil || store != nil {
			t.Errorf("%s: New = (%v, %v), want an error", name, store, err)
		}
	}
}

// TestNew_EveryOptionReachesTheClient checks each option ends up in the
// configuration go-redis runs with. The dialer in particular is built by
// go-redis from the dial timeout and the TLS configuration, so those two
// arriving is what makes them effective.
func TestNew_EveryOptionReachesTheClient(t *testing.T) {
	t.Parallel()

	addr := idleListener(t)
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "cache.example.com"}

	store, err := New(
		WithAddr(addr),
		WithUsername("user"),
		WithPassword("secret"),
		WithDB(3),
		WithMaxRetries(7),
		WithDialTimeout(1500*time.Millisecond),
		WithReadTimeout(2500*time.Millisecond),
		WithWriteTimeout(3500*time.Millisecond),
		WithPoolFIFO(true),
		WithPoolSize(4),
		WithPoolTimeout(4500*time.Millisecond),
		WithTLSConfig(tlsConfig),
		WithMinIdleConns(0),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	got := store.Client.Options()

	checks := map[string]bool{
		"Addr":         got.Addr == addr,
		"Username":     got.Username == "user",
		"Password":     got.Password == "secret",
		"DB":           got.DB == 3,
		"MaxRetries":   got.MaxRetries == 7,
		"DialTimeout":  got.DialTimeout == 1500*time.Millisecond,
		"ReadTimeout":  got.ReadTimeout == 2500*time.Millisecond,
		"WriteTimeout": got.WriteTimeout == 3500*time.Millisecond,
		"PoolFIFO":     got.PoolFIFO,
		"PoolSize":     got.PoolSize == 4,
		"PoolTimeout":  got.PoolTimeout == 4500*time.Millisecond,
		"TLSConfig":    got.TLSConfig != nil && got.TLSConfig.ServerName == "cache.example.com",
		"MinIdleConns": got.MinIdleConns == 0,
	}

	for option, ok := range checks {
		if !ok {
			t.Errorf("option %s did not reach the client: %+v", option, got)
		}
	}
}

// TestNew_Defaults checks what a store uses when only the address is set,
// and that the connection is plain only because no TLS was asked for.
func TestNew_Defaults(t *testing.T) {
	t.Parallel()

	store, err := New(WithAddr(idleListener(t)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	got := store.Client.Options()

	checks := map[string]bool{
		"DialTimeout":  got.DialTimeout == constants.RedisDialTimeout,
		"ReadTimeout":  got.ReadTimeout == constants.RedisClientReadTimeout,
		"WriteTimeout": got.WriteTimeout == constants.RedisClientWriteTimeout,
		"PoolTimeout":  got.PoolTimeout == constants.RedisClientPoolTimeout,
		"PoolSize":     got.PoolSize == constants.RedisClientPoolSize,
		"MinIdleConns": got.MinIdleConns == constants.RedisClientMinIdleConns,
		"MaxRetries":   got.MaxRetries == constants.RedisClientMaxRetries,
		"TLSConfig":    got.TLSConfig == nil,
		"DB":           got.DB == 0,
	}

	for option, ok := range checks {
		if !ok {
			t.Errorf("default %s is not what the store documents: %+v", option, got)
		}
	}
}
