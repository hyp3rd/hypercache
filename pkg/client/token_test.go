package client

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

// tokenLifetime is the lifetime the scripted identity provider puts on
// its tokens. With it a token may be sent for usableFor and a renewal
// starts once renewAfter has passed.
const (
	tokenLifetime = 100 * time.Second
	usableFor     = tokenLifetime - tokenExpirySkew
	renewAfter    = usableFor * tokenRefreshNumerator / tokenRefreshDenominator
)

// scriptedIdP is a token endpoint that numbers the tokens it issues.
type scriptedIdP struct {
	mu       sync.Mutex
	issued   int
	lifetime time.Duration
	delay    time.Duration
	fail     bool
}

// set changes how the provider answers from now on.
func (p *scriptedIdP) set(delay time.Duration, fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.delay = delay
	p.fail = fail
}

// requests returns how many token requests the provider received.
func (p *scriptedIdP) requests() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.issued
}

// next counts one token request and returns its number.
func (p *scriptedIdP) next() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.issued++

	return p.issued
}

func (p *scriptedIdP) serve(r *http.Request) (*http.Response, error) {
	number := p.next()

	p.mu.Lock()

	delay, fail, lifetime := p.delay, p.fail, p.lifetime
	p.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return nil, fmt.Errorf("token request abandoned: %w", r.Context().Err())
		}
	}

	if fail {
		return scriptedResponse(r, http.StatusUnauthorized, contentTypeJSON, `{"error":"invalid_client"}`), nil
	}

	body := `{"access_token":"token-` + strconv.Itoa(number) + `","token_type":"Bearer"`
	if lifetime > 0 {
		body += `,"expires_in":` + strconv.Itoa(int(lifetime/time.Second))
	}

	return scriptedResponse(r, http.StatusOK, contentTypeJSON, body+"}"), nil
}

// oidcFixture is a client that authenticates against a scripted
// identity provider and talks to a scripted cache node.
type oidcFixture struct {
	client *Client
	idp    *scriptedIdP
	st     *scriptedTransport
	logs   *syncBuffer
}

func newOIDCFixture(t *testing.T, lifetime time.Duration) *oidcFixture {
	t.Helper()

	fx := &oidcFixture{
		idp:  &scriptedIdP{lifetime: lifetime},
		st:   newScriptedTransport(),
		logs: &syncBuffer{},
	}

	fx.st.handle(hostIdP, fx.idp.serve)
	fx.st.handle(hostCache, answerOK)

	fx.client = newScriptedClient(
		t, fx.st, &http.Client{}, []string{"http://" + hostCache},
		WithLogger(slog.New(slog.NewTextHandler(fx.logs, nil))),
		WithOIDCClientCredentials(clientcredentials.Config{
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			TokenURL:     "http://" + hostIdP + "/token",
			AuthStyle:    oauth2.AuthStyleInHeader,
		}),
	)

	return fx
}

// call runs one identity call and reports how long it took on the
// bubble's clock.
func (fx *oidcFixture) call() (time.Duration, error) {
	start := time.Now()
	_, err := fx.client.Identity(context.Background())

	return time.Since(start), err
}

// lastToken returns the Authorization value of the latest request the
// cache node received.
func (fx *oidcFixture) lastToken() string {
	seen := fx.st.authorizations(hostCache)
	if len(seen) == 0 {
		return ""
	}

	return seen[len(seen)-1]
}

// TestToken_IsFetchedOnceAndReused pins the steady state: one exchange
// with the identity provider serves every request until the token
// nears its expiry.
func TestToken_IsFetchedOnceAndReused(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		for range 5 {
			_, err := fx.call()
			if err != nil {
				t.Fatalf("Identity: %v", err)
			}
		}

		time.Sleep(renewAfter - time.Second)

		_, err := fx.call()
		if err != nil {
			t.Fatalf("Identity: %v", err)
		}

		if got := fx.idp.requests(); got != 1 {
			t.Errorf("the identity provider received %d requests, want 1", got)
		}

		want := slices.Repeat([]string{"Bearer token-1"}, 6)
		if got := fx.st.authorizations(hostCache); !slices.Equal(got, want) {
			t.Errorf("the cache received %q, want the first token on every request", got)
		}
	})
}

// TestToken_IsRenewedAheadOfExpiryWithoutHoldingCallersUp pins the
// renewal: it starts while the current token can still be sent, the
// requests that arrive meanwhile use that token without waiting, and
// one renewal serves them all.
func TestToken_IsRenewedAheadOfExpiryWithoutHoldingCallersUp(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		_, err := fx.call()
		if err != nil {
			t.Fatalf("Identity: %v", err)
		}

		// The provider turns slow just as the token enters its renewal
		// window.
		fx.idp.set(5*time.Second, false)
		time.Sleep(renewAfter)

		for range 3 {
			elapsed, callErr := fx.call()
			if callErr != nil || elapsed != 0 || fx.lastToken() != "Bearer token-1" {
				t.Fatalf("a call during the renewal: %v after %v with %q; want the current token at once",
					callErr, elapsed, fx.lastToken())
			}
		}

		synctest.Wait()

		if got := fx.idp.requests(); got != 2 {
			t.Fatalf("the identity provider received %d requests, want the first exchange and one renewal", got)
		}

		time.Sleep(5 * time.Second)
		synctest.Wait()

		_, err = fx.call()
		if err != nil || fx.lastToken() != "Bearer token-2" {
			t.Errorf("a call after the renewal: %v with %q, want the new token", err, fx.lastToken())
		}

		if got := strings.Count(fx.logs.String(), "oidc token rotated"); got != 2 {
			t.Errorf("%d rotation lines logged for two tokens:\n%s", got, fx.logs.String())
		}
	})
}

// TestToken_PastItsExpiryIsNotSent pins the hard limit: once the
// current token may no longer be sent, a request waits for the next one
// rather than present a token the server will reject.
func TestToken_PastItsExpiryIsNotSent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		_, err := fx.call()
		if err != nil {
			t.Fatalf("Identity: %v", err)
		}

		fx.idp.set(5*time.Second, false)
		time.Sleep(usableFor)

		elapsed, err := fx.call()
		if err != nil || elapsed != 5*time.Second || fx.lastToken() != "Bearer token-2" {
			t.Errorf("a call past the token's expiry: %v after %v with %q; want the new token after the exchange",
				err, elapsed, fx.lastToken())
		}
	})
}

// TestToken_FailedExchangeIsNotRepeatedByEveryCall pins the pause after
// a failed exchange: while the identity provider is refusing, each
// request fails at once with the provider's answer instead of sending
// it another one.
func TestToken_FailedExchangeIsNotRepeatedByEveryCall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		fx.idp.set(0, true)

		for range 5 {
			_, err := fx.call()

			_, refused := errors.AsType[*oauth2.RetrieveError](err)
			if !errors.Is(err, ErrTokenAcquisition) || !refused {
				t.Fatalf("want ErrTokenAcquisition carrying the provider's answer, got %v", err)
			}
		}

		if fx.idp.requests() != 1 || fx.st.count(hostCache) != 0 {
			t.Fatalf("5 calls in a row: %d requests to the provider and %d to the cache, want 1 and 0",
				fx.idp.requests(), fx.st.count(hostCache))
		}

		time.Sleep(tokenRetryInterval)

		_, err := fx.call()
		if !errors.Is(err, ErrTokenAcquisition) || fx.idp.requests() != 2 {
			t.Fatalf("after the pause: %v with %d provider requests, want one more attempt", err, fx.idp.requests())
		}

		fx.idp.set(0, false)
		time.Sleep(tokenRetryInterval)

		_, err = fx.call()
		if err != nil || fx.lastToken() != "Bearer token-3" {
			t.Errorf("once the provider is back: %v with %q", err, fx.lastToken())
		}
	})
}

// TestToken_FailedRenewalKeepsTheCurrentToken pins that a renewal that
// fails costs nothing while the current token can still be sent: the
// requests carry on with it, and the renewal is tried again after the
// pause.
func TestToken_FailedRenewalKeepsTheCurrentToken(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		_, err := fx.call()
		if err != nil {
			t.Fatalf("Identity: %v", err)
		}

		fx.idp.set(0, true)
		time.Sleep(renewAfter)

		for range 5 {
			_, err = fx.call()
			if err != nil || fx.lastToken() != "Bearer token-1" {
				t.Fatalf("a call while renewals fail: %v with %q, want the current token", err, fx.lastToken())
			}

			synctest.Wait()
		}

		if got := fx.idp.requests(); got != 2 {
			t.Fatalf("the identity provider received %d requests, want the first exchange and one failed renewal", got)
		}

		time.Sleep(tokenRetryInterval)

		_, err = fx.call()

		synctest.Wait()

		if err != nil || fx.idp.requests() != 3 {
			t.Fatalf("after the pause: %v with %d provider requests, want another renewal attempt", err, fx.idp.requests())
		}

		// With no renewal succeeding, the token finally runs out.
		time.Sleep(usableFor - renewAfter)

		_, err = fx.call()
		if !errors.Is(err, ErrTokenAcquisition) {
			t.Errorf("past the expiry with the provider refusing: want ErrTokenAcquisition, got %v", err)
		}
	})
}

// TestToken_WithoutAnExpiryIsKept pins that a token the provider issued
// without a lifetime is not renewed.
func TestToken_WithoutAnExpiryIsKept(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, 0)
		defer closeClient(t, fx.client)

		for range 3 {
			_, err := fx.call()
			if err != nil {
				t.Fatalf("Identity: %v", err)
			}

			time.Sleep(24 * time.Hour)
		}

		if got := fx.idp.requests(); got != 1 {
			t.Errorf("the identity provider received %d requests, want 1", got)
		}
	})
}

// TestToken_CloseEndsAnExchangeInProgress pins that Close does not wait
// out an identity provider that is not answering, and that the callers
// waiting for that token are released.
func TestToken_CloseEndsAnExchangeInProgress(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		fx.idp.set(time.Hour, false)

		result := make(chan error, 1)

		go func() {
			_, err := fx.call()
			result <- err
		}()

		synctest.Wait()

		start := time.Now()

		closeClient(t, fx.client)

		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("Close took %v with a token exchange in progress", elapsed)
		}

		err := <-result
		if !errors.Is(err, ErrClosed) {
			t.Errorf("the caller waiting for the token: want ErrClosed, got %v", err)
		}
	})
}

// refuseToken makes the scripted cache node answer 401 to requests that
// carry the given token and serve every other.
func (fx *oidcFixture) refuseToken(token string) {
	fx.st.handle(hostCache, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer "+token {
			return answerError(http.StatusUnauthorized, codeUnauthorized)(r)
		}

		return answerOK(r)
	})
}

// TestToken_RefusedByTheCacheIsReplacedOnce pins what happens when the
// cache stops accepting a token before its expiry: its signing keys
// rotated, or the token was revoked. The client drops the token, asks
// the identity provider for another, and the call succeeds. The caller
// sees nothing of it.
func TestToken_RefusedByTheCacheIsReplacedOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		_, err := fx.call()
		if err != nil {
			t.Fatalf("first call: %v", err)
		}

		// Old enough that a refusal is about the token, yet far from the
		// moment it would be renewed anyway.
		time.Sleep(tokenRejectGrace + time.Second)
		fx.refuseToken("token-1")

		_, err = fx.call()
		if err != nil {
			t.Fatalf("a call whose token the cache refused: %v, want it served with a new token", err)
		}

		if got := fx.idp.requests(); got != 2 {
			t.Fatalf("the identity provider was asked %d times, want 2: once at the start, once for the refused token", got)
		}

		if got := fx.lastToken(); got != "Bearer token-2" {
			t.Fatalf("the call was served with %q, want the new token", got)
		}

		// The new token is the client's token from now on.
		_, err = fx.call()
		if err != nil || fx.idp.requests() != 2 {
			t.Fatalf("the call after: %v, %d token requests; want it served with the token already held", err, fx.idp.requests())
		}
	})
}

// TestToken_RefusalOfAFreshTokenIsNotAnsweredWithAnother pins the limit
// of that. A cache that refuses a token the provider has just issued
// refuses the client, not the token: another token would be refused the
// same way. The caller gets ErrUnauthorized and the identity provider is
// left alone, however many calls follow.
func TestToken_RefusalOfAFreshTokenIsNotAnsweredWithAnother(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		fx.st.handle(hostCache, answerError(http.StatusUnauthorized, codeUnauthorized))

		for range 20 {
			_, err := fx.call()
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("a call the cache refuses: %v, want ErrUnauthorized", err)
			}
		}

		if got := fx.idp.requests(); got != 1 {
			t.Fatalf("the identity provider was asked %d times in 20 refused calls, want 1", got)
		}

		// Once the token is no longer fresh, one more is tried, and only one.
		time.Sleep(tokenRejectGrace + time.Second)

		for range 20 {
			_, err := fx.call()
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("a call the cache still refuses: %v, want ErrUnauthorized", err)
			}
		}

		if got := fx.idp.requests(); got != 2 {
			t.Fatalf("the identity provider was asked %d times in all, want 2", got)
		}
	})
}

// TestToken_CallersRefusedTogetherShareOneExchange pins that many calls
// in flight with the same refused token cost one exchange between them.
func TestToken_CallersRefusedTogetherShareOneExchange(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		fx := newOIDCFixture(t, tokenLifetime)
		defer closeClient(t, fx.client)

		_, err := fx.call()
		if err != nil {
			t.Fatalf("first call: %v", err)
		}

		time.Sleep(tokenRejectGrace + time.Second)
		fx.refuseToken("token-1")

		const callers = 16

		var (
			wg     sync.WaitGroup
			failed atomic.Int64
		)

		for range callers {
			wg.Go(func() {
				_, callErr := fx.call()
				if callErr != nil {
					failed.Add(1)
				}
			})
		}

		wg.Wait()

		if failed.Load() != 0 || fx.idp.requests() != 2 {
			t.Fatalf("%d of %d callers failed and the identity provider was asked %d times, want none and 2",
				failed.Load(), callers, fx.idp.requests())
		}
	})
}
