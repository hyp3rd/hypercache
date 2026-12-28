package client

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
)

const (
	// tokenFetchTimeout bounds one exchange with the identity provider.
	// The exchange is shared by every caller that needs the token, so
	// it has a limit of its own rather than any one caller's deadline.
	tokenFetchTimeout = 30 * time.Second
	// tokenExpirySkew is how long before its expiry a token stops being
	// sent: a request must still be valid when the server checks it,
	// and the two clocks need not agree to the second.
	tokenExpirySkew = 10 * time.Second
	// A token is renewed once this fraction of its usable life has
	// passed, while it can still serve the requests that arrive during
	// the renewal.
	tokenRefreshNumerator   = 4
	tokenRefreshDenominator = 5
	// tokenRetryInterval is the pause after a failed exchange. Without
	// it, every request made while the provider is down would send it
	// another one.
	tokenRetryInterval = time.Second
	// tokenRejectGrace is how long a token is taken to be fresh. A token
	// the cache refuses within that time of its issue is not replaced:
	// the cache refuses the client, and a new token would fare the same.
	// It also bounds what a cache that refuses every token costs the
	// identity provider: one exchange per grace period.
	tokenRejectGrace = 30 * time.Second
)

// accessToken is a token in the form the request path needs.
type accessToken struct {
	// header is the complete Authorization value.
	header string
	// kind and expiry describe the token in the rotation log.
	kind   string
	expiry time.Time
	// issuedAt is when the client received the token.
	issuedAt time.Time
	// refreshAt is when a renewal should start, expiresAt when the
	// token must no longer be sent. Both are zero for a token that
	// does not expire.
	refreshAt time.Time
	expiresAt time.Time
}

// newAccessToken turns the provider's answer into an accessToken.
func newAccessToken(token *oauth2.Token, now time.Time) (*accessToken, error) {
	if token == nil || token.AccessToken == "" {
		return nil, errNoAccessToken
	}

	out := &accessToken{
		header:   token.Type() + " " + token.AccessToken,
		kind:     token.Type(),
		expiry:   token.Expiry,
		issuedAt: now,
	}

	if !validHeaderValue(out.header) {
		return nil, errNoAccessToken
	}

	if token.Expiry.IsZero() {
		return out, nil
	}

	out.expiresAt = token.Expiry.Add(-tokenExpirySkew)
	out.refreshAt = now.Add(out.expiresAt.Sub(now) * tokenRefreshNumerator / tokenRefreshDenominator)

	return out, nil
}

// tokenFlight is one exchange with the identity provider. Every caller
// that needs its result waits on done.
type tokenFlight struct {
	done  chan struct{}
	token *accessToken
	err   error
}

// tokenSource supplies the access token for requests to the cache.
//
// A request that finds a current token takes it without locking. When
// the token nears its expiry, one request starts a renewal in the
// background and every request keeps using the current token until the
// new one arrives. Only when there is no token that may still be sent
// do requests wait, all of them on the same exchange, and each of them
// for no longer than its own context allows.
type tokenSource struct {
	// fetch performs one exchange. It is bound to the client's
	// lifetime: closing the client ends an exchange in progress.
	fetch  func() (*oauth2.Token, error)
	logger *slog.Logger

	current atomic.Pointer[accessToken]
	// busy mirrors "an exchange is in progress" and notBefore the end
	// of the pause after a failed one, so that requests arriving in the
	// renewal window can tell without taking the lock.
	busy      atomic.Bool
	notBefore atomic.Int64

	mu      sync.Mutex
	flight  *tokenFlight
	lastErr error
	closed  bool
}

// newTokenFetcher returns the exchange for cfg, performed with
// httpClient and ended when ctx is.
func newTokenFetcher(ctx context.Context, cfg *clientcredentials.Config, httpClient *http.Client) func() (*oauth2.Token, error) {
	return func() (*oauth2.Token, error) {
		fetchCtx, cancel := context.WithTimeout(ctx, tokenFetchTimeout)
		defer cancel()

		token, err := cfg.Token(context.WithValue(fetchCtx, oauth2.HTTPClient, httpClient))
		if err != nil {
			return nil, fmt.Errorf("token endpoint: %w", err)
		}

		return token, nil
	}
}

// authorization returns the Authorization value for a request made
// under ctx.
func (s *tokenSource) authorization(ctx context.Context) (string, error) {
	token := s.current.Load()
	if token != nil {
		if token.expiresAt.IsZero() {
			return token.header, nil
		}

		now := time.Now()
		if now.Before(token.refreshAt) {
			return token.header, nil
		}

		if now.Before(token.expiresAt) {
			s.renewInBackground(now)

			return token.header, nil
		}
	}

	return s.wait(ctx)
}

// reject is told that the cache refused the token sent as header, and
// reports whether asking again with the source's token is worth it.
//
// A cache refuses a token it accepted before when its signing keys were
// rotated or the token was revoked ahead of its expiry. The token is
// dropped, so the next request waits for a new one; every request
// refused with the same token shares that one exchange. A token refused
// while it is still fresh is kept: the refusal is then about the client,
// and each further token would be refused the same way.
func (s *tokenSource) reject(header string) bool {
	token := s.current.Load()
	if token == nil || token.header != header {
		return true // already replaced, or being replaced
	}

	if time.Since(token.issuedAt) < tokenRejectGrace {
		return false
	}

	s.current.CompareAndSwap(token, nil)

	return true
}

// renewInBackground starts an exchange unless one is running or the
// last one failed a moment ago.
func (s *tokenSource) renewInBackground(now time.Time) {
	if s.busy.Load() || now.UnixNano() < s.notBefore.Load() {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.flight == nil && !s.closed {
		s.startLocked()
	}
}

// wait blocks until the exchange in progress ends or ctx does,
// starting an exchange when none is running.
func (s *tokenSource) wait(ctx context.Context) (string, error) {
	flight, header, err := s.join()
	if flight == nil {
		return header, err
	}

	select {
	case <-flight.done:
		if flight.err != nil {
			return "", flight.err
		}

		return flight.token.header, nil

	case <-ctx.Done():
		return "", fmt.Errorf("%w: %w", ErrTokenAcquisition, ctx.Err())
	}
}

// join returns the exchange to wait on. It returns no exchange when
// there is nothing to wait for: a token arrived in the meantime, the
// last exchange has just failed, or the client is closed.
func (s *tokenSource) join() (*tokenFlight, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, "", ErrClosed
	}

	if s.flight != nil {
		return s.flight, "", nil
	}

	now := time.Now()

	token := s.current.Load()
	if token != nil && (token.expiresAt.IsZero() || now.Before(token.expiresAt)) {
		return nil, token.header, nil
	}

	if s.lastErr != nil && now.UnixNano() < s.notBefore.Load() {
		return nil, "", s.lastErr
	}

	return s.startLocked(), "", nil
}

// startLocked begins an exchange. The caller holds mu.
func (s *tokenSource) startLocked() *tokenFlight {
	flight := &tokenFlight{done: make(chan struct{})}

	s.flight = flight
	s.busy.Store(true)

	go s.run(flight)

	return flight
}

// run performs the exchange and publishes its outcome.
func (s *tokenSource) run(flight *tokenFlight) {
	token, err := s.exchange()

	s.mu.Lock()

	if err != nil {
		err = fmt.Errorf("%w: %w", ErrTokenAcquisition, err)
		if s.closed {
			err = ErrClosed
		}

		flight.err = err
		s.lastErr = err
		s.notBefore.Store(time.Now().Add(tokenRetryInterval).UnixNano())
	} else {
		flight.token = token
		s.lastErr = nil
		s.current.Store(token)
	}

	s.flight = nil
	s.busy.Store(false)
	s.mu.Unlock()

	close(flight.done)

	if err != nil {
		// An exchange cut short by Close is not a failure worth a line.
		if !errors.Is(err, ErrClosed) {
			s.logger.Warn("oidc token fetch failed", slog.Any("err", err))
		}

		return
	}

	s.logger.Info(
		"oidc token rotated",
		slog.Time("expires_at", token.expiry),
		slog.String("token_type", token.kind),
	)
}

// exchange asks the identity provider for a token and checks it.
func (s *tokenSource) exchange() (*accessToken, error) {
	raw, err := s.fetch()
	if err != nil {
		return nil, err
	}

	return newAccessToken(raw, time.Now())
}

// shut makes the source refuse further requests and returns the
// exchange in progress, if any. The client calls it before it cancels
// that exchange, so the callers waiting on it are told the client was
// closed and not that the identity provider failed.
func (s *tokenSource) shut() *tokenFlight {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true

	return s.flight
}
