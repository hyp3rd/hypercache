package rediscluster

import (
	"crypto/tls"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
)

// unusedAddr returns a loopback address nothing listens on. These tests
// only look at the configuration a store ends up with; a cluster client
// connects on first use, and they never use it.
func unusedAddr(t *testing.T) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	addr := listener.Addr().String()

	err = listener.Close()
	if err != nil {
		t.Fatalf("close: %v", err)
	}

	return addr
}

// TestNew_RequiresAddresses checks a store is not built without knowing
// where the cluster is.
func TestNew_RequiresAddresses(t *testing.T) {
	t.Parallel()

	nodeA, nodeB := unusedAddr(t), unusedAddr(t)

	for name, options := range map[string][]Option{
		"no options":         nil,
		"no addresses":       {WithAddrs()},
		"an empty address":   {WithAddrs(nodeA, "")},
		"a blank address":    {WithAddrs("  ", nodeB)},
		"only blank address": {WithAddrs(" ")},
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

	nodeA, nodeB := unusedAddr(t), unusedAddr(t)
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "cache.example.com"}

	store, err := New(
		WithAddrs(nodeA, nodeB),
		WithUsername("user"),
		WithPassword("secret"),
		WithMaxRetries(7),
		WithDialTimeout(1500*time.Millisecond),
		WithReadTimeout(2500*time.Millisecond),
		WithWriteTimeout(3500*time.Millisecond),
		WithTLSConfig(tlsConfig),
		WithPoolSize(4),
		WithMinIdleConns(2),
		WithPoolTimeout(4500*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	got := store.Client.Options()

	checks := map[string]bool{
		"Addrs":        slices.Equal(got.Addrs, []string{nodeA, nodeB}),
		"Username":     got.Username == "user",
		"Password":     got.Password == "secret",
		"MaxRetries":   got.MaxRetries == 7,
		"DialTimeout":  got.DialTimeout == 1500*time.Millisecond,
		"ReadTimeout":  got.ReadTimeout == 2500*time.Millisecond,
		"WriteTimeout": got.WriteTimeout == 3500*time.Millisecond,
		"TLSConfig":    got.TLSConfig != nil && got.TLSConfig.ServerName == "cache.example.com",
		"PoolSize":     got.PoolSize == 4,
		"MinIdleConns": got.MinIdleConns == 2,
		"PoolTimeout":  got.PoolTimeout == 4500*time.Millisecond,
	}

	for option, ok := range checks {
		if !ok {
			t.Errorf("option %s did not reach the client: %+v", option, got)
		}
	}
}

// TestNew_Defaults checks what a store uses when only the addresses are
// set, and that the connections are plain only because no TLS was asked
// for.
func TestNew_Defaults(t *testing.T) {
	t.Parallel()

	store, err := New(WithAddrs(unusedAddr(t)))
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
	}

	for option, ok := range checks {
		if !ok {
			t.Errorf("default %s is not what the store documents: %+v", option, got)
		}
	}
}
