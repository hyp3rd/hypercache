package httpauth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fiber "github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// doChallenge issues one request against the protected route and returns
// its status and the challenges of its WWW-Authenticate header.
func doChallenge(t *testing.T, app *fiber.App, header string) (int, []string) {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/protected", strings.NewReader(""))
	if header != "" {
		req.Header.Set("Authorization", header)
	}

	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	return resp.StatusCode, resp.Header.Values("WWW-Authenticate")
}

// With credentials configured, allowing anonymous callers must not hand
// them the scopes those credentials exist to guard. It used to: a
// caller with no credential, or with a wrong one, was served as an
// anonymous identity holding read, write and admin.
func TestPolicy_AnonymousNextToCredentials(t *testing.T) {
	t.Parallel()

	p := Policy{
		Tokens:          []TokenIdentity{{ID: "writer", Token: "the-write-token", Scopes: []Scope{ScopeRead, ScopeWrite}}},
		AllowAnonymous:  true,
		AnonymousScopes: []Scope{ScopeRead},
	}

	cases := []struct {
		name   string
		header string
		scope  Scope
		want   int
	}{
		{"no credential may read", "", ScopeRead, http.StatusOK},
		{"no credential may not write", "", ScopeWrite, http.StatusForbidden},
		{"no credential may not administer", "", ScopeAdmin, http.StatusForbidden},
		{"the token may write", "Bearer the-write-token", ScopeWrite, http.StatusOK},
		{"a wrong token is not an anonymous caller", "Bearer not-the-token", ScopeRead, http.StatusUnauthorized},
		{"a malformed credential is not an anonymous caller", "Bearer", ScopeRead, http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := doStatus(t, newTestApp(t, p, tc.scope), tc.header); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

// A policy built in code with credentials and anonymous access, and no
// word on what anonymous callers may do, gives them nothing: the scopes
// of an anonymous caller are stated, never assumed, once there is
// something to protect.
func TestPolicy_AnonymousWithoutStatedScopesGetsNone(t *testing.T) {
	t.Parallel()

	p := Policy{
		Tokens:         []TokenIdentity{{ID: "writer", Token: "the-write-token", Scopes: []Scope{ScopeWrite}}},
		AllowAnonymous: true,
	}

	for _, scope := range []Scope{ScopeRead, ScopeWrite, ScopeAdmin} {
		if got := doStatus(t, newTestApp(t, p, scope), ""); got != http.StatusForbidden {
			t.Fatalf("an anonymous caller reached a %s route: status %d, want 403", scope, got)
		}
	}

	err := p.Validate()
	if !errors.Is(err, sentinel.ErrInsecureAuthConfig) || !strings.Contains(err.Error(), "anonymous_scopes") {
		t.Fatalf("Validate: %v, want a refusal that names anonymous_scopes", err)
	}
}

// Entries that make a policy ambiguous are refused when it is loaded:
// which identity a token stands for, or which password a username takes,
// must not depend on the order of the file.
func TestPolicy_ValidateRefusesAmbiguousEntries(t *testing.T) {
	t.Parallel()

	hash := mustBcrypt(t, "pw")
	read := []Scope{ScopeRead}

	cases := []struct {
		name   string
		policy Policy
	}{
		{"one token for two identities", Policy{Tokens: []TokenIdentity{
			{ID: "a", Token: "shared-token-value", Scopes: read},
			{ID: "b", Token: "shared-token-value", Scopes: []Scope{ScopeAdmin}},
		}}},
		{"a token with a space cannot be sent", Policy{Tokens: []TokenIdentity{{ID: "a", Token: "two words", Scopes: read}}}},
		{"a token with a newline", Policy{Tokens: []TokenIdentity{{ID: "a", Token: "line\nbreak", Scopes: read}}}},
		{"one username twice", Policy{BasicIdentities: []BasicIdentity{
			{ID: "a", Username: userAlice, PasswordBcrypt: hash, Scopes: read},
			{ID: "b", Username: userAlice, PasswordBcrypt: hash, Scopes: read},
		}}},
		{"a username with a colon cannot be sent", Policy{BasicIdentities: []BasicIdentity{
			{ID: "a", Username: "al:ice", PasswordBcrypt: hash, Scopes: read},
		}}},
		{"one certificate name twice", Policy{CertIdentities: []CertIdentity{
			{SubjectCN: "svc.internal", Scopes: read},
			{SubjectCN: "svc.internal", Scopes: []Scope{ScopeAdmin}},
		}}},
		{"an unknown anonymous scope", Policy{AllowAnonymous: true, AnonymousScopes: []Scope{"everything"}}},
		{"anonymous scopes without anonymous access", Policy{AnonymousScopes: read}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.policy.Validate()
			if !errors.Is(err, sentinel.ErrInsecureAuthConfig) {
				t.Fatalf("Validate: %v, want ErrInsecureAuthConfig", err)
			}

			if strings.Contains(err.Error(), "shared-token-value") || strings.Contains(err.Error(), "two words") {
				t.Fatalf("the error quotes a token: %v", err)
			}
		})
	}

	// Two tokens for one identity is how a token is rotated.
	rotation := Policy{Tokens: []TokenIdentity{
		{ID: "svc", Token: "the-old-token-value", Scopes: read},
		{ID: "svc", Token: "the-new-token-value", Scopes: read},
	}}

	err := rotation.Validate()
	if err != nil {
		t.Fatalf("two tokens under one ID were refused: %v", err)
	}
}

// A 401 names the ways to authenticate that the policy accepts, as HTTP
// requires of it, so a client knows what to send.
func TestPolicy_UnauthorizedCarriesAChallenge(t *testing.T) {
	t.Parallel()

	bearer := Policy{Tokens: []TokenIdentity{{ID: "a", Token: "the-token", Scopes: []Scope{ScopeRead}}}}
	basic := Policy{BasicIdentities: []BasicIdentity{{
		ID: "a", Username: userAlice, PasswordBcrypt: mustBcrypt(t, "pw"), Scopes: []Scope{ScopeRead},
	}}}
	both := Policy{Tokens: bearer.Tokens, BasicIdentities: basic.BasicIdentities}

	cases := []struct {
		name   string
		policy Policy
		want   []string
	}{
		{"bearer", bearer, []string{"Bearer"}},
		{"basic", basic, []string{`Basic realm="hypercache", charset="UTF-8"`}},
		{"both", both, []string{"Bearer", `Basic realm="hypercache", charset="UTF-8"`}},
	}

	for _, tc := range cases {
		status, got := doChallenge(t, newTestApp(t, tc.policy, ScopeRead), "")
		if status != http.StatusUnauthorized {
			t.Fatalf("%s: status %d, want 401", tc.name, status)
		}

		if strings.Join(got, " | ") != strings.Join(tc.want, " | ") {
			t.Fatalf("%s: WWW-Authenticate %q, want %q", tc.name, got, tc.want)
		}
	}

	// A caller whose credential is good but not sufficient is not asked
	// to authenticate again.
	status, got := doChallenge(t, newTestApp(t, bearer, ScopeWrite), "Bearer the-token")
	if status != http.StatusForbidden || len(got) != 0 {
		t.Fatalf("403 carried a challenge: %d %q", status, got)
	}
}

// A password that has been verified once is not put through bcrypt on
// every later request. bcrypt is slow on purpose — tens of milliseconds
// of CPU — which is the right cost for a guess and the wrong one for
// each request of a caller already known to hold the password.
func TestPolicy_VerifiedPasswordIsNotHashedAgain(t *testing.T) {
	t.Parallel()

	const password = "correct horse battery staple"

	p := Policy{
		BasicIdentities: []BasicIdentity{{
			ID: "a", Username: userAlice, PasswordBcrypt: mustBcrypt(t, password), Scopes: []Scope{ScopeRead},
		}},
		AllowBasicWithoutTLS: true,
	}.Prepared()

	app := newTestApp(t, p, ScopeRead)

	const requests = 50

	for range requests {
		if got := doStatus(t, app, basicHeader(userAlice, password)); got != http.StatusOK {
			t.Fatalf("request with the right password: status %d", got)
		}
	}

	if hashed := p.verified.compares.Load(); hashed != 1 {
		t.Fatalf("%d requests with one password ran bcrypt %d times, want once", requests, hashed)
	}

	// Remembering the right password must not let a wrong one in, nor
	// the right one under another name, and a wrong one is hashed every
	// time: it is never remembered.
	rejected := map[string]string{
		"wrong password":             basicHeader(userAlice, password+"x"),
		"prefix of the password":     basicHeader(userAlice, password[:len(password)-1]),
		"right password, other user": basicHeader("bob", password),
	}

	for name, header := range rejected {
		for range 2 {
			if got := doStatus(t, app, header); got != http.StatusUnauthorized {
				t.Fatalf("%s: status %d, want 401", name, got)
			}
		}
	}

	// Two wrong passwords for alice, twice each; bob is not a user.
	if hashed := p.verified.compares.Load(); hashed != 1+4 {
		t.Fatalf("bcrypt ran %d times in all, want 5: one verification and four refused guesses", hashed)
	}

	if got := doStatus(t, app, basicHeader(userAlice, password)); got != http.StatusOK {
		t.Fatalf("the right password after wrong ones: status %d", got)
	}
}
