package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	fiber "github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// countingVerifier counts the tokens that reach the signature check.
type countingVerifier struct {
	inner *oidc.IDTokenVerifier
	calls atomic.Int64
}

func (c *countingVerifier) Verify(ctx context.Context, raw string) (*oidc.IDToken, error) {
	c.calls.Add(1)

	token, err := c.inner.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}

	return token, nil
}

func contractClaims(subject string) map[string]any {
	return map[string]any{claimAud: testAudience, claimSub: subject, claimScope: scopeRead}
}

// A token that has been verified is not verified again on every request
// that presents it. Checking a signature costs tens of microseconds of
// CPU; a client sends the same token with every call until it expires.
// A token that fails is never remembered.
func TestOIDC_VerifiedTokenIsVerifiedOnce(t *testing.T) {
	t.Parallel()

	stub := newIdPStub(t)
	counting := &countingVerifier{inner: stub.newVerifier(t)}

	verify := makeOIDCServerVerify(oidcVerifierOptions{
		IDTokenVerifier: counting,
		IdentityClaim:   claimSub,
		ScopeClaim:      claimScope,
		Verified:        newVerifiedTokens(time.Minute, 16),
	})

	token := stub.sign(t, contractClaims(identityOps))

	const requests = 25

	for range requests {
		id, err := driveVerify(t, verify, "Bearer "+token)
		if err != nil || id.ID != identityOps || !id.HasScope(httpauth.ScopeRead) {
			t.Fatalf("verify: %+v, %v", id, err)
		}
	}

	if got := counting.calls.Load(); got != 1 {
		t.Fatalf("%d requests with one token checked its signature %d times, want once", requests, got)
	}

	other := stub.sign(t, contractClaims("someone-else"))

	id, err := driveVerify(t, verify, "Bearer "+other)
	if err != nil || id.ID != "someone-else" {
		t.Fatalf("a second token was answered with %+v, %v", id, err)
	}

	wrongAudience := stub.sign(t, map[string]any{claimAud: "another-service", claimSub: identityOps})

	for range 3 {
		_, err = driveVerify(t, verify, "Bearer "+wrongAudience)
		if err == nil {
			t.Fatalf("a token for another audience was accepted")
		}
	}

	if got := counting.calls.Load(); got != 1+1+3 {
		t.Fatalf("signature checks: %d, want 5 (two tokens once each, a refused one three times)", got)
	}
}

// What is remembered of a token does not outlive the token, nor a short
// ceiling: a key the provider withdraws stops being honoured within it.
func TestVerifiedTokens_Lifetime(t *testing.T) {
	t.Parallel()

	now := time.Now()
	cache := newVerifiedTokens(time.Minute, 3)
	identity := httpauth.Identity{ID: identityOps}

	cache.put("short", identity, now.Add(time.Second), now)
	cache.put("long", identity, now.Add(time.Hour), now)

	if _, ok := cache.get("short", now.Add(500*time.Millisecond)); !ok {
		t.Fatalf("a token was forgotten before it expired")
	}

	if _, ok := cache.get("short", now.Add(2*time.Second)); ok {
		t.Fatalf("a token was honoured after it expired")
	}

	if _, ok := cache.get("long", now.Add(59*time.Second)); !ok {
		t.Fatalf("a token was forgotten before the ceiling")
	}

	if _, ok := cache.get("long", now.Add(61*time.Second)); ok {
		t.Fatalf("a token was honoured past the ceiling without a new check")
	}

	// The memory is bounded: it never holds more than its size.
	for i := range 50 {
		cache.put("filler-"+strconv.Itoa(i), identity, now.Add(time.Hour), now)
	}

	if held := cache.len(); held > 3 {
		t.Fatalf("the memory of verified tokens holds %d entries, want at most 3", held)
	}
}

// forgedToken returns a well-formed token signed by a key the provider
// does not publish, under the given key ID.
func forgedToken(t *testing.T, issuer string, key *rsa.PrivateKey, keyID string) string {
	t.Helper()

	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader(jose.HeaderKey("kid"), keyID),
	)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}

	token, err := jwt.Signed(signer).Claims(map[string]any{
		"iss": issuer, claimAud: testAudience, claimSub: "intruder",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}).Serialize()
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	return token
}

func contractOIDCConfig(issuer string) envConfig {
	return envConfig{OIDCIssuer: issuer, OIDCAudience: testAudience, OIDCIdentityClaim: claimSub, OIDCScopeClaim: claimScope}
}

// A token that does not verify makes the library fetch the provider's
// keys again, in case they were rotated. Any caller can send such a
// token, so without a floor between two fetches every forged token was a
// request from the node to the identity provider.
func TestOIDC_ForgedTokensDoNotReachTheProvider(t *testing.T) {
	t.Parallel()

	stub := newIdPStub(t)

	verify, err := buildOIDCVerifier(t.Context(), contractOIDCConfig(stub.issuer))
	if err != nil {
		t.Fatalf("build verifier: %v", err)
	}

	_, err = driveVerify(t, verify, "Bearer "+stub.sign(t, contractClaims(identityOps)))
	if err != nil {
		t.Fatalf("a valid token was refused: %v", err)
	}

	intruder, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	const forged = 40

	for i := range forged {
		_, err = driveVerify(t, verify, "Bearer "+forgedToken(t, stub.issuer, intruder, "made-up-"+strconv.Itoa(i)))
		if err == nil {
			t.Fatalf("a forged token was accepted")
		}
	}

	if fetches := stub.keyFetches.Load(); fetches > 2 {
		t.Fatalf("%d forged tokens made the node fetch the provider's keys %d times", forged, fetches)
	}

	// A valid token still verifies afterwards.
	_, err = driveVerify(t, verify, "Bearer "+stub.sign(t, contractClaims("after-the-flood")))
	if err != nil {
		t.Fatalf("a valid token was refused after forged ones: %v", err)
	}
}

// A provider that accepts the connection and never answers must cost a
// request its timeout, not hang it. Requests to the provider used to
// have no timeout at all, so each request that needed the keys waited
// for as long as the provider stayed silent.
func TestOIDC_SilentProviderDoesNotHangRequests(t *testing.T) {
	t.Parallel()

	stub := newIdPStub(t)
	stub.stall.Store(true)

	verify, err := buildOIDCVerifierWith(t.Context(), contractOIDCConfig(stub.issuer), oidcSettings{
		httpTimeout: 300 * time.Millisecond,
		keysRefresh: time.Minute,
	})
	if err != nil {
		t.Fatalf("build verifier: %v", err)
	}

	token := stub.sign(t, contractClaims(identityOps))
	answered := make(chan error, 1)

	go func() {
		app := newTestApp()

		app.Get("/probe", func(c fiber.Ctx) error {
			_, verifyErr := verify(c)
			answered <- verifyErr

			return c.SendStatus(fiber.StatusOK)
		})

		resp, testErr := app.Test(newProbeRequest(t, token), fiber.TestConfig{Timeout: time.Minute})
		if testErr == nil {
			_ = resp.Body.Close()
		}
	}()

	select {
	case verifyErr := <-answered:
		if verifyErr == nil {
			t.Fatalf("a token was accepted although the provider's keys could not be fetched")
		}

	case <-time.After(10 * time.Second):
		t.Fatalf("the request is still waiting for a provider that does not answer")
	}
}

func newProbeRequest(t *testing.T, token string) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/probe", http.NoBody)

	req.Header.Set("Authorization", "Bearer "+token)

	return req
}
