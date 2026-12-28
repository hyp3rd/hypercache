package middleware

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests in this file state what the logging middleware has to get right
// for any Logger, with the constructor every existing caller uses.

// captureLogger is a Logger that keeps the lines it is asked to print.
type captureLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *captureLogger) Printf(format string, v ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.lines = append(l.lines, fmt.Sprintf(format, v...))
}

// output returns everything the logger printed, one line per call.
func (l *captureLogger) output() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return strings.Join(l.lines, "\n")
}

// printed returns the number of lines the logger printed.
func (l *captureLogger) printed() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return len(l.lines)
}

// session stands for a cached value that must never reach a log.
type session struct {
	User  string
	Token string
}

func (s session) String() string { return "session of " + s.User + " with token " + s.Token }

// TestLogging_NeverLogsValues stores values of several types and looks for
// them in the log. A cache holds sessions, tokens and personal data; a log is
// read by far more people than the cache is.
func TestLogging_NeverLogsValues(t *testing.T) {
	t.Parallel()

	values := map[string]any{
		"string":   secret,
		"bytes":    []byte(secret),
		"struct":   session{User: privateUser, Token: secret},
		"pointer":  &session{User: privateUser, Token: secret},
		"stringer": fmt.Stringer(session{User: privateUser, Token: secret}),
		"map":      map[string]string{"token": secret},
		"an error": errSecret,
	}

	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logger := &captureLogger{}
			svc := NewLoggingMiddleware(&fakeService{value: value, found: true, results: map[string]any{testKey: value}}, logger)
			ctx := context.Background()

			require.NoError(t, svc.Set(ctx, testKey, value, time.Minute))

			_, err := svc.GetOrSet(ctx, testKey, value, time.Minute)
			require.NoError(t, err)

			svc.Get(ctx, testKey)
			svc.GetWithInfo(ctx, testKey)
			svc.GetMultiple(ctx, testKey)

			require.Positive(t, logger.printed(), "the calls were not logged at all")
			assert.NotContains(t, logger.output(), secret)
			assert.NotContains(t, logger.output(), privateUser)
		})
	}
}

// TestLogging_KeysAreNotLoggedUnlessAskedFor checks that a middleware built
// without options keeps keys out of the log: keys carry user names, e-mail
// addresses and session identifiers more often than not.
func TestLogging_KeysAreNotLoggedUnlessAskedFor(t *testing.T) {
	t.Parallel()

	const secondKey = "other:" + privateKey

	logger := &captureLogger{}
	svc := NewLoggingMiddleware(&fakeService{found: true}, logger)
	ctx := context.Background()

	svc.Get(ctx, privateKey)
	svc.GetWithInfo(ctx, privateKey)
	svc.GetMultiple(ctx, privateKey, secondKey)

	require.NoError(t, svc.Set(ctx, privateKey, 1, time.Minute))
	require.NoError(t, svc.Remove(ctx, privateKey, secondKey))

	_, err := svc.GetOrSet(ctx, privateKey, 1, time.Minute)
	require.NoError(t, err)

	require.Positive(t, logger.printed())
	assert.NotContains(t, logger.output(), privateUser)
	assert.NotContains(t, logger.output(), "session:")
}

// TestLogging_FailuresAreLogged makes every method that can fail do so, and
// expects the log to name the operation and the error.
func TestLogging_FailuresAreLogged(t *testing.T) {
	t.Parallel()

	for _, tc := range serviceCalls() {
		if !tc.canFail {
			continue
		}

		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			logger := &captureLogger{}
			svc := NewLoggingMiddleware(&fakeService{err: errBackend}, logger)

			require.ErrorIs(t, tc.call(context.Background(), svc), errBackend, "the middleware hands the error back")

			assert.Contains(t, logger.output(), errBackend.Error(), "the failure is missing from the log")
			assert.Contains(t, logger.output(), tc.operation)
		})
	}
}

// TestLogging_OneLinePerCall checks that a call is one line: its outcome and
// its duration belong with the operation they describe.
func TestLogging_OneLinePerCall(t *testing.T) {
	t.Parallel()

	for _, tc := range serviceCalls() {
		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			logger := &captureLogger{}
			svc := NewLoggingMiddleware(&fakeService{}, logger)

			require.NoError(t, tc.call(context.Background(), svc))

			require.Equal(t, 1, logger.printed(), "log:\n%s", logger.output())
			assert.Contains(t, logger.output(), tc.operation)
			assert.NotContains(t, logger.output(), "\n")
		})
	}
}

// TestLogging_PassesTheResultsThrough checks that the middleware returns what
// the wrapped service returns.
func TestLogging_PassesTheResultsThrough(t *testing.T) {
	t.Parallel()

	assertAnswersPassThrough(t, NewLoggingMiddleware(answeringService(), &captureLogger{}))
}
