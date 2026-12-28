// Command hypercache-server runs a single HyperCache node configured
// for the distributed in-memory backend (DistMemory). It exposes three
// HTTP listeners:
//
//   - Client REST API on HYPERCACHE_API_ADDR (default :8080) — apps
//     PUT/GET/DELETE keys here.
//   - Management HTTP on HYPERCACHE_MGMT_ADDR (default :8081) — admin
//     and observability endpoints (/health, /stats, /config,
//     /dist/metrics, /cluster/*).
//   - Dist HTTP on HYPERCACHE_DIST_ADDR (default :7946) — peer-to-peer
//     replication, anti-entropy, and heartbeat.
//
// Wires graceful shutdown on SIGTERM/SIGINT: drain (so /readyz flips
// to 503 and writes return ErrDraining), then Stop. Configurable via
// environment variables in the 12-factor style for k8s / docker
// compatibility.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/goccy/go-json"
	fiber "github.com/gofiber/fiber/v3"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/freshconn"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// Defaults applied when the corresponding env var is unset. Centralized
// here so operators see one canonical reference and so the magic-number
// linter doesn't flag repeated literals at the env-parse sites.
const (
	defaultReplication  = 3
	defaultCapacity     = 100_000
	defaultVirtualNodes = 64
	defaultIndirectK    = 2
	suspectMultiplier   = 3 // suspect after = N × heartbeat interval
	deadMultiplier      = 6 // dead    after = N × heartbeat interval
	defaultHintTTL      = 30 * time.Second
	defaultHintReplay   = 200 * time.Millisecond
	defaultHeartbeat    = 1 * time.Second
	defaultRebalance    = 250 * time.Millisecond
	// Membership gossip cadence. Without an enabled gossip loop the
	// cluster has no path to re-introduce a previously-removed node:
	// peers' heartbeats only probe nodes already in their membership
	// list, and the Health endpoint is one-way. A graceful drain →
	// restart (the canonical operator workflow) leaves the restarted
	// node invisible to the rest of the cluster forever. Default 1s
	// matches the heartbeat cadence — gossip+heartbeat together
	// disseminate membership changes within a couple of ticks.
	defaultGossip = 1 * time.Second
	// Anti-entropy cadence: how often a node reconciles the keys it
	// shares with each peer. It is what repairs a replica that missed a
	// write for longer than hints are kept, and what merges the two
	// sides of a healed partition.
	defaultSync           = 30 * time.Second
	clientAPIReadTimeout  = 5 * time.Second
	clientAPIWriteTimeout = 5 * time.Second
	clientAPIIdleTimeout  = 60 * time.Second
	shutdownDeadline      = 30 * time.Second
)

// envConfig is the parsed runtime configuration. Defaults reflect a
// reasonable single-node demo posture; production deployments override
// every field via environment variables.
type envConfig struct {
	NodeID      string
	APIAddr     string
	MgmtAddr    string
	DistAddr    string
	Seeds       []string
	Replication int
	// MinClusterSize is the number of members below which the node stops
	// serving cache data (backend.WithDistMinClusterSize). Zero is off.
	MinClusterSize int
	Capacity       int
	AuthPolicy     httpauth.Policy
	APITLSCert     string
	APITLSKey      string
	APITLSCA       string
	// APITLSClientAuth is what the client API's TLS layer does with
	// client certificates once APITLSCA is set: require one from every
	// caller (the default), or verify one when it is presented and let
	// the other callers through to authenticate with a token.
	APITLSClientAuth tls.ClientAuthType
	LogLevel         slog.Level
	HintTTL          time.Duration
	HintReplay       time.Duration
	Heartbeat        time.Duration
	IndirectK        int
	RebalanceInt     time.Duration
	GossipInt        time.Duration
	SyncInt          time.Duration

	// DistAdvertise is the address peers use to reach this node, when it
	// differs from DistAddr. APIAdvertise is the base URL clients use to
	// reach its API, announced to the cluster so any node can tell a
	// client where the others are.
	DistAdvertise string
	APIAdvertise  string

	// Peer-port security. DistToken is the bearer every node presents to
	// its peers; the three TLS fields mirror the client API's. With
	// DistAllowInsecure the node starts with an open peer port even
	// though client auth is configured.
	DistToken         string
	DistTLSCert       string
	DistTLSKey        string
	DistTLSCA         string
	DistAllowInsecure bool

	// ReadConsistency and WriteConsistency are how many owners must
	// answer a read and acknowledge a write.
	ReadConsistency  backend.ConsistencyLevel
	WriteConsistency backend.ConsistencyLevel

	// ShutdownGrace is how long the node keeps serving after it starts
	// draining, so load balancers watching /readyz stop sending traffic
	// before the listener closes.
	ShutdownGrace time.Duration

	// Phase C OIDC. When OIDCIssuer is non-empty the binary
	// constructs a ServerVerify closure (see oidc.go) and
	// attaches it to AuthPolicy.ServerVerify so JWTs from the
	// configured IdP authenticate alongside the static-bearer
	// path. All four OIDC fields are required when any one is
	// set; loadConfig fails-fast on partial configuration.
	OIDCIssuer        string
	OIDCAudience      string
	OIDCIdentityClaim string // "sub" or "email"; default "sub"
	OIDCScopeClaim    string // "scope" (space-separated string) or a custom array claim; default "scope"
}

// loadConfig reads every setting from the environment and applies the
// defaults. A setting that is present but cannot be used - a missing or
// malformed auth policy file, a number or duration that does not parse,
// a negative value, an address that is not host:port - is an error: the
// binary exits rather than run on a value the operator did not choose.
func loadConfig() (envConfig, error) {
	policy, err := httpauth.LoadFromEnv()
	if err != nil {
		return envConfig{}, fmt.Errorf("load auth policy: %w", err)
	}

	var env envReader

	cfg := envConfig{
		NodeID:            envOr("HYPERCACHE_NODE_ID", hostnameOrDefault()),
		APIAddr:           envOr("HYPERCACHE_API_ADDR", ":8080"),
		MgmtAddr:          envOr("HYPERCACHE_MGMT_ADDR", ":8081"),
		DistAddr:          envOr("HYPERCACHE_DIST_ADDR", ":7946"),
		Seeds:             splitCSV(os.Getenv("HYPERCACHE_SEEDS")),
		Replication:       env.count("HYPERCACHE_REPLICATION", defaultReplication),
		MinClusterSize:    env.count("HYPERCACHE_MIN_CLUSTER_SIZE", 0),
		Capacity:          env.count("HYPERCACHE_CAPACITY", defaultCapacity),
		AuthPolicy:        policy,
		APITLSCert:        os.Getenv("HYPERCACHE_API_TLS_CERT"),
		APITLSKey:         os.Getenv("HYPERCACHE_API_TLS_KEY"),
		APITLSCA:          os.Getenv("HYPERCACHE_API_TLS_CLIENT_CA"),
		LogLevel:          parseLogLevel(envOr("HYPERCACHE_LOG_LEVEL", "info")),
		HintTTL:           env.duration("HYPERCACHE_HINT_TTL", defaultHintTTL),
		HintReplay:        env.duration("HYPERCACHE_HINT_REPLAY", defaultHintReplay),
		Heartbeat:         env.duration("HYPERCACHE_HEARTBEAT", defaultHeartbeat),
		IndirectK:         env.count("HYPERCACHE_INDIRECT_PROBE_K", defaultIndirectK),
		RebalanceInt:      env.duration("HYPERCACHE_REBALANCE_INTERVAL", defaultRebalance),
		GossipInt:         env.duration("HYPERCACHE_GOSSIP_INTERVAL", defaultGossip),
		SyncInt:           env.duration("HYPERCACHE_SYNC_INTERVAL", defaultSync),
		DistAdvertise:     os.Getenv("HYPERCACHE_DIST_ADVERTISE"),
		APIAdvertise:      os.Getenv("HYPERCACHE_API_ADVERTISE"),
		DistToken:         envOr("HYPERCACHE_DIST_TOKEN", os.Getenv(httpauth.EnvAuthToken)),
		DistTLSCert:       os.Getenv("HYPERCACHE_DIST_TLS_CERT"),
		DistTLSKey:        os.Getenv("HYPERCACHE_DIST_TLS_KEY"),
		DistTLSCA:         os.Getenv("HYPERCACHE_DIST_TLS_CA"),
		DistAllowInsecure: envBool("HYPERCACHE_DIST_ALLOW_INSECURE"),
		ShutdownGrace:     env.duration("HYPERCACHE_SHUTDOWN_GRACE", 0),
		OIDCIssuer:        os.Getenv("HYPERCACHE_OIDC_ISSUER"),
		OIDCAudience:      os.Getenv("HYPERCACHE_OIDC_AUDIENCE"),
		OIDCIdentityClaim: envOr("HYPERCACHE_OIDC_IDENTITY_CLAIM", "sub"),
		OIDCScopeClaim:    envOr("HYPERCACHE_OIDC_SCOPE_CLAIM", "scope"),
	}

	err = env.err()
	if err != nil {
		return envConfig{}, err
	}

	// Phase C: partial OIDC config is fail-fast. Either configure
	// nothing (OIDC disabled) or every required field. Identity
	// and scope claims have defaults; issuer + audience are
	// required when OIDC is enabled.
	err = validateOIDCConfig(cfg)
	if err != nil {
		return envConfig{}, err
	}

	err = validateListenAddresses(cfg)
	if err != nil {
		return envConfig{}, err
	}

	err = loadEnumSettings(&cfg)
	if err != nil {
		return envConfig{}, err
	}

	resolveAdvertisedAddresses(&cfg)

	return cfg, nil
}

// loadEnumSettings reads the settings that take one of a few words. A
// word that is not one of them stops the node: read as a default, a typo
// would silently weaken consistency or change who may connect.
func loadEnumSettings(cfg *envConfig) error {
	var err error

	cfg.ReadConsistency, err = envConsistency("HYPERCACHE_READ_CONSISTENCY", backend.ConsistencyOne)
	if err != nil {
		return err
	}

	cfg.WriteConsistency, err = envConsistency("HYPERCACHE_WRITE_CONSISTENCY", backend.ConsistencyQuorum)
	if err != nil {
		return err
	}

	cfg.APITLSClientAuth, err = envClientAuth("HYPERCACHE_API_TLS_CLIENT_AUTH")

	return err
}

// errBadListenAddress reports a listen address that is not host:port.
var errBadListenAddress = ewrap.New("listen address must be host:port (the host may be empty)")

// validateListenAddresses rejects listen addresses the node could not
// bind. A typo here used to leave the node running without the listener
// in question.
func validateListenAddresses(cfg envConfig) error {
	addrs := []struct{ name, value string }{
		{"HYPERCACHE_API_ADDR", cfg.APIAddr},
		{"HYPERCACHE_MGMT_ADDR", cfg.MgmtAddr},
		{"HYPERCACHE_DIST_ADDR", cfg.DistAddr},
	}

	for _, addr := range addrs {
		_, port, err := net.SplitHostPort(addr.value)
		if err != nil || port == "" {
			return fmt.Errorf("%s=%q: %w", addr.name, addr.value, errBadListenAddress)
		}
	}

	return nil
}

// resolveAdvertisedAddresses fills in the addresses this node announces
// when the operator did not set them.
//
// The peer address defaults to the listen address. A listen address
// without a host (":7946") cannot be dialed by anyone else, so the
// hostname is announced in its place. The client API URL defaults to
// that same host on the API port: in a container network or a
// StatefulSet the name that reaches the peer port reaches the API too.
func resolveAdvertisedAddresses(cfg *envConfig) {
	if cfg.DistAdvertise == "" {
		host, port, err := net.SplitHostPort(cfg.DistAddr)
		if err == nil && unspecifiedHost(host) {
			cfg.DistAdvertise = net.JoinHostPort(hostnameOrDefault(), port)
		}
	}

	if cfg.APIAdvertise != "" {
		cfg.APIAdvertise = strings.TrimRight(cfg.APIAdvertise, "/")

		return
	}

	peerAddr := cfg.DistAdvertise
	if peerAddr == "" {
		peerAddr = cfg.DistAddr
	}

	host, _, hostErr := net.SplitHostPort(peerAddr)
	_, apiPort, portErr := net.SplitHostPort(cfg.APIAddr)

	if hostErr != nil || portErr != nil || host == "" {
		return // nothing sensible to announce; clients fall back to their seeds
	}

	scheme := "http"
	if cfg.APITLSCert != "" {
		scheme = "https"
	}

	cfg.APIAdvertise = scheme + "://" + net.JoinHostPort(host, apiPort)
}

// unspecifiedHost reports whether host is empty or a wildcard address.
func unspecifiedHost(host string) bool {
	if host == "" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsUnspecified()
}

// errOIDCMissingAudience / errOIDCMissingIssuer are the sentinel
// errors loadConfig wraps when the OIDC env vars are partially
// configured. Static sentinels (vs ad-hoc fmt.Errorf) keep err113
// happy and let callers `errors.Is` against the specific
// misconfiguration.
var (
	errOIDCMissingAudience = ewrap.New("HYPERCACHE_OIDC_ISSUER set without HYPERCACHE_OIDC_AUDIENCE")
	errOIDCMissingIssuer   = ewrap.New("HYPERCACHE_OIDC_AUDIENCE set without HYPERCACHE_OIDC_ISSUER")
)

// validateOIDCConfig returns nil when OIDC is either fully
// configured or fully disabled. Returns a wrapped sentinel when
// only one of (issuer, audience) is set — partial config is the
// most common operator misconfiguration and we want it to surface
// at boot rather than as silent 401s on JWT-bearing requests.
func validateOIDCConfig(cfg envConfig) error {
	if cfg.OIDCIssuer != "" && cfg.OIDCAudience == "" {
		return fmt.Errorf("%w: both are required when OIDC is enabled", errOIDCMissingAudience)
	}

	if cfg.OIDCAudience != "" && cfg.OIDCIssuer == "" {
		return fmt.Errorf("%w: both are required when OIDC is enabled", errOIDCMissingIssuer)
	}

	return nil
}

// attachOIDCVerifier builds the OIDC verifier (when configured)
// and attaches it to cfg.AuthPolicy.ServerVerify BEFORE
// buildHyperCache and registerClientRoutes capture the policy by
// value. The discovery RPC against the IdP happens here
// (blocking) so a misconfigured issuer URL surfaces as a
// fail-fast at startup rather than silent 401s on every
// JWT-bearing request later.
//
// Returns false when verifier construction failed (caller should
// exit non-zero); true on success or when OIDC is disabled.
//
// Extracted from run() to keep its function-length under revive's
// 75-line cap; the verifier-construction step is naturally
// self-contained (one input, one output, one side effect on
// cfg.AuthPolicy).
func attachOIDCVerifier(ctx context.Context, cfg *envConfig, logger *slog.Logger) bool {
	if cfg.OIDCIssuer == "" {
		return true
	}

	verifier, err := buildOIDCVerifier(ctx, *cfg)
	if err != nil {
		logger.Error("oidc verifier construction failed", slog.Any("err", err))

		return false
	}

	cfg.AuthPolicy.ServerVerify = verifier

	return true
}

// envOr returns os.Getenv(key) or fallback when unset/empty.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}

	return fallback
}

// errBadSetting reports an environment setting that is present and
// cannot be used.
var errBadSetting = ewrap.New("invalid setting")

// envReader parses typed settings from the environment and remembers
// every one that could not be used, so that a startup with several
// mistakes reports all of them at once.
type envReader struct {
	problems []error
}

// count parses a non-negative integer, returning fallback when the
// variable is unset.
func (r *envReader) count(key string, fallback int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}

	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 {
		r.problems = append(r.problems, fmt.Errorf("%w: %s=%q is not a non-negative integer", errBadSetting, key, raw))

		return fallback
	}

	return n
}

// duration parses a non-negative Go duration ("250ms", "30s"), returning
// fallback when the variable is unset.
func (r *envReader) duration(key string, fallback time.Duration) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}

	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < 0 {
		r.problems = append(r.problems, fmt.Errorf("%w: %s=%q is not a non-negative duration such as 500ms or 30s", errBadSetting, key, raw))

		return fallback
	}

	return d
}

// err returns every problem met so far as one error, or nil.
func (r *envReader) err() error { return errors.Join(r.problems...) }

// errBadConsistency reports a consistency level that is not one of the
// three the cluster knows.
var errBadConsistency = ewrap.New("consistency level must be one, quorum or all")

// envConsistency parses a consistency level from env. Unset keeps the
// fallback; anything else than the three levels is refused, because a
// typo silently read as a weaker level would go unnoticed.
func envConsistency(key string, fallback backend.ConsistencyLevel) (backend.ConsistencyLevel, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "":
		return fallback, nil
	case "one":
		return backend.ConsistencyOne, nil
	case "quorum":
		return backend.ConsistencyQuorum, nil
	case "all":
		return backend.ConsistencyAll, nil
	default:
		return fallback, fmt.Errorf("%s=%q: %w", key, os.Getenv(key), errBadConsistency)
	}
}

// errBadClientAuth reports a client-certificate mode that is not one of
// the two the listener knows.
var errBadClientAuth = ewrap.New("client certificate mode must be require or optional")

// envClientAuth parses what the client API does with client certificates
// when a client CA is configured. Unset means require, which is what a
// client CA has always meant here; a typo is refused, because read as
// the other mode it would either lock callers out or let them in.
func envClientAuth(key string) (tls.ClientAuthType, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "", "require":
		return tls.RequireAndVerifyClientCert, nil
	case "optional":
		return tls.VerifyClientCertIfGiven, nil
	default:
		return tls.RequireAndVerifyClientCert, fmt.Errorf("%s=%q: %w", key, os.Getenv(key), errBadClientAuth)
	}
}

// envBool reports whether an env var is set to a true value ("1", "t",
// "true" in any case). Unset or anything else is false.
func envBool(key string) bool {
	value, err := strconv.ParseBool(os.Getenv(key))

	return err == nil && value
}

// splitCSV trims spaces and splits a comma-separated string. Empty
// input returns nil so the dist seed list distinguishes "no seeds"
// from "[empty]".
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}

	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))

	for _, p := range parts {
		t := strings.TrimSpace(p)
		if t != "" {
			out = append(out, t)
		}
	}

	return out
}

// parseLogLevel maps a log-level env string to slog.Level. Unknown
// values fall back to Info; the caller can also set an explicit level
// via slog handler options.
func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// hostnameOrDefault picks os.Hostname() or "node" as a last-resort
// node ID. Stable per-container in Docker (container id) and per-pod
// in k8s.
func hostnameOrDefault() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "node"
	}

	return h
}

// buildHyperCache wires DistMemory + management HTTP into a HyperCache
// configured per the env config. The returned cache is started and
// owns the dist + management HTTP listeners; the caller adds the
// client API server separately and is responsible for graceful Stop.
func buildHyperCache(ctx context.Context, cfg envConfig, logger *slog.Logger) (*hypercache.HyperCache[backend.DistMemory], error) {
	hcCfg, err := hypercache.NewConfig[backend.DistMemory](constants.DistMemoryBackend)
	if err != nil {
		return nil, fmt.Errorf("build hypercache config: %w", err)
	}

	distOpts, err := distOptions(cfg, logger)
	if err != nil {
		return nil, err
	}

	hcCfg.DistMemoryOptions = distOpts

	// Phase C2: light up scope enforcement on the management port.
	// /health stays public (k8s liveness probes carry no creds).
	// Read-or-better is required for the observability surface
	// (/stats, /config, /dist/*, /cluster/*); admin scope is
	// required for the cluster-mutating control routes (/evict,
	// /clear, /trigger-expiration). Closes a long-standing gap
	// where the mgmt port was fully unauthenticated server-side
	// while the monitor's proxy carried the only check.
	//
	// Closure captures cfg.AuthPolicy by value — Policy is value-
	// semantic and safe for concurrent use after construction;
	// see pkg/httpauth/policy.go.
	policy := cfg.AuthPolicy
	mgmtReadAuth := func(fiberCtx fiber.Ctx) error {
		return policy.Verify(fiberCtx, httpauth.ScopeRead)
	}
	mgmtAdminAuth := func(fiberCtx fiber.Ctx) error {
		return policy.Verify(fiberCtx, httpauth.ScopeAdmin)
	}

	hcCfg.HyperCacheOptions = append(
		hcCfg.HyperCacheOptions,
		hypercache.WithManagementHTTP[backend.DistMemory](
			cfg.MgmtAddr,
			hypercache.WithMgmtAuth(mgmtReadAuth),
			hypercache.WithMgmtControlAuth(mgmtAdminAuth),
		),
		// Surfaces eviction/expiration loop start, per-tick activity,
		// and the cluster-join startup summary in the binary's JSON
		// log stream. Without this the HyperCache wrapper runs silent.
		hypercache.WithLogger[backend.DistMemory](logger),
	)

	hc, err := hypercache.New(ctx, hypercache.GetDefaultManager(), hcCfg)
	if err != nil {
		return nil, fmt.Errorf("construct hypercache: %w", err)
	}

	return hc, nil
}

// distOptions translates the env config into the distributed backend's
// options.
func distOptions(cfg envConfig, logger *slog.Logger) ([]backend.DistMemoryOption, error) {
	peerTLS, err := buildDistTLSConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build peer TLS config: %w", err)
	}

	opts := []backend.DistMemoryOption{
		backend.WithDistNode(cfg.NodeID, cfg.DistAddr),
		backend.WithDistAdvertiseAddr(cfg.DistAdvertise),
		backend.WithDistAPIURL(cfg.APIAdvertise),
		backend.WithDistSeeds(cfg.Seeds),
		backend.WithDistReplication(cfg.Replication),
		backend.WithDistMinClusterSize(cfg.MinClusterSize),
		backend.WithDistCapacity(cfg.Capacity),
		backend.WithDistVirtualNodes(defaultVirtualNodes),
		backend.WithDistReadConsistency(cfg.ReadConsistency),
		backend.WithDistWriteConsistency(cfg.WriteConsistency),
		backend.WithDistHeartbeat(cfg.Heartbeat, suspectMultiplier*cfg.Heartbeat, deadMultiplier*cfg.Heartbeat),
		backend.WithDistIndirectProbes(cfg.IndirectK, cfg.Heartbeat/2),
		backend.WithDistGossipInterval(cfg.GossipInt),
		backend.WithDistMerkleAutoSync(cfg.SyncInt),
		backend.WithDistHintTTL(cfg.HintTTL),
		backend.WithDistHintReplayInterval(cfg.HintReplay),
		backend.WithDistRebalanceInterval(cfg.RebalanceInt),
		backend.WithDistLogger(logger),
	}

	// The peer credential is separate from the client API's policy: the
	// cluster is one trust domain in which every node holds the same
	// token, whatever identities and scopes clients are given.
	if cfg.DistToken != "" {
		opts = append(opts, backend.WithDistHTTPAuth(backend.DistHTTPAuth{Token: cfg.DistToken}))
	}

	if peerTLS != nil {
		opts = append(opts, backend.WithDistHTTPLimits(backend.DistHTTPLimits{TLSConfig: peerTLS}))
	}

	return opts, nil
}

// buildDistTLSConfig assembles the TLS configuration of the peer port, or
// nil for plaintext. Cert and key enable TLS; adding a CA makes it
// mutual: a node then only talks to peers presenting a certificate the
// CA signed, and verifies the peers it dials against the same CA.
func buildDistTLSConfig(cfg envConfig) (*tls.Config, error) {
	if cfg.DistTLSCert == "" && cfg.DistTLSKey == "" {
		if cfg.DistTLSCA != "" {
			return nil, errDistTLSPartial
		}

		return nil, nil //nolint:nilnil // documented "no TLS" sentinel
	}

	if cfg.DistTLSCert == "" || cfg.DistTLSKey == "" {
		return nil, errDistTLSPartial
	}

	cert, err := tls.LoadX509KeyPair(cfg.DistTLSCert, cfg.DistTLSKey)
	if err != nil {
		return nil, fmt.Errorf("load peer TLS keypair: %w", err)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	if cfg.DistTLSCA == "" {
		return tlsCfg, nil
	}

	caPEM, err := os.ReadFile(cfg.DistTLSCA)
	if err != nil {
		return nil, fmt.Errorf("read peer CA bundle %s: %w", cfg.DistTLSCA, err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%w: %s", errDistTLSNoPEMInCA, cfg.DistTLSCA)
	}

	tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	tlsCfg.ClientCAs = pool
	tlsCfg.RootCAs = pool

	return tlsCfg, nil
}

// nodeContext bundles the per-server values handlers need so they can
// surface routing information (this node's ID, the ring's owners for
// a key) in their responses without re-deriving from the raw fiber
// context every call.
type nodeContext struct {
	hc     *hypercache.HyperCache[backend.DistMemory]
	nodeID string
}

// errorResponse is the canonical JSON error shape for the client API.
// Every 4xx / 5xx response carries this payload — operators can grep
// `code` to classify failures without parsing free-text messages.
type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// API error codes — kept as string constants for stable identity in
// machine-readable consumers (alerting rules, client SDKs).
const (
	codeBadRequest = "BAD_REQUEST"
	codeNotFound   = "NOT_FOUND"
	codeDraining   = "DRAINING"
	codeInternal   = "INTERNAL"
	// codeNoRoute marks a request for a path or method the API does not
	// serve, as opposed to codeNotFound, a key that is not in the cache.
	codeNoRoute = "NO_ROUTE"
	// codeUnauthorized marks a request without a credential the node
	// accepts; codeForbidden one whose credential lacks the scope the
	// route requires.
	codeUnauthorized = "UNAUTHORIZED"
	codeForbidden    = "FORBIDDEN"
	// codeQuorumFailed marks a write or a delete that fewer owners
	// acknowledged than the write consistency level asks for. The node
	// that answers is working; the cluster is short of reachable owners.
	// The write stays on the owners that took it and is hinted to the
	// rest, so it may still take effect everywhere.
	codeQuorumFailed = "QUORUM_FAILED"
	// codeClusterTooSmall marks a request refused because the node sees
	// fewer cluster members than its minimum: it is alone or on the small
	// side of a partition. It did nothing; another node may serve.
	codeClusterTooSmall = "CLUSTER_TOO_SMALL"
)

// Messages of the auth rejections. They say nothing about which kind of
// credential was looked for or why it did not match.
const (
	msgUnauthorized = "unauthorized"
	msgForbidden    = "forbidden"
)

// msgQuorumFailed is the message of a write that missed its consistency
// level on a single-key route. A batch item carries the same code.
const msgQuorumFailed = "too few owners acknowledged the write for its consistency level; it may still take effect"

// msgClusterTooSmall is the message of a request refused by a node below
// its minimum cluster size.
const msgClusterTooSmall = "node sees fewer cluster members than its minimum and is not serving; ask another node"

// TLS-config sentinel errors returned by buildAPITLSConfig. Wrapped
// via fmt.Errorf at construction time so callers see the field
// name + path; matched via errors.Is for control-flow.
var (
	errAPITLSPartial    = ewrap.New("HYPERCACHE_API_TLS_CERT and HYPERCACHE_API_TLS_KEY must both be set")
	errAPITLSNoPEMInCA  = ewrap.New("HYPERCACHE_API_TLS_CLIENT_CA: no PEM certificates parsed from file")
	errDistTLSPartial   = ewrap.New("HYPERCACHE_DIST_TLS_CERT and HYPERCACHE_DIST_TLS_KEY must both be set (HYPERCACHE_DIST_TLS_CA needs both)")
	errDistTLSNoPEMInCA = ewrap.New("HYPERCACHE_DIST_TLS_CA: no PEM certificates parsed from file")
)

// clientRoute is one route of the client API.
type clientRoute struct {
	method string
	path   string
	// scope is what a caller must hold to use the route. Empty marks a
	// public route: liveness and readiness probes and the API
	// description are reachable without credentials.
	scope   httpauth.Scope
	handler func(c fiber.Ctx, nodeCtx *nodeContext) error
	// data marks a route that reads or writes cache content. A node
	// below its minimum cluster size refuses those; see servingOnly.
	data bool
}

// clientRoutes is the client API: every route the listener serves, the
// scope each requires and its handler. Routes exist only by being listed
// here, so the tests that check every route is documented and every
// protected route refuses anonymous callers read this same table and
// cannot miss one.
//
// Order matters where a literal path and a parameterized one overlap:
// /v1/cache/keys comes before /v1/cache/:key, which would otherwise
// capture it with key="keys".
func clientRoutes() []clientRoute {
	return []clientRoute{
		{method: fiber.MethodGet, path: "/healthz", handler: handleHealthz},
		{method: fiber.MethodGet, path: "/readyz", handler: handleReadyz},
		{method: fiber.MethodGet, path: "/v1/openapi.yaml", handler: handleOpenAPISpec},

		{method: fiber.MethodGet, path: "/v1/cache/keys", scope: httpauth.ScopeRead, handler: handleListKeys, data: true},
		{method: fiber.MethodPut, path: "/v1/cache/:key", scope: httpauth.ScopeWrite, handler: handlePut, data: true},
		{method: fiber.MethodGet, path: "/v1/cache/:key", scope: httpauth.ScopeRead, handler: handleGet, data: true},
		{method: fiber.MethodHead, path: "/v1/cache/:key", scope: httpauth.ScopeRead, handler: handleHead, data: true},
		{method: fiber.MethodDelete, path: "/v1/cache/:key", scope: httpauth.ScopeWrite, handler: handleDelete, data: true},
		{method: fiber.MethodGet, path: "/v1/owners/:key", scope: httpauth.ScopeRead, handler: handleOwners},
		{method: fiber.MethodGet, path: "/v1/cluster/topology", scope: httpauth.ScopeRead, handler: handleTopology},
		{method: fiber.MethodGet, path: "/v1/me", scope: httpauth.ScopeRead, handler: func(c fiber.Ctx, _ *nodeContext) error { return handleMe(c) }},
		{
			method: fiber.MethodGet, path: "/v1/me/can", scope: httpauth.ScopeRead,
			handler: func(c fiber.Ctx, _ *nodeContext) error { return handleCan(c) },
		},

		{method: fiber.MethodPost, path: "/v1/cache/batch/get", scope: httpauth.ScopeRead, handler: handleBatchGet, data: true},
		{method: fiber.MethodPost, path: "/v1/cache/batch/put", scope: httpauth.ScopeWrite, handler: handleBatchPut, data: true},
		{method: fiber.MethodPost, path: "/v1/cache/batch/delete", scope: httpauth.ScopeWrite, handler: handleBatchDelete, data: true},
	}
}

// registerClientRoutes wires the client API onto the fiber app, each
// route behind the scope it requires.
//
// When the policy is unconfigured (zero Policy with AllowAnonymous
// false), every protected route answers 401 - fail-closed by design. The
// binary turns AllowAnonymous on only for a node started with no auth
// settings at all (see settleAnonymousAccess).
func registerClientRoutes(app *fiber.App, policy httpauth.Policy, nodeCtx *nodeContext) {
	for _, route := range clientRoutes() {
		handler := func(c fiber.Ctx) error { return route.handler(c, nodeCtx) }
		if route.data {
			handler = servingOnly(nodeCtx, handler)
		}

		if route.scope == "" {
			app.Add([]string{route.method}, route.path, handler)

			continue
		}

		app.Add([]string{route.method}, route.path, policy.Middleware(route.scope), handler)
	}
}

// servingOnly wraps the handler of a route that reads or writes cache
// content. While the node sees fewer cluster members than its minimum
// (HYPERCACHE_MIN_CLUSTER_SIZE) it is alone or on the small side of a
// partition: a write there could diverge from the rest of the cluster and
// a read could return what the rest has replaced or deleted. The route
// answers 503 then, with a code that tells a client to ask another node,
// where a plain miss would have ended its search.
func servingOnly(nodeCtx *nodeContext, next fiber.Handler) fiber.Handler {
	return func(c fiber.Ctx) error {
		if nodeCtx.hc.DistClusterTooSmall() {
			return jsonErr(c, fiber.StatusServiceUnavailable, codeClusterTooSmall, msgClusterTooSmall)
		}

		return next(c)
	}
}

// handleHealthz answers liveness probes: the process is up and serving.
func handleHealthz(c fiber.Ctx, _ *nodeContext) error { return c.SendString("ok") }

// handleReadyz answers readiness probes and load balancers. A node is not
// ready while it is still pulling the data it shares with its peers
// after a start, and no longer ready once it drains. Orchestrators that
// wait for readiness before restarting the next node therefore never
// take down the copies a restarted node has yet to recover. A node below
// its minimum cluster size is not ready either: it serves no cache data,
// so traffic belongs on the nodes that do.
func handleReadyz(c fiber.Ctx, nodeCtx *nodeContext) error {
	switch {
	case nodeCtx.hc.DistIsDraining():
		return c.Status(fiber.StatusServiceUnavailable).SendString("draining")
	case !nodeCtx.hc.DistReady():
		return c.Status(fiber.StatusServiceUnavailable).SendString("starting")
	case nodeCtx.hc.DistClusterTooSmall():
		return c.Status(fiber.StatusServiceUnavailable).SendString("cluster too small")
	default:
		return c.SendString("ready")
	}
}

// handleOpenAPISpec serves the API description embedded at build time, so
// it always matches the binary answering.
func handleOpenAPISpec(c fiber.Ctx, _ *nodeContext) error {
	c.Set(fiber.HeaderContentType, "application/yaml")

	return c.Send(openapiSpec)
}

// topologyMember is one member in the response of GET /v1/cluster/topology.
type topologyMember struct {
	ID     string `json:"id"`
	APIURL string `json:"api_url"`
	State  string `json:"state"`
}

// topologyResponse is the response of GET /v1/cluster/topology: the
// members this node knows and the two ring parameters a client needs to
// work out which members own a key.
type topologyResponse struct {
	NodeID       string           `json:"node_id"`
	Replication  int              `json:"replication"`
	VirtualNodes int              `json:"virtual_nodes"`
	Members      []topologyMember `json:"members"`
}

// handleTopology implements GET /v1/cluster/topology.
func handleTopology(c fiber.Ctx, nodeCtx *nodeContext) error {
	topology, ok := nodeCtx.hc.ClusterTopology()
	if !ok {
		return jsonErr(c, fiber.StatusNotFound, codeNotFound, "this node is not part of a cluster")
	}

	resp := topologyResponse{
		NodeID:       topology.NodeID,
		Replication:  topology.Replication,
		VirtualNodes: topology.VirtualNodes,
		Members:      make([]topologyMember, 0, len(topology.Members)),
	}

	for _, member := range topology.Members {
		resp.Members = append(resp.Members, topologyMember(member))
	}

	return c.JSON(resp)
}

// runClientAPI builds and starts the client REST API. Returns the
// fiber app so main can shut it down on signal. The provided
// httpauth.Policy gates every protected route — see clientRoutes for
// the per-route scope mapping.
//
// TLS posture (controlled via cfg, mirroring dist's pattern):
//
//   - cfg.APITLSCert + cfg.APITLSKey both set → standard TLS.
//   - Adding cfg.APITLSCA → mTLS. Every caller must present a
//     certificate the CA signed, unless cfg.APITLSClientAuth makes
//     certificates optional, in which case a caller without one goes
//     on to authenticate with a token. The verified peer cert's
//     Subject CN is what httpauth.Policy.CertIdentities matches
//     against.
//   - Either field empty → plaintext on cfg.APIAddr.
//
// The listener is bound before this returns: an address that cannot be
// bound is a startup failure the operator sees, not a line in the log
// of a process that runs on without its API.
func runClientAPI(
	ctx context.Context,
	cfg envConfig,
	hc *hypercache.HyperCache[backend.DistMemory],
	logger *slog.Logger,
) (*clientAPI, error) {
	app := newClientApp(logger)
	silent := freshconn.Attach(app)

	registerClientRoutes(app, cfg.AuthPolicy, &nodeContext{hc: hc, nodeID: cfg.NodeID})

	tlsCfg, err := buildAPITLSConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build client API TLS config: %w", err)
	}

	var listenCfg net.ListenConfig

	ln, err := listenCfg.Listen(ctx, "tcp", cfg.APIAddr)
	if err != nil {
		return nil, fmt.Errorf("client API listen %s: %w", cfg.APIAddr, err)
	}

	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
	}

	go serveClientAPI(app, ln, logger)

	return &clientAPI{app: app, silent: silent}, nil
}

// clientAPI is the running client API listener.
type clientAPI struct {
	app *fiber.App
	// silent follows the connections that have not sent anything.
	silent *freshconn.Tracker
}

// Shutdown stops the listener. Requests in progress finish, within ctx.
// A connection that never sent a request holds nothing to finish and is
// closed after a short grace instead of being waited for: load balancers
// and HTTP clients keep such connections open as a matter of course.
func (a *clientAPI) Shutdown(ctx context.Context) error {
	return a.silent.Shutdown(ctx, a.app)
}

// newClientApp creates the fiber app of the client API. A handler that
// panics answers 500 instead of taking the node down, and every error
// the framework raises itself - an unknown route, a body over the limit,
// a recovered panic - is answered in the API's JSON error shape.
func newClientApp(logger *slog.Logger) *fiber.App {
	app := fiber.New(fiber.Config{
		AppName:      "hypercache-server",
		ReadTimeout:  clientAPIReadTimeout,
		WriteTimeout: clientAPIWriteTimeout,
		IdleTimeout:  clientAPIIdleTimeout,
		ErrorHandler: clientErrorHandler(logger),
	})

	app.Use(recoverer.New())

	return app
}

// clientErrorHandler answers errors that reach the framework.
func clientErrorHandler(logger *slog.Logger) fiber.ErrorHandler {
	return func(c fiber.Ctx, err error) error {
		var raised *fiber.Error

		if !errors.As(err, &raised) {
			// Not a framework error: a handler returned it, or panicked.
			// The cause goes to the log, not to the caller.
			logger.Error("client API request failed", slog.String("path", c.Path()), slog.Any("err", err))

			return jsonErr(c, fiber.StatusInternalServerError, codeInternal, "internal error")
		}

		switch {
		case raised.Code == fiber.StatusUnauthorized:
			return jsonErr(c, raised.Code, codeUnauthorized, msgUnauthorized)
		case raised.Code == fiber.StatusForbidden:
			return jsonErr(c, raised.Code, codeForbidden, msgForbidden)
		case raised.Code == fiber.StatusNotFound || raised.Code == fiber.StatusMethodNotAllowed:
			return jsonErr(c, raised.Code, codeNoRoute, raised.Message)
		case raised.Code >= fiber.StatusInternalServerError:
			return jsonErr(c, raised.Code, codeInternal, raised.Message)
		default:
			return jsonErr(c, raised.Code, codeBadRequest, raised.Message)
		}
	}
}

// serveClientAPI serves the client API on a bound listener until the app
// is shut down.
func serveClientAPI(app *fiber.App, ln net.Listener, logger *slog.Logger) {
	err := app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("client API listener exited", slog.Any("err", err))
	}
}

// buildAPITLSConfig assembles the *tls.Config the API listener
// should use, or nil for the plaintext default. CERT+KEY are the
// minimum for TLS; adding CA upgrades to mTLS with
// RequireAndVerifyClientCert (the only mode that gives the auth
// middleware a verified peer cert to map to a CertIdentity).
//
// Returns an error when CERT or KEY is set but the other is missing
// — that shape is operator-misconfiguration, not "TLS off." Don't
// silently fall through to plaintext when the operator clearly
// asked for TLS but typo'd one of the paths.
func buildAPITLSConfig(cfg envConfig) (*tls.Config, error) {
	if cfg.APITLSCert == "" && cfg.APITLSKey == "" {
		return nil, nil //nolint:nilnil // documented "no TLS" sentinel
	}

	if cfg.APITLSCert == "" || cfg.APITLSKey == "" {
		return nil, errAPITLSPartial
	}

	cert, err := tls.LoadX509KeyPair(cfg.APITLSCert, cfg.APITLSKey)
	if err != nil {
		return nil, fmt.Errorf("load TLS keypair: %w", err)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	if cfg.APITLSCA == "" {
		return tlsCfg, nil
	}

	caPEM, err := os.ReadFile(cfg.APITLSCA)
	if err != nil {
		return nil, fmt.Errorf("read client CA bundle %s: %w", cfg.APITLSCA, err)
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%w: %s", errAPITLSNoPEMInCA, cfg.APITLSCA)
	}

	// A config built in code may leave the mode unset; a client CA
	// without one keeps meaning what it always did.
	tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	if cfg.APITLSClientAuth == tls.VerifyClientCertIfGiven {
		tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
	}

	tlsCfg.ClientCAs = pool

	return tlsCfg, nil
}

// jsonErr writes the canonical errorResponse with the given status
// + code + message. Centralized so every error path emits the same
// shape regardless of which handler is failing.
func jsonErr(c fiber.Ctx, status int, code, msg string) error {
	return c.Status(status).JSON(errorResponse{Error: msg, Code: code})
}

// classifyAndRespond maps a service-level error to the right HTTP
// status + code. Keeps the per-handler error-handling tight and
// guarantees that adding a new sentinel anywhere in the stack only
// needs one update site.
func classifyAndRespond(c fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, sentinel.ErrDraining):
		return jsonErr(c, fiber.StatusServiceUnavailable, codeDraining, "node is draining; redirect to a peer")
	case errors.Is(err, sentinel.ErrNotOwner):
		return jsonErr(c, fiber.StatusServiceUnavailable, codeInternal, "no ring owners for key (cluster initializing?)")
	case errors.Is(err, sentinel.ErrQuorumFailed):
		return jsonErr(c, fiber.StatusServiceUnavailable, codeQuorumFailed, msgQuorumFailed)
	case errors.Is(err, sentinel.ErrClusterTooSmall):
		return jsonErr(c, fiber.StatusServiceUnavailable, codeClusterTooSmall, msgClusterTooSmall)
	case callerError(err):
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, err.Error())
	default:
		return jsonErr(c, fiber.StatusInternalServerError, codeInternal, err.Error())
	}
}

// callerError reports whether err says the request itself cannot be
// served as written, whichever node receives it.
func callerError(err error) bool {
	return errors.Is(err, sentinel.ErrInvalidKey) ||
		errors.Is(err, sentinel.ErrKeyTooLong) ||
		errors.Is(err, sentinel.ErrNilValue) ||
		errors.Is(err, sentinel.ErrInvalidExpiration)
}

// putResponse documents the JSON shape returned on a successful PUT.
// Owners + Node let the operator immediately see where the value
// landed in the ring — invaluable when debugging cluster topology
// without having to chase /dist/owners on the management HTTP.
type putResponse struct {
	Key    string   `json:"key"`
	Stored bool     `json:"stored"`
	TTLMs  int64    `json:"ttl_ms,omitempty"`
	Bytes  int      `json:"bytes"`
	Node   string   `json:"node"`
	Owners []string `json:"owners"`
}

// deleteResponse mirrors putResponse for DELETE — owners are useful
// because the deletion fans out to every replica in the ring.
type deleteResponse struct {
	Key     string   `json:"key"`
	Deleted bool     `json:"deleted"`
	Node    string   `json:"node"`
	Owners  []string `json:"owners"`
}

// ownersResponse is the body of GET /v1/owners/:key — pure visibility
// endpoint that mirrors what the dist HTTP server reports to peers.
type ownersResponse struct {
	Key    string   `json:"key"`
	Owners []string `json:"owners"`
	Node   string   `json:"node"`
}

// listKeysResponse is the body of GET /v1/cache/keys — operator-
// facing key browser. `NextCursor` is empty on the last page;
// `TotalMatched` is the full deduplicated matched set (capped by
// `max`). `Truncated` reports that the cluster-wide cap was hit
// and the operator should refine the pattern. `PartialNodes`
// lists peers whose fan-out failed; their keys may be missing.
type listKeysResponse struct {
	// Keys is one page of the listing, in key order.
	Keys []string `json:"keys"`
	// NextCursor continues the listing after the last key of this page.
	// It is empty on the last page.
	NextCursor string `json:"next_cursor"`
	// TotalMatched is how many keys match in the whole cluster, counted
	// by each key's primary owner.
	TotalMatched int      `json:"total_matched"`
	Node         string   `json:"node"`
	PartialNodes []string `json:"partial_nodes,omitempty"`
}

// Bounds of a page of the key listing. A page costs every node one scan
// of its keys and one page on the wire, so the cap bounds the response,
// not the work the listing can be asked to do.
const (
	listKeysDefaultLimit = 100
	listKeysMaxLimit     = 500
)

// errMissingPathKey is returned when the :key path segment is empty.
var errMissingPathKey = ewrap.New("missing key in path")

// errKeyTooLong is returned for a key over the cache's limit.
var errKeyTooLong = ewrap.New("key is longer than " + strconv.Itoa(backend.MaxDistKeyBytes) + " bytes")

// pathKey returns the cache key named by the :key path segment.
//
// Two things happen to the raw parameter before it is used as a key. It
// is percent-decoded, so a key means the same thing on the single-key
// routes as it does inside a batch request body. And it is copied:
// fiber hands out a string backed by a buffer it reuses for the next
// request, while the cache keeps the key for as long as the entry, the
// hint or the tombstone built from it lives.
func pathKey(c fiber.Ctx) (string, error) {
	raw := c.Params("key")
	if raw == "" {
		return "", errMissingPathKey
	}

	key, err := url.PathUnescape(raw)
	if err != nil {
		return "", ewrap.Wrap(err, "invalid key in path")
	}

	if len(key) > backend.MaxDistKeyBytes {
		return "", errKeyTooLong
	}

	return strings.Clone(key), nil
}

// listingRouteName is the one key the single-key routes cannot carry:
// GET /v1/cache/keys is the key listing, so a value stored under that
// name here could never be read back here.
const listingRouteName = "keys"

var errListingRouteName = ewrap.New(
	`the key "keys" is the name of the listing route: read, write and delete it through the batch routes`,
)

// writableKey returns the key a single-key write or delete names. It
// refuses the name of the listing route instead of accepting a key whose
// GET would answer with the listing.
func writableKey(c fiber.Ctx) (string, error) {
	key, err := pathKey(c)
	if err != nil {
		return "", err
	}

	if key == listingRouteName {
		return "", errListingRouteName
	}

	return key, nil
}

// handlePut implements PUT /v1/cache/:key.
// Body is the raw value (any content type). Optional ?ttl=<dur>
// applies a relative expiration; empty/absent means no expiration.
// Returns 200 with a putResponse body summarizing key, ttl, bytes
// stored, the writing node's ID, and the ring owners — the
// owners list is the operator's visibility into where the value
// actually landed across the cluster.
func handlePut(c fiber.Ctx, nodeCtx *nodeContext) error {
	key, keyErr := writableKey(c)
	if keyErr != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, keyErr.Error())
	}

	ttl := time.Duration(0)

	if raw := c.Query("ttl"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, "invalid ttl: "+err.Error())
		}

		ttl = parsed
	}

	// BodyRaw, not Body: the value is opaque bytes. Body would decode a
	// Content-Encoding the client set, and on a decode failure it returns
	// the error text as if it were the body — which was then stored.
	body := c.BodyRaw()

	value := make([]byte, len(body))
	copy(value, body) // detach from fiber's pooled body buffer

	err := nodeCtx.hc.Set(c.Context(), key, value, ttl)
	if err != nil {
		return classifyAndRespond(c, err)
	}

	return c.JSON(putResponse{
		Key:    key,
		Stored: true,
		TTLMs:  ttl.Milliseconds(),
		Bytes:  len(value),
		Node:   nodeCtx.nodeID,
		Owners: nodeCtx.hc.ClusterOwners(key),
	})
}

// itemEnvelope is the JSON shape returned when the client asks for
// `Accept: application/json` on a single-key GET. Values are always
// emitted as base64 in the envelope so the response is binary-safe
// without the heuristic decode dance the raw-bytes path uses —
// callers that want the literal string can decode the base64
// themselves.
type itemEnvelope struct {
	Key           string   `json:"key"`
	Value         string   `json:"value"`
	ValueEncoding string   `json:"value_encoding"`
	TTLMs         int64    `json:"ttl_ms,omitempty"`
	ExpiresAt     string   `json:"expires_at,omitempty"`
	Version       uint64   `json:"version"`
	Origin        string   `json:"origin,omitempty"`
	LastUpdated   string   `json:"last_updated,omitempty"`
	Node          string   `json:"node"`
	Owners        []string `json:"owners"`
}

// wantsJSON reports whether the client explicitly asked for the JSON
// envelope via Accept. A bare `*/*` or absent header keeps the
// raw-bytes default — operators using `curl -X GET` with no Accept
// header continue to see the literal value, not a base64 envelope.
func wantsJSON(c fiber.Ctx) bool {
	accept := c.Get(fiber.HeaderAccept)
	if accept == "" {
		return false
	}

	return strings.Contains(accept, fiber.MIMEApplicationJSON)
}

// itemValueAsBytes normalizes the cached value to its underlying
// byte representation regardless of how it round-tripped through
// the dist HTTP transport (writer-node []byte vs replica-node
// base64-string vs non-owner json.RawMessage). Reuses the same
// heuristics as writeValue so single-key and batch responses stay
// in agreement.
func itemValueAsBytes(v any) []byte {
	switch x := v.(type) {
	case []byte:
		return x

	case string:
		if decoded, ok := decodeBase64Bytes(x); ok {
			return decoded
		}

		return []byte(x)

	case json.RawMessage:
		var s string

		err := json.Unmarshal(x, &s)
		if err == nil {
			if decoded, ok := decodeBase64Bytes(s); ok {
				return decoded
			}

			return []byte(s)
		}

		return []byte(x)

	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil
		}

		return raw
	}
}

// itemRemainingTTL returns (ttl_ms, expires_at_iso) for an Item.
// Returns (0, "") when the item has no expiration. Negative
// remaining TTLs are clamped to 0 — a "currently expiring" item
// is reported as 0ms left, not as a negative number.
func itemRemainingTTL(it *cache.Item) (int64, string) {
	if it.Expiration <= 0 {
		return 0, ""
	}

	// The deadline is counted from the write, not from the last read: a
	// read does not extend an item's life on the distributed backend.
	written := it.LastUpdated
	if written.IsZero() {
		written = it.LastAccess
	}

	expiry := written.Add(it.Expiration)
	remaining := max(time.Until(expiry).Milliseconds(), 0)

	return remaining, expiry.UTC().Format(time.RFC3339)
}

// buildEnvelope constructs the JSON envelope for a cached item.
// Centralized so the single-key GET and the batch-get response
// emit identical shapes.
func buildEnvelope(key string, it *cache.Item, nodeCtx *nodeContext) itemEnvelope {
	bytes := itemValueAsBytes(it.Value)
	ttlMs, expiresAt := itemRemainingTTL(it)

	env := itemEnvelope{
		Key:           key,
		Value:         base64.StdEncoding.EncodeToString(bytes),
		ValueEncoding: "base64",
		TTLMs:         ttlMs,
		ExpiresAt:     expiresAt,
		Version:       it.Version,
		Origin:        it.Origin,
		Node:          nodeCtx.nodeID,
		Owners:        nodeCtx.hc.ClusterOwners(key),
	}

	if !it.LastUpdated.IsZero() {
		env.LastUpdated = it.LastUpdated.UTC().Format(time.RFC3339)
	}

	return env
}

// setItemHeaders mirrors buildEnvelope onto response headers — the
// HEAD handler returns these without a body. Header names use the
// `X-Cache-*` convention; values are best-effort string forms.
func setItemHeaders(c fiber.Ctx, key string, it *cache.Item, nodeCtx *nodeContext) {
	c.Set("X-Cache-Version", strconv.FormatUint(it.Version, 10))

	if it.Origin != "" {
		c.Set("X-Cache-Origin", it.Origin)
	}

	if !it.LastUpdated.IsZero() {
		c.Set("X-Cache-Last-Updated", it.LastUpdated.UTC().Format(time.RFC3339))
	}

	ttlMs, expiresAt := itemRemainingTTL(it)
	if ttlMs > 0 {
		c.Set("X-Cache-TTL-Ms", strconv.FormatInt(ttlMs, 10))
		c.Set("X-Cache-Expires-At", expiresAt)
	}

	owners := nodeCtx.hc.ClusterOwners(key)
	if len(owners) > 0 {
		c.Set("X-Cache-Owners", strings.Join(owners, ","))
	}

	c.Set("X-Cache-Node", nodeCtx.nodeID)
}

// handleGet implements GET /v1/cache/:key.
//
// Default response: raw bytes with Content-Type application/octet-stream
// (binary fidelity, current behavior).
//
// Accept: application/json: itemEnvelope JSON with TTL, version,
// owners, etc. Lets API clients fetch metadata in one round-trip
// instead of GET + HEAD.
func handleGet(c fiber.Ctx, nodeCtx *nodeContext) error {
	key, keyErr := pathKey(c)
	if keyErr != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, keyErr.Error())
	}

	it, ok := nodeCtx.hc.GetWithInfo(c.Context(), key)
	if !ok {
		return jsonErr(c, fiber.StatusNotFound, codeNotFound, "key not found")
	}

	if wantsJSON(c) {
		return c.JSON(buildEnvelope(key, it, nodeCtx))
	}

	return writeValue(c, it.Value)
}

// batchGetRequest documents the request shape for
// `POST /v1/cache/batch/get`. Empty `keys` returns an empty
// `results` array with status 200.
type batchGetRequest struct {
	Keys []string `json:"keys"`
}

// batchGetResult is one entry in the batch-get response. `Found:
// false` results carry no metadata; `Found: true` results carry
// the same envelope shape as a single-key Accept:json GET.
type batchGetResult struct {
	Key           string   `json:"key"`
	Found         bool     `json:"found"`
	Value         string   `json:"value,omitempty"`
	ValueEncoding string   `json:"value_encoding,omitempty"`
	TTLMs         int64    `json:"ttl_ms,omitempty"`
	ExpiresAt     string   `json:"expires_at,omitempty"`
	Version       uint64   `json:"version,omitempty"`
	Origin        string   `json:"origin,omitempty"`
	LastUpdated   string   `json:"last_updated,omitempty"`
	Owners        []string `json:"owners,omitempty"`
}

// batchGetResponse is the top-level wrapper so a future caller can
// add cluster-wide stats (per-batch latency, owners-touched, etc.)
// without breaking the wire shape.
type batchGetResponse struct {
	Results []batchGetResult `json:"results"`
	Node    string           `json:"node"`
}

// batchPutItem is one entry in the batch-put request. `value` is
// either a UTF-8 string (default) or a base64-encoded byte payload
// when `value_encoding` is `"base64"` — the same convention the
// single-key Accept:json GET emits, so a batch-put can round-trip
// the result of an earlier batch-get verbatim.
type batchPutItem struct {
	Key           string `json:"key"`
	Value         string `json:"value"`
	ValueEncoding string `json:"value_encoding,omitempty"`
	TTLMs         int64  `json:"ttl_ms,omitempty"`
}

type batchPutRequest struct {
	Items []batchPutItem `json:"items"`
}

// batchPutResult is one entry in the batch-put response. On
// failure, `Stored` is false and `Error`/`Code` describe why —
// per-item granularity so a single failing item doesn't void
// the whole batch.
type batchPutResult struct {
	Key    string   `json:"key"`
	Stored bool     `json:"stored"`
	Bytes  int      `json:"bytes,omitempty"`
	Owners []string `json:"owners,omitempty"`
	Error  string   `json:"error,omitempty"`
	Code   string   `json:"code,omitempty"`
}

type batchPutResponse struct {
	Results []batchPutResult `json:"results"`
	Node    string           `json:"node"`
}

// batchDeleteResult is one entry in the batch-delete response.
type batchDeleteResult struct {
	Key     string   `json:"key"`
	Deleted bool     `json:"deleted"`
	Owners  []string `json:"owners,omitempty"`
	Error   string   `json:"error,omitempty"`
	Code    string   `json:"code,omitempty"`
}

type batchDeleteRequest struct {
	Keys []string `json:"keys"`
}

type batchDeleteResponse struct {
	Results []batchDeleteResult `json:"results"`
	Node    string              `json:"node"`
}

const (
	// maxBatchItems bounds the items of one batch request. The request
	// body alone has room for more than a hundred thousand small items,
	// each of which is a read or a replicated write.
	maxBatchItems = 10_000
	// batchWorkers is how many items of one batch are in flight at
	// once. An item is a round trip to its owners; side by side they
	// take the time of the slowest handful instead of the sum of all.
	batchWorkers = 16
	// batchTimeout bounds the work one batch request causes. An item
	// not reached within it is reported as failed and not attempted.
	batchTimeout = 30 * time.Second
)

// errBatchTooLarge reports a batch with more items than maxBatchItems.
var errBatchTooLarge = ewrap.New("a batch holds at most " + strconv.Itoa(maxBatchItems) + " items")

// errBatchDeadline is the failure of an item its batch had no time for.
var errBatchDeadline = ewrap.New("the batch ran out of time before this item")

// forEachItem calls work once for every index below count, on up to
// batchWorkers goroutines, and returns when every call has returned.
// work writes its outcome into a slot of its own, so the results keep
// the order of the request whatever order the calls finish in.
func forEachItem(count int, work func(index int)) {
	workers := min(batchWorkers, count)
	if workers <= 1 {
		for index := range count {
			work(index)
		}

		return
	}

	var (
		next atomic.Int64
		wg   sync.WaitGroup
	)

	for range workers {
		wg.Go(func() {
			for {
				index := int(next.Add(1) - 1)
				if index >= count {
					return
				}

				work(index)
			}
		})
	}

	wg.Wait()
}

// handleBatchGet implements POST /v1/cache/batch/get — fetches
// many keys in one round-trip with the same metadata envelope as
// the single-key Accept:json GET. Each key's lookup is
// independent: a missing key produces `{found: false}` rather
// than failing the whole batch.
func handleBatchGet(c fiber.Ctx, nodeCtx *nodeContext) error {
	var req batchGetRequest

	err := json.Unmarshal(c.Body(), &req)
	if err != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())
	}

	if len(req.Keys) > maxBatchItems {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, errBatchTooLarge.Error())
	}

	ctx, cancel := context.WithTimeout(c.Context(), batchTimeout)
	defer cancel()

	results := make([]batchGetResult, len(req.Keys))

	forEachItem(len(req.Keys), func(index int) {
		results[index] = readBatchGetItem(ctx, nodeCtx, req.Keys[index])
	})

	return c.JSON(batchGetResponse{Results: results, Node: nodeCtx.nodeID})
}

// readBatchGetItem looks up one key of a batch read. A key the cache
// cannot hold, or one the batch had no time for, is reported as not
// found.
func readBatchGetItem(ctx context.Context, nodeCtx *nodeContext, key string) batchGetResult {
	if key == "" || len(key) > backend.MaxDistKeyBytes || ctx.Err() != nil {
		return batchGetResult{Key: key, Found: false}
	}

	it, ok := nodeCtx.hc.GetWithInfo(ctx, key)
	if !ok {
		return batchGetResult{Key: key, Found: false}
	}

	return batchGetResultFromItem(key, it, nodeCtx)
}

// batchGetResultFromItem mirrors buildEnvelope's projection —
// shared with the single-key Accept:json GET path so the wire
// shape stays consistent.
func batchGetResultFromItem(key string, it *cache.Item, nodeCtx *nodeContext) batchGetResult {
	bytes := itemValueAsBytes(it.Value)
	ttlMs, expiresAt := itemRemainingTTL(it)

	res := batchGetResult{
		Key:           key,
		Found:         true,
		Value:         base64.StdEncoding.EncodeToString(bytes),
		ValueEncoding: "base64",
		TTLMs:         ttlMs,
		ExpiresAt:     expiresAt,
		Version:       it.Version,
		Origin:        it.Origin,
		Owners:        nodeCtx.hc.ClusterOwners(key),
	}

	if !it.LastUpdated.IsZero() {
		res.LastUpdated = it.LastUpdated.UTC().Format(time.RFC3339)
	}

	return res
}

// handleBatchPut implements POST /v1/cache/batch/put. Each item's
// `value_encoding` selects how the wire `value` string is
// interpreted: `"base64"` decodes bytes-first; anything else
// (including absent) treats the string as UTF-8 text and stores
// the raw bytes. Per-item errors are carried in the response —
// a single failure doesn't void the whole batch.
func handleBatchPut(c fiber.Ctx, nodeCtx *nodeContext) error {
	var req batchPutRequest

	err := json.Unmarshal(c.Body(), &req)
	if err != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())
	}

	// A draining node refuses the whole batch, as it refuses a single
	// write, so the client sends it to another node instead of receiving
	// a success status wrapped around a list of failures.
	if nodeCtx.hc.DistIsDraining() {
		return classifyAndRespond(c, sentinel.ErrDraining)
	}

	if len(req.Items) > maxBatchItems {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, errBatchTooLarge.Error())
	}

	ctx, cancel := context.WithTimeout(c.Context(), batchTimeout)
	defer cancel()

	results := make([]batchPutResult, len(req.Items))
	apply := func(index int) { results[index] = applyBatchPutItem(ctx, nodeCtx, req.Items[index]) }

	// Items for different keys do not depend on each other and run side
	// by side. A batch that writes one key more than once is applied in
	// order, so the key ends with the value the request put last.
	if repeatsAKey(req.Items) {
		for index := range req.Items {
			apply(index)
		}
	} else {
		forEachItem(len(req.Items), apply)
	}

	return c.JSON(batchPutResponse{Results: results, Node: nodeCtx.nodeID})
}

// repeatsAKey reports whether two items of a batch write the same key.
func repeatsAKey(items []batchPutItem) bool {
	seen := make(map[string]struct{}, len(items))

	for _, item := range items {
		if _, dup := seen[item.Key]; dup {
			return true
		}

		seen[item.Key] = struct{}{}
	}

	return false
}

// applyBatchPutItem decodes a single batch-put item and forwards
// it to the cache. Extracted so handleBatchPut stays readable
// despite the value-encoding branch.
func applyBatchPutItem(ctx context.Context, nodeCtx *nodeContext, item batchPutItem) batchPutResult {
	if item.Key == "" {
		return batchPutResult{Key: item.Key, Stored: false, Error: "missing key", Code: codeBadRequest}
	}

	if len(item.Key) > backend.MaxDistKeyBytes {
		return batchPutResult{Key: item.Key, Stored: false, Error: errKeyTooLong.Error(), Code: codeBadRequest}
	}

	if ctx.Err() != nil {
		return batchPutResult{Key: item.Key, Stored: false, Error: errBatchDeadline.Error(), Code: codeInternal}
	}

	value, decodeErr := decodeBatchPutValue(item)
	if decodeErr != nil {
		return batchPutResult{Key: item.Key, Stored: false, Error: decodeErr.Error(), Code: codeBadRequest}
	}

	ttl := time.Duration(item.TTLMs) * time.Millisecond

	setErr := nodeCtx.hc.Set(ctx, item.Key, value, ttl)
	if setErr != nil {
		return batchPutResult{
			Key:    item.Key,
			Stored: false,
			Error:  setErr.Error(),
			Code:   classifyErrCode(setErr),
		}
	}

	return batchPutResult{
		Key:    item.Key,
		Stored: true,
		Bytes:  len(value),
		Owners: nodeCtx.hc.ClusterOwners(item.Key),
	}
}

// decodeBatchPutValue interprets the wire `value` string per its
// `value_encoding`. Absent / unknown encoding is treated as
// "string" (UTF-8 text bytes).
func decodeBatchPutValue(item batchPutItem) ([]byte, error) {
	if item.ValueEncoding != "base64" {
		return []byte(item.Value), nil
	}

	decoded, err := base64.StdEncoding.DecodeString(item.Value)
	if err != nil {
		return nil, fmt.Errorf("invalid base64 value: %w", err)
	}

	return decoded, nil
}

// handleBatchDelete implements POST /v1/cache/batch/delete. Same
// per-item granularity as handleBatchPut.
func handleBatchDelete(c fiber.Ctx, nodeCtx *nodeContext) error {
	var req batchDeleteRequest

	err := json.Unmarshal(c.Body(), &req)
	if err != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())
	}

	if nodeCtx.hc.DistIsDraining() {
		return classifyAndRespond(c, sentinel.ErrDraining)
	}

	if len(req.Keys) > maxBatchItems {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, errBatchTooLarge.Error())
	}

	ctx, cancel := context.WithTimeout(c.Context(), batchTimeout)
	defer cancel()

	results := make([]batchDeleteResult, len(req.Keys))

	forEachItem(len(req.Keys), func(index int) {
		results[index] = applyBatchDeleteItem(ctx, nodeCtx, req.Keys[index])
	})

	return c.JSON(batchDeleteResponse{Results: results, Node: nodeCtx.nodeID})
}

// applyBatchDeleteItem removes one key of a batch delete. Deleting a key
// twice in one batch is harmless, so the items always run side by side.
func applyBatchDeleteItem(ctx context.Context, nodeCtx *nodeContext, key string) batchDeleteResult {
	if key == "" {
		return batchDeleteResult{Key: key, Deleted: false, Error: "missing key", Code: codeBadRequest}
	}

	if ctx.Err() != nil {
		return batchDeleteResult{Key: key, Deleted: false, Error: errBatchDeadline.Error(), Code: codeInternal}
	}

	owners := nodeCtx.hc.ClusterOwners(key)

	removeErr := nodeCtx.hc.Remove(ctx, key)
	if removeErr != nil {
		return batchDeleteResult{Key: key, Owners: owners, Error: removeErr.Error(), Code: classifyErrCode(removeErr)}
	}

	return batchDeleteResult{Key: key, Deleted: true, Owners: owners}
}

// classifyErrCode maps a service-level error to the canonical
// machine-readable code string. Mirrors classifyAndRespond's
// status mapping but returns just the code so per-item batch
// results can include it without overriding the batch's HTTP
// status.
func classifyErrCode(err error) string {
	switch {
	case errors.Is(err, sentinel.ErrDraining):
		return codeDraining
	case errors.Is(err, sentinel.ErrQuorumFailed):
		return codeQuorumFailed
	case errors.Is(err, sentinel.ErrClusterTooSmall):
		return codeClusterTooSmall
	case callerError(err):
		return codeBadRequest
	default:
		return codeInternal
	}
}

// handleHead implements HEAD /v1/cache/:key — fast metadata
// inspection. Returns 200 with X-Cache-* response headers when
// the key is present, 404 when absent. No body.
//
// Lets clients check existence + remaining TTL + version
// without paying the value-transfer cost. Useful for
// cache-revalidation flows and conditional logic.
func handleHead(c fiber.Ctx, nodeCtx *nodeContext) error {
	key, keyErr := pathKey(c)
	if keyErr != nil {
		return c.SendStatus(fiber.StatusBadRequest)
	}

	it, ok := nodeCtx.hc.GetWithInfo(c.Context(), key)
	if !ok {
		return c.SendStatus(fiber.StatusNotFound)
	}

	setItemHeaders(c, key, it, nodeCtx)

	return c.SendStatus(fiber.StatusOK)
}

// writeValue emits a cached value back to the client with the right
// Content-Type. The wire format used by the dist HTTP transport
// JSON-marshals Item.Value (typed `any`); on the receiving node a
// `[]byte` written by an upstream PUT becomes a base64-encoded
// `string` after the JSON round-trip. Without compensation the GET
// on a non-writer replica returns `d29ybGQ=` instead of `world`,
// which is the asymmetric behavior the user (rightly) flagged.
//
// The compensation: when the in-memory value is a `string` that is
// valid standard-base64 of plausible byte length, decode it and
// emit the underlying bytes. Falls back to the literal string when
// the decode fails or the result is empty — strings that *aren't*
// base64-encoded bytes (set via PUT with text/* body that happened
// to be stored as-is) keep round-tripping cleanly.
func writeValue(c fiber.Ctx, v any) error {
	c.Set(fiber.HeaderContentType, "application/octet-stream")

	switch x := v.(type) {
	case []byte:
		return c.Send(x)

	case string:
		if decoded, ok := decodeBase64Bytes(x); ok {
			return c.Send(decoded)
		}

		return c.SendString(x)

	case json.RawMessage:
		return writeRawJSON(c, x)

	default:
		c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)

		return c.JSON(v)
	}
}

// writeRawJSON renders a `json.RawMessage` value back to the client.
// The dist HTTP transport's ForwardGet decodes Item.Value as a
// `json.RawMessage` to preserve the wire-bytes' type fidelity — so
// when this node forwards a Get to the owning peer, the value comes
// back as raw JSON (e.g. `"d29ybGQ="` *with the surrounding quotes*).
//
// We try to interpret the raw JSON as a string first; that's the
// shape of every value originally written through the client API
// (PUT body → []byte → JSON-marshaled as base64 → unquoted string
// when peers receive it). If the string is base64, decode and emit
// the bytes; otherwise emit the unquoted string. When the JSON
// isn't a string at all (numbers, objects, arrays), fall back to
// emitting the raw bytes with `application/json` so structured
// values still round-trip cleanly.
func writeRawJSON(c fiber.Ctx, raw json.RawMessage) error {
	var s string

	err := json.Unmarshal(raw, &s)
	if err == nil {
		if decoded, ok := decodeBase64Bytes(s); ok {
			return c.Send(decoded)
		}

		return c.SendString(s)
	}

	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)

	return c.Send(raw)
}

// decodeBase64Bytes returns (decoded, true) when s is a non-empty
// valid standard-base64 encoding of byte content; otherwise (nil,
// false). The minimum-length check (>=4) avoids treating 1–3 byte
// strings (which can never be valid standard-base64 padded output)
// as base64 candidates.
func decodeBase64Bytes(s string) ([]byte, bool) {
	const minB64 = 4

	if len(s) < minB64 || len(s)%minB64 != 0 {
		return nil, false
	}

	out, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(out) == 0 {
		return nil, false
	}

	return out, true
}

// handleDelete implements DELETE /v1/cache/:key.
// Returns 200 with a deleteResponse body. The owners list is
// captured BEFORE the Remove call so a draining-or-otherwise-
// failing delete still tells the operator where the key was
// supposed to live — useful for follow-up retries against a
// peer.
func handleDelete(c fiber.Ctx, nodeCtx *nodeContext) error {
	key, keyErr := writableKey(c)
	if keyErr != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, keyErr.Error())
	}

	owners := nodeCtx.hc.ClusterOwners(key)

	err := nodeCtx.hc.Remove(c.Context(), key)
	if err != nil {
		return classifyAndRespond(c, err)
	}

	return c.JSON(deleteResponse{
		Key:     key,
		Deleted: true,
		Node:    nodeCtx.nodeID,
		Owners:  owners,
	})
}

// handleOwners implements GET /v1/owners/:key — operator visibility
// into the ring without needing the management HTTP port. Returns
// the owners array even when the key has never been written, since
// the ring is deterministic from the key + membership.
func handleOwners(c fiber.Ctx, nodeCtx *nodeContext) error {
	key, keyErr := pathKey(c)
	if keyErr != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, keyErr.Error())
	}

	return c.JSON(ownersResponse{
		Key:    key,
		Owners: nodeCtx.hc.ClusterOwners(key),
		Node:   nodeCtx.nodeID,
	})
}

// listKeysParams is the parsed-and-validated form of the
// /v1/cache/keys query string.
type listKeysParams struct {
	Pattern string
	// After is the key the page continues after; empty for the first
	// page.
	After string
	Limit int
}

// keyCursorPrefix marks a cursor of the key listing. What follows is the
// last key of the page before, in URL-safe base64. The prefix keeps the
// positions that cursors used to be from reading as keys.
const keyCursorPrefix = "k."

// errBadKeyCursor reports a cursor this server did not issue.
var errBadKeyCursor = ewrap.New("invalid cursor: pass the next_cursor of the previous page as it was returned")

// encodeKeyCursor returns the cursor that continues a listing after key.
func encodeKeyCursor(key string) string {
	return keyCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(key))
}

// decodeKeyCursor returns the key a cursor continues after.
func decodeKeyCursor(cursor string) (string, error) {
	encoded, issued := strings.CutPrefix(cursor, keyCursorPrefix)
	if !issued || encoded == "" {
		return "", errBadKeyCursor
	}

	key, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(key) == 0 || len(key) > backend.MaxDistKeyBytes {
		return "", errBadKeyCursor
	}

	return string(key), nil
}

// parseBoundedPositiveInt reads a query parameter as a positive int
// with a default fallback and a hard ceiling. Empty value → default.
// Out-of-range or non-numeric → caller-visible error (must surface
// as 400 BAD_REQUEST).
func parseBoundedPositiveInt(c fiber.Ctx, name string, def, hardMax int) (int, error) {
	v := c.Query(name)
	if v == "" {
		return def, nil
	}

	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, ewrap.New("invalid " + name + ": must be a positive integer")
	}

	if n > hardMax {
		n = hardMax
	}

	return n, nil
}

// parseListKeysQuery extracts and validates the query parameters
// for GET /v1/cache/keys. The `max` parameter of earlier versions is
// accepted and has no effect: a page no longer depends on how many keys
// match in all.
func parseListKeysQuery(c fiber.Ctx) (listKeysParams, error) {
	out := listKeysParams{Pattern: c.Query("q")}

	if cursor := c.Query("cursor"); cursor != "" {
		after, err := decodeKeyCursor(cursor)
		if err != nil {
			return listKeysParams{}, err
		}

		out.After = after
	}

	limit, err := parseBoundedPositiveInt(c, "limit", listKeysDefaultLimit, listKeysMaxLimit)
	if err != nil {
		return listKeysParams{}, err
	}

	out.Limit = limit

	return out, nil
}

// handleListKeys implements GET /v1/cache/keys, the cluster-wide key
// browser. A request returns one page: the keys that match `q` and sort
// after the cursor, at most `limit` of them, each once and in key order.
//
// Every node is asked for its own page after the cursor and the pages
// are merged, so a request costs each node one scan of its keys and one
// page on the wire, however many keys match. The cursor is the last key
// of the page before: keys written or deleted between two requests do
// not make the listing skip or repeat a key that stays.
//
// Returns 501 when the backend is not distributed: the route only makes
// sense for a cluster, and saying so is friendlier than an empty page.
func handleListKeys(c fiber.Ctx, nodeCtx *nodeContext) error {
	params, err := parseListKeysQuery(c)
	if err != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, err.Error())
	}

	res, err := nodeCtx.hc.ClusterKeysPage(c.Context(), params.Pattern, params.After, params.Limit)
	if err != nil {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, err.Error())
	}

	if res == nil {
		return jsonErr(
			c,
			fiber.StatusNotImplemented,
			codeInternal,
			"list-keys requires a distributed backend",
		)
	}

	page := listKeysResponse{
		Keys:         res.Keys,
		TotalMatched: res.Total,
		Node:         nodeCtx.nodeID,
		PartialNodes: res.PartialNodes,
	}

	if page.Keys == nil {
		page.Keys = []string{} // an empty page is an empty list, not null
	}

	if res.Truncated && len(res.Keys) > 0 {
		page.NextCursor = encodeKeyCursor(res.Keys[len(res.Keys)-1])
	}

	return c.JSON(page)
}

// meResponse is the body of GET /v1/me — the resolved caller identity
// after auth middleware ran. Mirrors httpauth.Identity but written as
// a wire type so the JSON tags are owned by the API surface, not the
// internal auth package.
//
// Capabilities is the stable-string view of what the caller can DO
// (vs Scopes, which is the storage-shape of what the caller HAS).
// Today the mapping is 1:1 — every scope produces one capability
// prefixed `cache.` — but the indirection lets us split a scope
// without breaking clients that key off capability strings. See
// httpauth.Identity.Capabilities() for the derivation.
type meResponse struct {
	ID           string   `json:"id"`
	Scopes       []string `json:"scopes"`
	Capabilities []string `json:"capabilities"`
}

// handleMe implements GET /v1/me — returns the calling principal's
// identity and granted scopes. Used by the monitor to introspect a
// bound bearer token without making a no-op probe against another
// route. The middleware has already populated IdentityKey on every
// request that reached this handler (anonymous mode included), so
// the type assertion is safe; a missing or wrong-typed Locals entry
// is a wiring bug and surfaces as a 500 rather than a silent default.
func handleMe(c fiber.Ctx) error {
	identity, ok := c.Locals(httpauth.IdentityKey).(httpauth.Identity)
	if !ok {
		return jsonErr(
			c,
			fiber.StatusInternalServerError,
			codeInternal,
			"identity not resolved by middleware (wiring bug)",
		)
	}

	scopes := make([]string, len(identity.Scopes))
	for i, s := range identity.Scopes {
		scopes[i] = string(s)
	}

	return c.JSON(meResponse{
		ID:           identity.ID,
		Scopes:       scopes,
		Capabilities: identity.Capabilities(),
	})
}

// canResponse is the body of GET /v1/me/can?capability=<name>.
// `Allowed` is the discrimination result; `Capability` echoes the
// caller's input so log scraping ties allow/deny to the asked
// capability without parsing the query string again.
type canResponse struct {
	Capability string `json:"capability"`
	Allowed    bool   `json:"allowed"`
}

// capability strings — closed set in the `cache.` namespace.
// Unknown values return 400 rather than silently false so callers
// detect typos instead of shipping broken authz logic to prod.
const (
	capabilityCacheRead  = "cache.read"
	capabilityCacheWrite = "cache.write"
	capabilityCacheAdmin = "cache.admin"
)

// isKnownCapability reports whether s is one of the three
// recognized capability strings. Switch-based so a future
// capability is one named const + one case.
func isKnownCapability(s string) bool {
	switch s {
	case capabilityCacheRead, capabilityCacheWrite, capabilityCacheAdmin:
		return true
	default:
		return false
	}
}

// handleCan implements GET /v1/me/can?capability=cache.write —
// per-capability authorization probe. Caller passes a capability
// string; the response says whether the resolved identity holds
// it. Cheaper than the speculative-write pattern (try the write,
// catch the 403), and stable across future scope-to-capability
// refactors (clients key off the capability string, not the
// internal scope shape).
//
// Requires the `read` scope — same threshold as /v1/me. Unknown
// capability values fail BAD_REQUEST so typos don't silently
// answer "not allowed" when the real issue is the caller's
// spelling.
func handleCan(c fiber.Ctx) error {
	capability := c.Query("capability")
	if capability == "" {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, "missing 'capability' query parameter")
	}

	if !isKnownCapability(capability) {
		return jsonErr(c, fiber.StatusBadRequest, codeBadRequest, "unknown capability '"+capability+"'")
	}

	identity, ok := c.Locals(httpauth.IdentityKey).(httpauth.Identity)
	if !ok {
		return jsonErr(
			c,
			fiber.StatusInternalServerError,
			codeInternal,
			"identity not resolved by middleware (wiring bug)",
		)
	}

	return c.JSON(canResponse{
		Capability: capability,
		Allowed:    identity.HasCapability(capability),
	})
}

func main() { os.Exit(run()) }

// settleAnonymousAccess decides whether the client API runs open, and
// reports whether the node may start.
//
// Open mode is a default only for a node started with no auth settings
// at all — the zero-config development posture, kept so a bare
// `docker run` still works, with a loud warning. Once the operator asked
// for any form of auth (a policy file, a token, OIDC) the node never
// falls back to anonymous by itself: with no credential defined, an
// anonymous caller holds every scope, so a configuration that ends up
// without a usable credential is refused at boot rather than served to
// everyone as an administrator. A policy that does define credentials
// states what anonymous callers may do, or the loader refuses it.
func settleAnonymousAccess(cfg *envConfig, logger *slog.Logger) bool {
	if cfg.AuthPolicy.IsConfigured() || cfg.AuthPolicy.AllowAnonymous {
		return true
	}

	authRequested := os.Getenv(httpauth.EnvAuthConfig) != "" ||
		os.Getenv(httpauth.EnvAuthToken) != "" ||
		cfg.OIDCIssuer != ""
	if authRequested {
		logger.Error(
			"client API auth is configured but defines no credentials; refusing to start open. " +
				"Add an identity, or set allow_anonymous: true in the policy file to run open on purpose",
		)

		return false
	}

	logger.Warn(
		"hypercache-server running with no client API auth configured; set " +
			httpauth.EnvAuthConfig + " or " + httpauth.EnvAuthToken + " for production",
	)

	cfg.AuthPolicy.AllowAnonymous = true

	return true
}

// settlePeerAccess decides whether the node may start with the peer port
// as configured.
//
// The peer port carries every read, write and membership change between
// nodes; whoever can reach it unauthenticated can read and rewrite the
// whole cache and add members to the cluster. It is authenticated by a
// shared token (HYPERCACHE_DIST_TOKEN, or HYPERCACHE_AUTH_TOKEN when that
// is all that is set) or by mutual TLS.
//
// A node started with no auth settings at all keeps an open peer port,
// like its open client API: the development posture, with a warning. A
// node whose client API is protected but whose peer port would be open
// is refused: the operator asked for a protected cache and would not
// have one. HYPERCACHE_DIST_ALLOW_INSECURE=true states that the peer
// port is protected by other means (a private network, a mesh).
func settlePeerAccess(cfg envConfig, logger *slog.Logger) bool {
	if cfg.DistToken != "" || cfg.DistTLSCA != "" {
		return true
	}

	clientAuthRequested := os.Getenv(httpauth.EnvAuthConfig) != "" || cfg.OIDCIssuer != ""

	switch {
	case clientAuthRequested && !cfg.DistAllowInsecure:
		logger.Error(
			"client API auth is configured but the peer port has no credential; refusing to start with it open. " +
				"Set HYPERCACHE_DIST_TOKEN (the same value on every node) or peer mTLS, " +
				"or HYPERCACHE_DIST_ALLOW_INSECURE=true if the peer port is protected by other means",
		)

		return false

	case clientAuthRequested:
		logger.Warn("peer port is unauthenticated by explicit choice (HYPERCACHE_DIST_ALLOW_INSECURE)")

	default:
		logger.Warn("peer port is unauthenticated; set HYPERCACHE_DIST_TOKEN or peer mTLS for production")
	}

	return true
}

// run is the testable main body — separated so deferred cleanup
// (context cancel, future cleanups) executes before process exit.
// Returns 0 on clean shutdown, 1 on construction failure.
func run() int {
	cfg, err := loadConfig()
	if err != nil {
		// Fall back to a minimal stderr logger because cfg.LogLevel
		// is not yet populated. Auth-policy load errors are
		// fail-closed: missing/malformed HYPERCACHE_AUTH_CONFIG
		// must not silently degrade to open mode.
		fmt.Fprintf(os.Stderr, "hypercache-server: %v\n", err)

		return 1
	}

	baseLogger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	logger := baseLogger.With(slog.String("node_id", cfg.NodeID))

	slog.SetDefault(logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !attachOIDCVerifier(ctx, &cfg, logger) {
		return 1
	}

	// Decided only now, with every credential source attached: deciding
	// before the OIDC verifier exists would see "nothing configured" on
	// an OIDC-only node and open it to everyone.
	if !settleAnonymousAccess(&cfg, logger) || !settlePeerAccess(cfg, logger) {
		return 1
	}

	logger.Info(
		"hypercache-server starting",
		slog.String("api_addr", cfg.APIAddr),
		slog.String("api_advertise", cfg.APIAdvertise),
		slog.String("mgmt_addr", cfg.MgmtAddr),
		slog.String("dist_addr", cfg.DistAddr),
		slog.String("dist_advertise", cfg.DistAdvertise),
		slog.Bool("peer_token", cfg.DistToken != ""),
		slog.Bool("peer_tls", cfg.DistTLSCert != ""),
		slog.Any("seeds", cfg.Seeds),
		slog.Int("replication", cfg.Replication),
		slog.Int("min_cluster_size", cfg.MinClusterSize),
		slog.Int("auth_token_identities", len(cfg.AuthPolicy.Tokens)),
		slog.Int("auth_cert_identities", len(cfg.AuthPolicy.CertIdentities)),
		slog.Bool("oidc_enabled", cfg.AuthPolicy.ServerVerify != nil),
	)

	hc, err := buildHyperCache(ctx, cfg, logger)
	if err != nil {
		logger.Error("hypercache construction failed", slog.Any("err", err))

		return 1
	}

	api, err := runClientAPI(ctx, cfg, hc, logger)
	if err != nil {
		logger.Error("client API construction failed", slog.Any("err", err))

		_ = hc.Stop(ctx)

		return 1
	}

	awaitShutdown(ctx, hc, api, cfg.ShutdownGrace, logger)

	return 0
}

// awaitShutdown blocks until SIGTERM/SIGINT, then shuts the node down in
// order: drain (so /readyz answers 503 and writes are refused), keep
// serving for the grace period so load balancers notice, close the
// client API, then stop the cache, which also stops the management and
// peer listeners. A 30s timeout caps the whole sequence so a misbehaving
// listener can't block forever. A second signal skips the grace period.
func awaitShutdown(
	ctx context.Context,
	hc *hypercache.HyperCache[backend.DistMemory],
	api *clientAPI,
	grace time.Duration,
	logger *slog.Logger,
) {
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)

	sig := <-sigs
	logger.Info("shutdown signal received", slog.String("signal", sig.String()))

	shutdownCtx, cancel := context.WithTimeout(ctx, shutdownDeadline)
	defer cancel()

	drainErr := hc.DistDrain(shutdownCtx)
	if drainErr != nil {
		logger.Warn("drain returned error", slog.Any("err", drainErr))
	}

	if grace > 0 {
		select {
		case <-time.After(grace):
		case <-sigs:
			logger.Info("second signal received; skipping the rest of the grace period")
		case <-shutdownCtx.Done():
		}
	}

	err := api.Shutdown(shutdownCtx)
	if err != nil {
		logger.Warn("client API shutdown returned error", slog.Any("err", err))
	}

	err = hc.Stop(shutdownCtx)
	if err != nil {
		logger.Warn("hypercache stop returned error", slog.Any("err", err))
	}

	logger.Info("hypercache-server stopped cleanly")
}
