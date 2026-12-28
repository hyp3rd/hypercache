package main

import (
	"log/slog"
	"net/url"
	"testing"

	"github.com/goccy/go-json"
	fiber "github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// policyFilePath stands for a configured policy file; these tests only
// need the variable to be set, the file is never read.
const policyFilePath = "/etc/hypercache/auth.yaml"

// stubVerifier stands in for an attached OIDC verifier.
func stubVerifier(fiber.Ctx) (httpauth.Identity, error) {
	return httpauth.Identity{}, nil
}

// TestSettleAnonymousAccess pins when the client API may run open.
//
// Anonymous callers receive every scope, so the only configuration that
// falls back to anonymous by itself is the one with no auth settings at
// all. An OIDC-only node used to be opened to everyone because the
// decision ran before the OIDC verifier was attached, and a policy file
// that defined no identities was opened despite allow_anonymous: false.
func TestSettleAnonymousAccess(t *testing.T) {
	tests := []struct {
		name          string
		env           map[string]string
		cfg           envConfig
		wantStart     bool
		wantAnonymous bool
	}{
		{
			name:          "no auth settings at all: open, with a warning",
			wantStart:     true,
			wantAnonymous: true,
		},
		{
			name:      "OIDC only: closed to anonymous callers",
			cfg:       envConfig{OIDCIssuer: "https://idp.example", AuthPolicy: httpauth.Policy{ServerVerify: stubVerifier}},
			wantStart: true,
		},
		{
			name: "single token: closed to anonymous callers",
			env:  map[string]string{httpauth.EnvAuthToken: "secret"},
			cfg: envConfig{AuthPolicy: httpauth.Policy{
				Tokens: []httpauth.TokenIdentity{{ID: "default", Token: "secret", Scopes: []httpauth.Scope{httpauth.ScopeRead}}},
			}},
			wantStart: true,
		},
		{
			name: "policy file with no identities: refuse to start",
			env:  map[string]string{httpauth.EnvAuthConfig: policyFilePath},
		},
		{
			name:          "policy file that opts into anonymous explicitly: open",
			env:           map[string]string{httpauth.EnvAuthConfig: policyFilePath},
			cfg:           envConfig{AuthPolicy: httpauth.Policy{AllowAnonymous: true}},
			wantStart:     true,
			wantAnonymous: true,
		},
		{
			name: "OIDC requested but no verifier attached: refuse to start",
			cfg:  envConfig{OIDCIssuer: "https://idp.example"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(httpauth.EnvAuthConfig, "")
			t.Setenv(httpauth.EnvAuthToken, "")

			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			cfg := tc.cfg

			started := settleAnonymousAccess(&cfg, slog.New(slog.DiscardHandler))
			if started != tc.wantStart {
				t.Fatalf("may start: got %v, want %v", started, tc.wantStart)
			}

			if cfg.AuthPolicy.AllowAnonymous != tc.wantAnonymous {
				t.Fatalf("anonymous access: got %v, want %v", cfg.AuthPolicy.AllowAnonymous, tc.wantAnonymous)
			}
		})
	}
}

// TestHandlePut_StoresBodyVerbatim checks the value stored is the bytes
// the client sent. The handler used to read the decoded body, so a
// request carrying a Content-Encoding it could not decode stored the
// decoder's error message as the value and answered 200.
func TestHandlePut_StoresBodyVerbatim(t *testing.T) {
	t.Parallel()

	app := newTestServer(t)

	const notGzip = "these bytes are not gzip"

	put := doRequest(t, app, fiber.MethodPut, "/v1/cache/verbatim", notGzip, map[string]string{
		fiber.HeaderContentEncoding: "gzip",
		fiber.HeaderContentType:     "application/octet-stream",
	})
	if put.status != fiber.StatusOK {
		t.Fatalf("PUT: status %d body %s", put.status, put.body)
	}

	get := doRequest(t, app, fiber.MethodGet, "/v1/cache/verbatim", "", nil)
	if get.status != fiber.StatusOK || get.body != notGzip {
		t.Fatalf("GET after PUT: status %d body %q, want the bytes that were sent", get.status, get.body)
	}
}

// TestKeyIdentityAcrossRoutes checks a key names the same entry on the
// single-key routes, where it travels percent-encoded in the path, and
// on the batch routes, where it travels as a JSON string. The path
// parameter used to be stored without decoding, so a key with a space,
// a slash or a non-ASCII rune written by one route was invisible to the
// other.
func TestKeyIdentityAcrossRoutes(t *testing.T) {
	t.Parallel()

	app := newTestServer(t)

	// The escaped runes spell a non-ASCII (Cyrillic) key.
	keys := []string{"plain", "with space", "tenant/a", "50%", "\u043a\u043b\u044e\u0447", "a+b=c", "q?x#y"}

	for _, key := range keys {
		put := doRequest(t, app, fiber.MethodPut, "/v1/cache/"+url.PathEscape(key), "value-of-"+key,
			map[string]string{fiber.HeaderContentType: "application/octet-stream"})
		if put.status != fiber.StatusOK {
			t.Fatalf("PUT %q: status %d body %s", key, put.status, put.body)
		}
	}

	reqBody, err := json.Marshal(map[string][]string{"keys": keys})
	if err != nil {
		t.Fatalf("marshal batch request: %v", err)
	}

	batch := doRequest(t, app, fiber.MethodPost, "/v1/cache/batch/get", string(reqBody), nil)
	if batch.status != fiber.StatusOK {
		t.Fatalf("batch get: status %d body %s", batch.status, batch.body)
	}

	var decoded struct {
		Results []struct {
			Key   string `json:"key"`
			Found bool   `json:"found"`
		} `json:"results"`
	}

	err = json.Unmarshal([]byte(batch.body), &decoded)
	if err != nil {
		t.Fatalf("decode batch response: %v (%s)", err, batch.body)
	}

	if len(decoded.Results) != len(keys) {
		t.Fatalf("batch get returned %d results for %d keys: %s", len(decoded.Results), len(keys), batch.body)
	}

	for i, result := range decoded.Results {
		if result.Key != keys[i] || !result.Found {
			t.Errorf("key %q written on the single-key route: batch get reports key=%q found=%v",
				keys[i], result.Key, result.Found)
		}
	}
}
