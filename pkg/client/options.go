package client

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"time"

	"github.com/hyp3rd/ewrap"
	"golang.org/x/oauth2/clientcredentials"
)

// Option configures the Client at construction time. Options only
// record what the caller asked for; New assembles the client once all
// of them have run, so their order does not matter. The one exception
// is by design: of several auth options, the last one is in effect.
type Option func(*Client) error

// Static option errors.
var (
	errBearerEmpty    = ewrap.New("client: WithBearerAuth: empty token")
	errBearerInvalid  = ewrap.New("client: WithBearerAuth: token is not a valid header value")
	errBasicEmpty     = ewrap.New("client: WithBasicAuth: empty username or password")
	errOIDCEmpty      = ewrap.New("client: WithOIDCClientCredentials: missing required field")
	errHTTPClientNil  = ewrap.New("client: WithHTTPClient: nil *http.Client")
	errRefreshTooFast = ewrap.New("client: WithTopologyRefresh: interval below 1s floor")
)

// minRefreshInterval is the floor below which a topology refresh costs
// the cluster more than it saves the client: each one makes up to
// topologyFanout nodes serialize their membership.
const minRefreshInterval = time.Second

// settings is what the options record for New to assemble.
type settings struct {
	// httpClient is the caller's client, or nil for the SDK's own.
	httpClient *http.Client
	// authHeader is a fixed Authorization value (bearer or Basic).
	authHeader string
	// oidc is set when the access token comes from an identity
	// provider instead.
	oidc *clientcredentials.Config
	// refreshInterval is the topology refresh period; zero disables it.
	refreshInterval time.Duration
}

// WithBearerAuth sends `Authorization: Bearer <token>` on every request
// to the cache. The token is static; for tokens that expire, use
// WithOIDCClientCredentials.
//
// Of several auth options, the last one is in effect.
func WithBearerAuth(token string) Option {
	return func(c *Client) error {
		if token == "" {
			return errBearerEmpty
		}

		if !validHeaderValue(token) {
			return errBearerInvalid
		}

		c.settings.authHeader = "Bearer " + token
		c.settings.oidc = nil

		return nil
	}
}

// WithBasicAuth sends HTTP Basic credentials on every request to the
// cache. The server must list the user in the `users:` block of
// HYPERCACHE_AUTH_CONFIG.
//
// The server refuses Basic over plaintext unless it was told to allow
// it; the client does not second-guess that, so with an http:// seed
// and a permissive server the password travels in the clear.
//
// Of several auth options, the last one is in effect.
func WithBasicAuth(username, password string) Option {
	return func(c *Client) error {
		if username == "" || password == "" {
			return errBasicEmpty
		}

		c.settings.authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		c.settings.oidc = nil

		return nil
	}
}

// WithOIDCClientCredentials authenticates with the OAuth2
// client-credentials flow: the client obtains an access token from the
// identity provider, keeps it in memory, renews it ahead of its expiry
// and presents it as a bearer token to the cache.
//
// Required cfg fields: ClientID, ClientSecret, TokenURL. Scopes and
// EndpointParams are optional but usually needed (many providers want
// an `audience` in EndpointParams for the token's aud claim to match
// what the cache expects).
//
// The token endpoint is reached through the same HTTP client as the
// cache (see WithHTTPClient), and receives the client credentials of
// cfg and nothing else. A request waits for a token no longer than its
// own context allows; a failure to obtain one surfaces as
// ErrTokenAcquisition.
//
// Of several auth options, the last one is in effect.
func WithOIDCClientCredentials(cfg clientcredentials.Config) Option {
	return func(c *Client) error {
		if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.TokenURL == "" {
			return errOIDCEmpty
		}

		c.settings.authHeader = ""
		c.settings.oidc = &cfg

		return nil
	}
}

// WithHTTPClient makes the client send its requests through httpClient,
// for a custom transport: mutual TLS, a private CA, a proxy, a tuned
// dialer. Any auth option applies on top of it, in either order, so a
// client certificate in the transport combines with a bearer token.
//
// The client works on a copy: httpClient itself is not modified and its
// connections are not closed by Close. Its Timeout bounds each attempt
// (zero means only the caller's context does), its Jar is used, and its
// redirect policy is not: the client never follows a redirect (see
// ErrRedirect).
func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) error {
		if httpClient == nil {
			return errHTTPClientNil
		}

		c.settings.httpClient = httpClient

		return nil
	}
}

// WithTopologyRefresh makes the client learn the cluster's members and
// keep that view current: once right away, then every interval. From
// the topology it takes each member's client API address and the hash
// ring, which lets it send a request for a key straight to a node that
// owns the key.
//
// The seeds stay in use as the last resort whatever a refresh reports.
// Against servers that do not serve the topology route the client
// simply keeps working with its seeds.
//
// Pass 0 (or a negative duration) to disable the refresh. Intervals
// below one second are rejected.
func WithTopologyRefresh(interval time.Duration) Option {
	return func(c *Client) error {
		if interval > 0 && interval < minRefreshInterval {
			return errRefreshTooFast
		}

		c.settings.refreshInterval = max(interval, 0)

		return nil
	}
}

// WithLogger sets the structured logger the client uses for background
// events (topology refreshes, calls that fail over, token rotations). The default
// discards everything. Passing nil restores the default.
func WithLogger(logger *slog.Logger) Option {
	return func(c *Client) error {
		if logger == nil {
			c.logger = slog.New(slog.DiscardHandler)
		} else {
			c.logger = logger
		}

		return nil
	}
}

// validHeaderValue reports whether s can be sent as an HTTP header
// value: no control characters, which is what a line break smuggled
// into a token would be.
func validHeaderValue(s string) bool {
	for i := range len(s) {
		b := s[i]
		if (b < ' ' && b != '\t') || b == 0x7f {
			return false
		}
	}

	return true
}
