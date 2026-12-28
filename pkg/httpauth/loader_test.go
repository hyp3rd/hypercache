package httpauth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// writeAuthYAML drops a YAML config in t.TempDir and returns its
// path. Failure here is a test-infra problem, never a Policy
// concern, so we t.Fatalf rather than t.Error.
func writeAuthYAML(t *testing.T, content string) string {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, "auth.yaml")

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write tempfile: %v", err)
	}

	return path
}

// TestLoadFromEnv_Legacy pins the backwards-compat shortcut: when
// only HYPERCACHE_AUTH_TOKEN is set, the loader synthesizes a
// single all-scopes TokenIdentity. This is the legacy path every
// pre-v2 deployment relies on; if it ever breaks, every operator
// upgrading hits the wall on day one.
func TestLoadFromEnv_Legacy(t *testing.T) {
	// Cannot t.Parallel() — mutates process env. Same constraint
	// applies to every test in this file that touches Setenv.
	t.Setenv(EnvAuthConfig, "")
	t.Setenv(EnvAuthToken, "legacy-token")

	p, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}

	if len(p.Tokens) != 1 {
		t.Fatalf("len(Tokens) = %d, want 1", len(p.Tokens))
	}

	t0 := p.Tokens[0]
	if t0.ID != "default" {
		t.Errorf("ID = %q, want %q", t0.ID, "default")
	}

	if t0.Token != "legacy-token" {
		t.Errorf("Token = %q, want %q", t0.Token, "legacy-token")
	}

	want := []Scope{ScopeRead, ScopeWrite, ScopeAdmin}
	if len(t0.Scopes) != len(want) {
		t.Fatalf("Scopes = %v, want %v", t0.Scopes, want)
	}
}

// TestLoadFromEnv_BothCoexist verifies the loader treats
// EnvAuthConfig and EnvAuthToken as orthogonal — config wins for
// the client API, and EnvAuthToken stays available for the dist
// transport's symmetric peer auth. Concretely: when CONFIG points
// at a valid file, the returned Policy mirrors the file (it does
// NOT also include the legacy token), and no error fires.
//
// This is the standard production shape: a multi-tenant client API
// (config-driven) on top of a single-trust-domain cluster (one
// shared peer token).
func TestLoadFromEnv_BothCoexist(t *testing.T) {
	yaml := `
tokens:
  - id: from-file
    token: file-token
    scopes: [read]
`

	path := writeAuthYAML(t, yaml)

	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "dist-peer-token")

	p, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}

	if len(p.Tokens) != 1 || p.Tokens[0].ID != "from-file" {
		t.Fatalf("policy = %+v, want one token sourced from CONFIG (file wins)", p)
	}

	for _, tok := range p.Tokens {
		if tok.Token == "dist-peer-token" {
			t.Fatalf("legacy EnvAuthToken leaked into Policy.Tokens: %+v", tok)
		}
	}
}

// TestLoadFromEnv_Neither returns the zero Policy with no error
// when neither env is set. The hypercache-server caller is
// responsible for emitting the "running with no auth" warning.
func TestLoadFromEnv_Neither(t *testing.T) {
	t.Setenv(EnvAuthConfig, "")
	t.Setenv(EnvAuthToken, "")

	p, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}

	if p.IsConfigured() {
		t.Errorf("zero policy should not be configured: %+v", p)
	}
}

// TestLoadFromFile_Happy parses a complete config with both tokens
// and cert identities and pins each field through to the Policy.
func TestLoadFromFile_Happy(t *testing.T) {
	yaml := `
tokens:
  - id: app-prod
    token: app-prod-secret
    scopes: [read, write]
  - id: ops
    token: ops-secret
    scopes: [admin]
cert_identities:
  - subject_cn: app.internal
    scopes: [read]
allow_anonymous: false
`

	path := writeAuthYAML(t, yaml)

	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	p, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}

	if len(p.Tokens) != 2 {
		t.Errorf("len(Tokens) = %d, want 2", len(p.Tokens))
	}

	if len(p.CertIdentities) != 1 {
		t.Errorf("len(CertIdentities) = %d, want 1", len(p.CertIdentities))
	}

	if p.AllowAnonymous {
		t.Errorf("AllowAnonymous = true, want false")
	}
}

// loadFailureCase is one row of the loader failure-mode table.
// Hoisted to package scope so the test body stays under the
// function-length lint threshold and adding a new failure case
// is a single literal append.
type loadFailureCase struct {
	name    string
	content string
	setup   func(t *testing.T) string
}

// loadFailureCases enumerates every input the loader must reject.
// The "secret-leak-canary" token body in every YAML is the
// regression target: each test asserts the resulting error message
// does NOT contain that substring, so a future wrap-error change
// that accidentally chains the file body into the message gets
// caught by the suite (not by the security audit).
//
//nolint:gochecknoglobals // test-only fixture table; sharing across subtests is the point
var loadFailureCases = []loadFailureCase{
	{
		name: "missing file",
		setup: func(_ *testing.T) string {
			return "/path/that/does/not/exist/auth.yaml"
		},
	},
	{
		name:    "malformed YAML",
		content: "tokens:\n  - id: app\n    token: x\n   bad-indent",
	},
	{
		name: "unknown field rejected (typo guard)",
		content: `
tokens:
  - id: x
    token: secret-leak-canary
    scopes: [read]
    unknown_field: typo
`,
	},
	{
		name: "unknown scope name",
		content: `
tokens:
  - id: x
    token: secret-leak-canary
    scopes: [readonly]
`,
	},
	{
		name: "empty scopes list",
		content: `
tokens:
  - id: x
    token: secret-leak-canary
    scopes: []
`,
	},
	{
		name: "empty token field",
		content: `
tokens:
  - id: x
    token: ""
    scopes: [read]
`,
	},
	{
		name: "empty ID field",
		content: `
tokens:
  - id: ""
    token: secret-leak-canary
    scopes: [read]
`,
	},
	{
		name: "empty cert subject_cn",
		content: `
cert_identities:
  - subject_cn: ""
    scopes: [read]
`,
	},
	{
		name: "anonymous access next to credentials without stated scopes",
		content: `
tokens:
  - id: x
    token: secret-leak-canary
    scopes: [read, write]
allow_anonymous: true
`,
	},
	{
		name: "unknown anonymous scope",
		content: `
allow_anonymous: true
anonymous_scopes: [everything]
`,
	},
	{
		name: "anonymous scopes without anonymous access",
		content: `
tokens:
  - id: x
    token: secret-leak-canary
    scopes: [read]
anonymous_scopes: [read]
`,
	},
	{
		name: "one token under two identities",
		content: `
tokens:
  - id: x
    token: secret-leak-canary
    scopes: [read]
  - id: y
    token: secret-leak-canary
    scopes: [admin]
`,
	},
}

// TestLoadFromFile_FailureModes covers the load-time errors the
// loader is meant to fail-closed on. Each row asserts the error
// is non-nil AND the message does NOT include any token body —
// regression coverage for accidental secret leaks via wrap-error
// chains.
func TestLoadFromFile_FailureModes(t *testing.T) {
	for _, tc := range loadFailureCases {
		t.Run(tc.name, func(t *testing.T) {
			var path string

			if tc.setup != nil {
				path = tc.setup(t)
			} else {
				path = writeAuthYAML(t, tc.content)
			}

			t.Setenv(EnvAuthConfig, path)
			t.Setenv(EnvAuthToken, "")

			_, err := LoadFromEnv()
			if err == nil {
				t.Fatalf("expected an error")
			}

			if strings.Contains(err.Error(), "secret-leak-canary") {
				t.Fatalf("error leaks token body: %q", err.Error())
			}
		})
	}
}

// TestLoadFromFile_PrecedenceOverLegacy confirms the file path wins
// when EnvAuthConfig is set — except that "both set" is its own
// failure mode (TestLoadFromEnv_Both), so this only exercises
// "config set, token unset".
func TestLoadFromFile_PrecedenceOverLegacy(t *testing.T) {
	yaml := `
tokens:
  - id: from-file
    token: file-token
    scopes: [read]
`

	path := writeAuthYAML(t, yaml)

	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	p, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}

	if len(p.Tokens) != 1 || p.Tokens[0].ID != "from-file" {
		t.Fatalf("policy = %+v, want one token from file", p)
	}
}

// TestLoadFromEnv_UsersBlock verifies the new users: YAML block is
// parsed into Policy.BasicIdentities with the bcrypt hash carried
// through verbatim. The fixture uses a pre-generated bcrypt hash for
// `pw-alice` at cost 4 so the test runtime stays sub-second; the
// actual bcrypt verification path is exercised in policy_test.go.
func TestLoadFromEnv_UsersBlock(t *testing.T) {
	// Pre-computed bcrypt hash of "pw-alice" at cost 4. Stable enough
	// to bake into the test fixture since bcrypt's $2a$ format is
	// part of the on-disk contract we're pinning.
	hash := "$2a$04$sc9cmgQ9AkudxNVW.B.jYOLEALRQdSuwTj94lblllSFCKGPQ4oG9y"

	yaml := `
users:
  - id: svc-alice
    username: alice
    password_bcrypt: "` + hash + `"
    scopes: [read, write]
allow_basic_without_tls: true
`

	path := writeAuthYAML(t, yaml)
	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	p, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}

	if len(p.BasicIdentities) != 1 {
		t.Fatalf("len(BasicIdentities) = %d, want 1", len(p.BasicIdentities))
	}

	b := p.BasicIdentities[0]
	if b.Username != userAlice {
		t.Errorf("Username = %q, want %s", b.Username, userAlice)
	}

	if b.ID != "svc-alice" {
		t.Errorf("ID = %q, want svc-alice", b.ID)
	}

	if string(b.PasswordBcrypt) != hash {
		t.Errorf("PasswordBcrypt: got %q, want %q", b.PasswordBcrypt, hash)
	}

	wantScopes := []Scope{ScopeRead, ScopeWrite}
	if len(b.Scopes) != len(wantScopes) {
		t.Fatalf("Scopes = %v, want %v", b.Scopes, wantScopes)
	}

	if !p.AllowBasicWithoutTLS {
		t.Errorf("AllowBasicWithoutTLS = false, want true")
	}
}

// TestLoadFromEnv_UsersBlockRejectsBadBcrypt pins the loader's
// fail-loud-at-boot contract: a structurally invalid bcrypt hash
// must fail Validate() and bubble up as an error from LoadFromEnv,
// rather than silently rejecting every Basic auth attempt at
// runtime.
func TestLoadFromEnv_UsersBlockRejectsBadBcrypt(t *testing.T) {
	yaml := `
users:
  - id: svc-alice
    username: alice
    password_bcrypt: "this-is-not-a-bcrypt-hash"
    scopes: [read]
`

	path := writeAuthYAML(t, yaml)
	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	_, err := LoadFromEnv()
	if err == nil {
		t.Fatalf("LoadFromEnv must reject malformed bcrypt hash; got no error")
	}

	if !strings.Contains(err.Error(), "password_bcrypt") {
		t.Errorf("error message should reference password_bcrypt; got %q", err.Error())
	}
}

// TestLoadFromEnv_UsersBlockRejectsEmptyUsername pins another
// Validate rule: even a valid bcrypt hash must be paired with a
// non-empty username, since username is the wire selector that
// keys into the BasicIdentities slice at resolve time.
func TestLoadFromEnv_UsersBlockRejectsEmptyUsername(t *testing.T) {
	yaml := `
users:
  - id: svc-alice
    username: ""
    password_bcrypt: "$2a$04$sc9cmgQ9AkudxNVW.B.jYOLEALRQdSuwTj94lblllSFCKGPQ4oG9y"
    scopes: [read]
`

	path := writeAuthYAML(t, yaml)
	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	_, err := LoadFromEnv()
	if err == nil {
		t.Fatalf("LoadFromEnv must reject empty username; got no error")
	}

	if !strings.Contains(err.Error(), "username") {
		t.Errorf("error message should reference username; got %q", err.Error())
	}
}

// TestLoadFromFile_AnonymousScopes pins the policy of a cache that is
// public to read and needs a token to write: the file says what a
// caller without a credential may do, and the loader carries it.
func TestLoadFromFile_AnonymousScopes(t *testing.T) {
	path := writeAuthYAML(t, `
tokens:
  - id: writer
    token: the-write-token
    scopes: [read, write]
allow_anonymous: true
anonymous_scopes: [read]
`)

	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	policy, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if !policy.AllowAnonymous || len(policy.AnonymousScopes) != 1 || policy.AnonymousScopes[0] != ScopeRead {
		t.Fatalf("anonymous access: allow=%v scopes=%v, want read only", policy.AllowAnonymous, policy.AnonymousScopes)
	}

	if anonymous := policy.anonymous(); anonymous.HasScope(ScopeWrite) || !anonymous.HasScope(ScopeRead) {
		t.Fatalf("the anonymous identity holds %v, want read only", anonymous.Scopes)
	}
}

// TestLoadFromFile_PreparesBasicAuth pins that a loaded policy carries
// the memory of verified passwords, so every route built from it shares
// one and a caller is hashed once for the whole API.
func TestLoadFromFile_PreparesBasicAuth(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}

	path := writeAuthYAML(t, `
users:
  - id: ops
    username: ops
    password_bcrypt: "`+string(hash)+`"
    scopes: [read]
`)

	t.Setenv(EnvAuthConfig, path)
	t.Setenv(EnvAuthToken, "")

	policy, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if policy.verified == nil {
		t.Fatalf("a loaded policy with users has no memory of verified passwords")
	}

	if copied := policy; copied.Prepared().verified != policy.verified {
		t.Fatalf("a copy of the policy does not share the memory of verified passwords")
	}
}
