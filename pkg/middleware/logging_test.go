package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/ewrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// logTook is the time every call takes on the clock of the middleware in
// these tests, so that the duration in a record is a known value.
const logTook = 250 * time.Microsecond

// keptRecord is one record as the keeping handler saw it.
type keptRecord struct {
	level   slog.Level
	message string
	fields  map[string]any
	// order lists the keys of the fields as they came.
	order []string
	hasPC bool
}

// keepingHandler is a slog.Handler that keeps the records it is handed and
// only accepts those at or above its level.
type keepingHandler struct {
	mu      sync.Mutex
	level   slog.Level
	records []keptRecord
	// asked counts the calls of Enabled.
	asked atomic.Int64
}

func (h *keepingHandler) Enabled(_ context.Context, level slog.Level) bool {
	h.asked.Add(1)

	return level >= h.level
}

func (h *keepingHandler) Handle(_ context.Context, record slog.Record) error {
	kept := keptRecord{
		level:   record.Level,
		message: record.Message,
		fields:  make(map[string]any),
		hasPC:   record.PC != 0,
	}

	record.Attrs(func(attr slog.Attr) bool {
		kept.fields[attr.Key] = attr.Value.Any()
		kept.order = append(kept.order, attr.Key)

		return true
	})

	h.mu.Lock()
	defer h.mu.Unlock()

	h.records = append(h.records, kept)

	return nil
}

func (h *keepingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *keepingHandler) WithGroup(string) slog.Handler { return h }

// kept returns the records the handler was handed.
func (h *keepingHandler) kept() []keptRecord {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]keptRecord(nil), h.records...)
}

// withFixedDuration makes every call through a logging middleware appear to
// take logTook.
func withFixedDuration(t *testing.T, svc hypercache.Service) hypercache.Service {
	t.Helper()

	mw, ok := svc.(*LoggingMiddleware)
	require.True(t, ok, "the constructor returns a %T", svc)

	mw.elapsed = func(time.Time) time.Duration { return logTook }

	return svc
}

// slogService wraps next in a logging middleware that writes to a keeping
// handler accepting records from level up.
func slogService(
	t *testing.T,
	next hypercache.Service,
	level slog.Level,
	opts ...LoggingOption,
) (hypercache.Service, *keepingHandler) {
	t.Helper()

	handler := &keepingHandler{level: level}

	return withFixedDuration(t, NewSlogLoggingMiddleware(next, slog.New(handler), opts...)), handler
}

// TestSlogLogging_RecordOfEveryOperation pins the record each operation
// writes: its fields, their order, its level and its message.
func TestSlogLogging_RecordOfEveryOperation(t *testing.T) {
	t.Parallel()

	fake := &fakeService{
		found:   true,
		items:   make([]*cache.Item, 5),
		results: map[string]any{testKey: 1},
		failed:  map[string]error{testOtherKey: errBackend},
		stats:   stats.Stats{"hits": {}, "misses": {}},
	}

	want := map[string]struct {
		order  []string
		fields map[string]any
	}{
		opGetName: {
			order:  []string{fieldOperation, fieldKeyLength, fieldHit, fieldElapsed},
			fields: map[string]any{fieldKeyLength: int64(3), fieldHit: true},
		},
		opSetName: {
			order:  []string{fieldOperation, fieldKeyLength, fieldExpiration, fieldElapsed},
			fields: map[string]any{fieldKeyLength: int64(3), fieldExpiration: time.Minute},
		},
		opGetOrSetName: {
			order:  []string{fieldOperation, fieldKeyLength, fieldExpiration, fieldElapsed},
			fields: map[string]any{fieldKeyLength: int64(3), fieldExpiration: time.Minute},
		},
		opGetWithInfoName: {
			order:  []string{fieldOperation, fieldKeyLength, fieldHit, fieldElapsed},
			fields: map[string]any{fieldKeyLength: int64(3), fieldHit: true},
		},
		opGetMultipleName: {
			order:  []string{fieldOperation, fieldKeyCount, fieldItems, fieldFailed, fieldElapsed},
			fields: map[string]any{fieldKeyCount: int64(2), fieldItems: int64(1), fieldFailed: int64(1)},
		},
		opListName: {
			order:  []string{fieldOperation, fieldFilters, fieldItems, fieldElapsed},
			fields: map[string]any{fieldFilters: int64(0), fieldItems: int64(5)},
		},
		opRemoveName: {
			order:  []string{fieldOperation, fieldKeyCount, fieldElapsed},
			fields: map[string]any{fieldKeyCount: int64(2)},
		},
		opClearName:           {order: []string{fieldOperation, fieldElapsed}, fields: map[string]any{}},
		opTriggerEvictionName: {order: []string{fieldOperation, fieldElapsed}, fields: map[string]any{}},
		opStopName:            {order: []string{fieldOperation, fieldElapsed}, fields: map[string]any{}},
	}

	for _, tc := range serviceCalls() {
		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			svc, handler := slogService(t, fake, slog.LevelDebug)

			require.NoError(t, tc.call(context.Background(), svc))

			records := handler.kept()
			require.Len(t, records, 1, "a call is one record")

			got := records[0]

			wantFields := map[string]any{fieldOperation: tc.operation, fieldElapsed: logTook}
			maps.Copy(wantFields, want[tc.operation].fields)

			assert.Equal(t, slog.LevelDebug, got.level)
			assert.Equal(t, "cache operation", got.message)
			assert.Equal(t, want[tc.operation].order, got.order)
			assert.Equal(t, wantFields, got.fields)
			assert.False(t, got.hasPC, "the record names no source line: it would be a line of the middleware")
		})
	}
}

func TestSlogLogging_GetStats(t *testing.T) {
	t.Parallel()

	svc, handler := slogService(t, &fakeService{stats: stats.Stats{"hits": {}, "misses": {}}}, slog.LevelDebug)

	assert.Len(t, svc.GetStats(), 2)

	records := handler.kept()
	require.Len(t, records, 1)

	assert.Equal(t, []string{fieldOperation, fieldStats, fieldElapsed}, records[0].order)
	assert.Equal(t, map[string]any{fieldOperation: "GetStats", fieldStats: int64(2), fieldElapsed: logTook}, records[0].fields)
}

// TestSlogLogging_FailedCallIsAnErrorRecord makes every method that can fail
// do so, and expects an error record that carries the error itself.
func TestSlogLogging_FailedCallIsAnErrorRecord(t *testing.T) {
	t.Parallel()

	for _, tc := range serviceCalls() {
		if !tc.canFail {
			continue
		}

		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			// The handler only accepts errors: a failure is logged even
			// where successful calls are not.
			svc, handler := slogService(t, &fakeService{err: errBackend}, slog.LevelError)

			require.ErrorIs(t, tc.call(context.Background(), svc), errBackend)

			records := handler.kept()
			require.Len(t, records, 1)

			got := records[0]

			assert.Equal(t, slog.LevelError, got.level)
			assert.Equal(t, tc.operation, got.fields[fieldOperation])
			assert.Equal(t, logTook, got.fields[fieldElapsed])
			assert.Equal(t, fieldError, got.order[len(got.order)-1], "the error is the last field")

			assert.Equal(t, errBackend.Error(), got.fields[fieldError], "the error is logged as its message")
		})
	}
}

// TestSlogLogging_Levels checks which records reach a logger of each level,
// with the default level for successful calls and with a chosen one.
func TestSlogLogging_Levels(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		handler     slog.Level
		opts        []LoggingOption
		wantSuccess bool
		wantLevel   slog.Level
	}{
		{name: "debug logger sees successful calls at debug", handler: slog.LevelDebug, wantSuccess: true, wantLevel: slog.LevelDebug},
		{name: "info logger does not see successful calls", handler: slog.LevelInfo},
		{
			name:        "info logger sees successful calls logged at info",
			handler:     slog.LevelInfo,
			opts:        []LoggingOption{WithLogLevel(slog.LevelInfo)},
			wantSuccess: true,
			wantLevel:   slog.LevelInfo,
		},
		{
			name:    "warn logger does not see successful calls logged at info",
			handler: slog.LevelWarn,
			opts:    []LoggingOption{WithLogLevel(slog.LevelInfo)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fake := &fakeService{found: true}
			svc, handler := slogService(t, fake, tc.handler, tc.opts...)
			ctx := context.Background()

			svc.Get(ctx, testKey)
			require.NoError(t, svc.Set(ctx, testKey, 1, time.Minute))

			records := handler.kept()

			if tc.wantSuccess {
				require.Len(t, records, 2)
				assert.Equal(t, tc.wantLevel, records[0].level)
				assert.Equal(t, tc.wantLevel, records[1].level)
			} else {
				assert.Empty(t, records)
			}

			// A failure reaches every one of these loggers.
			fake.err = errBackend

			require.ErrorIs(t, svc.Set(ctx, testKey, 1, time.Minute), errBackend)

			records = handler.kept()
			require.NotEmpty(t, records)
			assert.Equal(t, slog.LevelError, records[len(records)-1].level)
		})
	}
}

// TestSlogLogging_AsksTheLoggerOncePerCall checks that the logger is asked
// exactly once whether it takes the record of a call. A logger may answer
// differently from one question to the next, because its level changed or
// because it samples: asked twice, it could take a record that was built for
// a no, or count one call as two.
func TestSlogLogging_AsksTheLoggerOncePerCall(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		handler slog.Level
		opts    []LoggingOption
	}{
		{name: "records taken", handler: slog.LevelDebug},
		{name: "records taken, with keys", handler: slog.LevelDebug, opts: []LoggingOption{WithKeyLogging()}},
		{name: "records refused", handler: slog.LevelWarn},
		{name: "records refused, with keys", handler: slog.LevelWarn, opts: []LoggingOption{WithKeyLogging()}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc, handler := slogService(t, &fakeService{found: true}, tc.handler, tc.opts...)

			for _, call := range serviceCalls() {
				before := handler.asked.Load()

				require.NoError(t, call.call(context.Background(), svc))

				assert.Equal(t, int64(1), handler.asked.Load()-before, "questions for one %s", call.operation)
			}
		})
	}
}

// TestSlogLogging_KeysOnRequest checks that keys are logged with
// WithKeyLogging and only then.
func TestSlogLogging_KeysOnRequest(t *testing.T) {
	t.Parallel()

	many := make([]string, 40)
	for i := range many {
		many[i] = fmt.Sprintf("key-%02d", i)
	}

	calls := func(t *testing.T, svc hypercache.Service) {
		t.Helper()

		ctx := context.Background()

		svc.Get(ctx, privateKey)
		svc.GetWithInfo(ctx, privateKey)
		svc.GetMultiple(ctx, privateKey, "second")

		require.NoError(t, svc.Set(ctx, privateKey, 1, time.Minute))
		require.NoError(t, svc.Remove(ctx, many...))

		_, err := svc.GetOrSet(ctx, privateKey, 1, time.Minute)
		require.NoError(t, err)
	}

	t.Run("by default", func(t *testing.T) {
		t.Parallel()

		svc, handler := slogService(t, &fakeService{found: true}, slog.LevelDebug)

		calls(t, svc)

		records := handler.kept()
		require.Len(t, records, 6)

		for _, record := range records {
			assert.NotContains(t, record.fields, fieldKey, "record of %v", record.fields[fieldOperation])
			assert.NotContains(t, record.fields, fieldKeys, "record of %v", record.fields[fieldOperation])
		}
	})

	t.Run("with key logging", func(t *testing.T) {
		t.Parallel()

		svc, handler := slogService(t, &fakeService{found: true}, slog.LevelDebug, WithKeyLogging())

		calls(t, svc)

		byOperation := make(map[string]keptRecord)
		for _, record := range handler.kept() {
			operation, ok := record.fields[fieldOperation].(string)
			require.True(t, ok)

			byOperation[operation] = record
		}

		require.Len(t, byOperation, 6)

		for _, operation := range []string{opGetName, opGetWithInfoName, opSetName, opGetOrSetName} {
			record := byOperation[operation]

			assert.Equal(t, privateKey, record.fields[fieldKey], "record of %s", operation)
			assert.Equal(t, int64(len(privateKey)), record.fields[fieldKeyLength], "record of %s", operation)
			assert.Equal(t, []string{fieldOperation, fieldKeyLength, fieldKey}, record.order[:3], "record of %s", operation)
		}

		batch := byOperation[opGetMultipleName]

		assert.Equal(t, []string{privateKey, "second"}, batch.fields[fieldKeys])
		assert.Equal(t, []string{fieldOperation, fieldKeyCount, fieldKeys, fieldItems, fieldFailed, fieldElapsed}, batch.order)

		// A record lists the first keys of a large call and counts them all.
		removed := byOperation[opRemoveName]

		assert.Equal(t, int64(len(many)), removed.fields[fieldKeyCount])
		assert.Equal(t, many[:16], removed.fields[fieldKeys])
	})
}

// TestSlogLogging_NeverLogsValues stores a secret through a middleware that
// logs everything it can, keys included, and looks for it in the output of a
// real handler.
func TestSlogLogging_NeverLogsValues(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	logger := slog.New(slog.NewJSONHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	value := session{User: privateUser, Token: secret}
	svc := NewSlogLoggingMiddleware(
		&fakeService{value: value, found: true, item: &cache.Item{Key: testKey, Value: value}, results: map[string]any{testKey: value}},
		logger,
		WithKeyLogging(),
	)
	ctx := context.Background()

	svc.Get(ctx, testKey)
	svc.GetWithInfo(ctx, testKey)
	svc.GetMultiple(ctx, testKey)

	require.NoError(t, svc.Set(ctx, testKey, value, time.Minute))

	_, err := svc.GetOrSet(ctx, testKey, value, time.Minute)
	require.NoError(t, err)

	_, err = svc.List(ctx)
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 6)

	for _, line := range lines {
		var record map[string]any

		require.NoError(t, json.Unmarshal([]byte(line), &record), "line %q", line)
		assert.Equal(t, "cache operation", record["msg"])
		assert.Contains(t, record, "time", "a logger that keeps time stamps its records")
	}

	assert.NotContains(t, out.String(), secret)
	assert.NotContains(t, out.String(), privateUser)
}

// TestSlogLogging_ErrorIsLoggedAsItsMessage returns an error that knows how
// to expand itself into a structured record, with fields of its own. Such an
// error decides what it shows, and could show a key or a value; the record
// must hold its message and nothing more.
func TestSlogLogging_ErrorIsLoggedAsItsMessage(t *testing.T) {
	t.Parallel()

	const message = "lookup failed"

	failure := ewrap.New(message).WithMetadata("value", secret).WithMetadata(fieldKey, privateKey)

	var out bytes.Buffer

	svc := NewSlogLoggingMiddleware(&fakeService{err: failure}, slog.New(slog.NewJSONHandler(&out, nil)))

	require.ErrorIs(t, svc.Set(context.Background(), testKey, secret, time.Minute), failure)

	var record map[string]any

	require.NoError(t, json.Unmarshal(out.Bytes(), &record), "output %q", out.String())

	assert.Equal(t, message, record[fieldError])
	assert.Equal(t, "ERROR", record[slog.LevelKey])
	assert.NotContains(t, out.String(), secret)
	assert.NotContains(t, out.String(), privateUser)
}

// TestSlogLogging_LoggedKeysAreCopies checks that a record does not share
// memory with the keys of the call. A caller may pass a key that lives in a
// buffer it reuses, and a logger may write the record after the call has
// returned: the record would then show the bytes of a later request.
func TestSlogLogging_LoggedKeysAreCopies(t *testing.T) {
	t.Parallel()

	// Built at run time, so that each key has memory of its own.
	keys := []string{strings.Repeat("a", 24), strings.Repeat("b", 24)}

	svc, handler := slogService(t, &fakeService{found: true}, slog.LevelDebug, WithKeyLogging())
	ctx := context.Background()

	svc.Get(ctx, keys[0])
	require.NoError(t, svc.Remove(ctx, keys...))

	records := handler.kept()
	require.Len(t, records, 2)

	single, ok := records[0].fields[fieldKey].(string)
	require.True(t, ok)

	assert.Equal(t, keys[0], single)
	assert.False(t, sharesMemory(single, keys[0]), "the logged key shares the memory of the key of the call")

	batch, ok := records[1].fields[fieldKeys].([]string)
	require.True(t, ok)
	require.Equal(t, keys, batch)

	for i := range keys {
		assert.False(t, sharesMemory(batch[i], keys[i]), "logged key %d shares the memory of the key of the call", i)
	}
}

// sharesMemory reports whether two strings are backed by the same bytes.
func sharesMemory(a, b string) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func TestLogging_NilLoggerLogsNothing(t *testing.T) {
	t.Parallel()

	assertAnswersPassThrough(t, NewLoggingMiddleware(answeringService(), nil))
	assertAnswersPassThrough(t, NewSlogLoggingMiddleware(answeringService(), nil))
}

// TestLogging_LineOfEveryOperation pins the line a Logger receives for each
// operation.
func TestLogging_LineOfEveryOperation(t *testing.T) {
	t.Parallel()

	fake := &fakeService{
		found:   true,
		items:   make([]*cache.Item, 5),
		results: map[string]any{testKey: 1},
		failed:  map[string]error{testOtherKey: errBackend},
	}

	const head = `level=INFO msg="cache operation" operation=`

	want := map[string]string{
		opGetName:             head + "Get key_length=3 hit=true elapsed=250µs",
		opSetName:             head + "Set key_length=3 expiration=1m0s elapsed=250µs",
		opGetOrSetName:        head + "GetOrSet key_length=3 expiration=1m0s elapsed=250µs",
		opGetWithInfoName:     head + "GetWithInfo key_length=3 hit=true elapsed=250µs",
		opGetMultipleName:     head + "GetMultiple key_count=2 items=1 failed=1 elapsed=250µs",
		opListName:            head + "List filters=0 items=5 elapsed=250µs",
		opRemoveName:          head + "Remove key_count=2 elapsed=250µs",
		opClearName:           head + "Clear elapsed=250µs",
		opTriggerEvictionName: head + "TriggerEviction elapsed=250µs",
		opStopName:            head + "Stop elapsed=250µs",
	}

	for _, tc := range serviceCalls() {
		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			logger := &captureLogger{}
			svc := withFixedDuration(t, NewLoggingMiddleware(fake, logger))

			require.NoError(t, tc.call(context.Background(), svc))

			assert.Equal(t, want[tc.operation], logger.output())
		})
	}
}

func TestLogging_LineOfAFailedCall(t *testing.T) {
	t.Parallel()

	logger := &captureLogger{}
	svc := withFixedDuration(t, NewLoggingMiddleware(&fakeService{err: errBackend}, logger))

	require.ErrorIs(t, svc.Set(context.Background(), testKey, "value", time.Minute), errBackend)

	assert.Equal(
		t,
		`level=ERROR msg="cache operation" operation=Set key_length=3 expiration=1m0s elapsed=250µs err="backend unavailable"`,
		logger.output(),
	)
}

func TestLogging_LineWithOptions(t *testing.T) {
	t.Parallel()

	logger := &captureLogger{}
	svc := withFixedDuration(t, NewLoggingMiddleware(&fakeService{found: true}, logger, WithKeyLogging(), WithLogLevel(slog.LevelDebug)))
	ctx := context.Background()

	svc.Get(ctx, "user:42")
	svc.GetMultiple(ctx, "a", "b")

	assert.Equal(
		t,
		`level=DEBUG msg="cache operation" operation=Get key_length=7 key=user:42 hit=true elapsed=250µs`+"\n"+
			`level=DEBUG msg="cache operation" operation=GetMultiple key_count=2 keys="[a b]" items=0 failed=0 elapsed=250µs`,
		logger.output(),
	)
}

// TestLogging_LongestLinesKeepEveryField covers the calls with the most
// fields: a line has room for a fixed number of them.
func TestLogging_LongestLinesKeepEveryField(t *testing.T) {
	t.Parallel()

	logger := &captureLogger{}
	fake := &fakeService{err: errBackend, results: map[string]any{testKey: 1}, failed: map[string]error{testOtherKey: errBackend}}
	svc := withFixedDuration(t, NewLoggingMiddleware(fake, logger, WithKeyLogging()))
	ctx := context.Background()

	require.ErrorIs(t, svc.Set(ctx, "user:42", 1, time.Minute), errBackend)
	require.ErrorIs(t, svc.Remove(ctx, "a", "b"), errBackend)

	svc.GetMultiple(ctx, "a", "b")

	const head = `msg="cache operation" operation=`

	assert.Equal(
		t,
		"level=ERROR "+head+`Set key_length=7 key=user:42 expiration=1m0s elapsed=250µs err="backend unavailable"`+"\n"+
			"level=ERROR "+head+`Remove key_count=2 keys="[a b]" elapsed=250µs err="backend unavailable"`+"\n"+
			"level=INFO "+head+`GetMultiple key_count=2 keys="[a b]" items=1 failed=1 elapsed=250µs`,
		logger.output(),
	)
}

// TestLogging_KeyCannotForgeALine logs a key that holds a line break and a
// field of its own. The line must stay one line, with the key quoted.
func TestLogging_KeyCannotForgeALine(t *testing.T) {
	t.Parallel()

	logger := &captureLogger{}
	svc := withFixedDuration(t, NewLoggingMiddleware(&fakeService{}, logger, WithKeyLogging()))

	svc.Get(context.Background(), "x\nlevel=ERROR msg=\"forged\"")

	assert.Equal(t, 1, logger.printed())
	assert.NotContains(t, logger.output(), "\n")
	assert.Contains(t, logger.output(), `key="x\nlevel=ERROR msg=\"forged\""`)
}

// argumentLogger is a Logger that keeps what it is asked to print without
// formatting it, the way a logger does when its output is discarded.
type argumentLogger struct {
	mu      sync.Mutex
	formats []string
	args    [][]any
}

func (l *argumentLogger) Printf(format string, v ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.formats = append(l.formats, format)
	l.args = append(l.args, v)
}

// TestLogging_LineIsRenderedByTheLogger checks that the middleware hands a
// Logger something that renders itself, instead of text rendered up front: a
// logger that drops the line then never pays for it.
func TestLogging_LineIsRenderedByTheLogger(t *testing.T) {
	t.Parallel()

	logger := &argumentLogger{}
	svc := withFixedDuration(t, NewLoggingMiddleware(&fakeService{found: true}, logger))

	svc.Get(context.Background(), testKey)

	require.Equal(t, []string{"%s"}, logger.formats)
	require.Len(t, logger.args[0], 1)

	line, ok := logger.args[0][0].(fmt.Stringer)
	require.True(t, ok, "the argument is a %T", logger.args[0][0])

	assert.Equal(t, `level=INFO msg="cache operation" operation=Get key_length=3 hit=true elapsed=250µs`, line.String())
}

// TestLogging_StandardLibraryLogger runs the middleware with the logger of
// the standard library, which most callers pass.
func TestLogging_StandardLibraryLogger(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	svc := withFixedDuration(t, NewLoggingMiddleware(&fakeService{found: true}, log.New(&out, "cache: ", 0)))

	svc.Get(context.Background(), testKey)

	assert.Equal(t, `cache: level=INFO msg="cache operation" operation=Get key_length=3 hit=true elapsed=250µs`+"\n", out.String())

	assertAnswersPassThrough(t, NewLoggingMiddleware(answeringService(), log.New(io.Discard, "", 0)))
}
