package middleware

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// logMessage is the message of every record the logging middleware writes.
// What happened is in the fields of the record.
const logMessage = "cache operation"

// The fields of a log record.
const (
	// logOperation is the name of the hypercache.Service method.
	logOperation = "operation"
	// logKeyLength is the length of the key of the call, in bytes.
	logKeyLength = "key_length"
	// logKey is the key of the call. It is only logged on request.
	logKey = "key"
	// logKeyCount is the number of keys of the call.
	logKeyCount = "key_count"
	// logKeys are the keys of the call. They are only logged on request.
	logKeys = "keys"
	// logHit tells whether a read found its key.
	logHit = "hit"
	// logItems is the number of items the call returned.
	logItems = "items"
	// logFailed is the number of keys a GetMultiple did not return.
	logFailed = "failed"
	// logFilters is the number of filters of a List.
	logFilters = "filters"
	// logExpiration is the expiration the call asked for.
	logExpiration = "expiration"
	// logStats is the number of statistics a GetStats returned.
	logStats = "stats"
	// logElapsed is the time the call took.
	logElapsed = "elapsed"
	// logError is the error the call returned.
	logError = "err"
)

const (
	// maxLoggedKeys bounds the keys of one record. A call can carry thousands
	// of keys; a record that lists them all is of no use to a reader and can
	// exceed what a log pipeline accepts.
	maxLoggedKeys = 16
	// lineFields is the most fields a record of the middleware has: the
	// operation, the length of the key, the key, one detail, the time the
	// call took and its error.
	lineFields = 6
	// lineSize is the size of the buffer a line is rendered into to begin
	// with. It holds the line of any call that does not log its keys.
	lineSize = 160
	// decimal is the base numbers are written in.
	decimal = 10
)

// Logger is the logging interface NewLoggingMiddleware accepts: anything
// with a Printf method, such as the logger of the standard library, logrus
// or the sugared logger of zap.
type Logger interface {
	Printf(format string, v ...any)
}

// LoggingOption configures a logging middleware.
type LoggingOption func(*loggingConfig)

// loggingConfig collects what the options of a logging middleware set.
type loggingConfig struct {
	keys     bool
	level    slog.Level
	hasLevel bool
}

// WithKeyLogging makes the middleware log the keys of the calls, in addition
// to their length or number. Keys are left out by default because they often
// hold personal data, such as a user name, an e-mail address or a session
// identifier. A record lists at most 16 keys of a call, and holds copies of
// them: it stays valid when the caller reuses the memory of its keys.
func WithKeyLogging() LoggingOption {
	return func(cfg *loggingConfig) { cfg.keys = true }
}

// WithLogLevel sets the level calls that succeed are logged at. Calls that
// return an error are always logged at slog.LevelError.
func WithLogLevel(level slog.Level) LoggingOption {
	return func(cfg *loggingConfig) {
		cfg.level = level
		cfg.hasLevel = true
	}
}

// LoggingMiddleware logs the calls of a hypercache.Service.
//
// A call of Get, Set, GetOrSet, GetWithInfo, GetMultiple, List, Remove, Clear,
// TriggerEviction, Stop or GetStats is one record, written when the call
// returns: the operation, the length of the key or the number of keys, what
// the call found, how long it took and, when it failed, the error. Capacity,
// Allocation and Count are forwarded without a record.
//
// The middleware never logs a cached value, and logs keys only with
// WithKeyLogging. Of an error it logs the message and nothing else, worded as
// the wrapped service worded it.
type LoggingMiddleware struct {
	next hypercache.Service
	// handler takes the records of a middleware that logs through slog.
	handler slog.Handler
	// printer takes the records, as lines of text, of a middleware that logs
	// through a Logger. Exactly one of handler and printer is set.
	printer Logger
	// keys tells whether to log keys.
	keys bool
	// level is the level of the records of calls that succeed.
	level slog.Level
	// elapsed returns the time since the start of a call. It is time.Since
	// outside of tests.
	elapsed func(start time.Time) time.Duration
}

// NewLoggingMiddleware wraps next in a middleware that logs the calls listed
// on LoggingMiddleware through logger, each as one line of key=value pairs:
//
//	level=INFO msg="cache operation" operation=Get key_length=14 hit=true elapsed=83ns
//
// A Logger has no levels, so each of those calls is logged: the level in the
// line is INFO for a call that succeeded, unless WithLogLevel says otherwise,
// and ERROR for a call that failed. The line is only rendered if the logger
// formats its arguments.
//
// A nil logger logs nothing.
func NewLoggingMiddleware(next hypercache.Service, logger Logger, opts ...LoggingOption) hypercache.Service {
	mw := configuredLogging(next, slog.LevelInfo, opts)

	if logger == nil {
		mw.handler = slog.DiscardHandler
	} else {
		mw.printer = logger
	}

	return mw
}

// NewSlogLoggingMiddleware wraps next in a middleware that logs the calls
// listed on LoggingMiddleware through logger, each as a structured record
// with the message "cache operation".
//
// Calls that succeed are logged at slog.LevelDebug, unless WithLogLevel says
// otherwise, and calls that fail at slog.LevelError. The logger is asked once
// per call whether it takes the record; a call whose record it does not take
// costs a clock reading and that question, and builds nothing.
//
// A nil logger logs nothing.
func NewSlogLoggingMiddleware(next hypercache.Service, logger *slog.Logger, opts ...LoggingOption) hypercache.Service {
	mw := configuredLogging(next, slog.LevelDebug, opts)

	if logger == nil {
		mw.handler = slog.DiscardHandler
	} else {
		mw.handler = logger.Handler()
	}

	return mw
}

// configuredLogging builds a logging middleware that still lacks the place
// to send its records to.
func configuredLogging(next hypercache.Service, level slog.Level, opts []LoggingOption) *LoggingMiddleware {
	cfg := loggingConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}

	if cfg.hasLevel {
		level = cfg.level
	}

	return &LoggingMiddleware{next: next, keys: cfg.keys, level: level, elapsed: time.Since}
}

// Get logs the call and its result.
func (mw LoggingMiddleware) Get(ctx context.Context, key string) (any, bool) {
	start := time.Now()
	value, found := mw.next.Get(ctx, key)

	mw.logKeyed(ctx, start, nil, operationGet, key, slog.Bool(logHit, found))

	return value, found
}

// Set logs the call and its result. The value is not logged.
func (mw LoggingMiddleware) Set(ctx context.Context, key string, value any, expiration time.Duration) error {
	start := time.Now()
	err := mw.next.Set(ctx, key, value, expiration)

	mw.logKeyed(ctx, start, err, operationSet, key, slog.Duration(logExpiration, expiration))

	return err
}

// GetOrSet logs the call and its result. Neither the value passed in nor the
// one returned is logged.
func (mw LoggingMiddleware) GetOrSet(ctx context.Context, key string, value any, expiration time.Duration) (any, error) {
	start := time.Now()
	stored, err := mw.next.GetOrSet(ctx, key, value, expiration)

	mw.logKeyed(ctx, start, err, operationGetOrSet, key, slog.Duration(logExpiration, expiration))

	return stored, err
}

// GetWithInfo logs the call and its result.
func (mw LoggingMiddleware) GetWithInfo(ctx context.Context, key string) (*cache.Item, bool) {
	start := time.Now()
	item, found := mw.next.GetWithInfo(ctx, key)

	mw.logKeyed(ctx, start, nil, operationGetWithInfo, key, slog.Bool(logHit, found))

	return item, found
}

// GetMultiple logs the call and how many keys it found.
func (mw LoggingMiddleware) GetMultiple(ctx context.Context, keys ...string) (map[string]any, map[string]error) {
	start := time.Now()
	found, failed := mw.next.GetMultiple(ctx, keys...)

	mw.logBatch(ctx, start, nil, operationGetMultiple, keys, slog.Int(logItems, len(found)), slog.Int(logFailed, len(failed)))

	return found, failed
}

// List logs the call and how many items it returned.
func (mw LoggingMiddleware) List(ctx context.Context, filters ...backend.IFilter) ([]*cache.Item, error) {
	start := time.Now()
	items, err := mw.next.List(ctx, filters...)

	mw.log(
		ctx, start, err,
		slog.String(logOperation, operationList),
		slog.Int(logFilters, len(filters)),
		slog.Int(logItems, len(items)),
	)

	return items, err
}

// Remove logs the call and its result.
func (mw LoggingMiddleware) Remove(ctx context.Context, keys ...string) error {
	start := time.Now()
	err := mw.next.Remove(ctx, keys...)

	mw.logBatch(ctx, start, err, operationRemove, keys)

	return err
}

// Clear logs the call and its result.
func (mw LoggingMiddleware) Clear(ctx context.Context) error {
	start := time.Now()
	err := mw.next.Clear(ctx)

	mw.log(ctx, start, err, slog.String(logOperation, operationClear))

	return err
}

// Capacity returns the capacity of the cache.
func (mw LoggingMiddleware) Capacity() int {
	return mw.next.Capacity()
}

// Allocation returns the size allocation in bytes cache.
func (mw LoggingMiddleware) Allocation() int64 {
	return mw.next.Allocation()
}

// Count returns the number of items in the cache.
func (mw LoggingMiddleware) Count(ctx context.Context) int {
	return mw.next.Count(ctx)
}

// TriggerEviction logs the call.
func (mw LoggingMiddleware) TriggerEviction(ctx context.Context) {
	start := time.Now()

	mw.next.TriggerEviction(ctx)

	mw.log(ctx, start, nil, slog.String(logOperation, operationTriggerEviction))
}

// Stop logs the call and its result.
func (mw LoggingMiddleware) Stop(ctx context.Context) error {
	start := time.Now()
	err := mw.next.Stop(ctx)

	mw.log(ctx, start, err, slog.String(logOperation, operationStop))

	return err
}

// GetStats logs the call and how many statistics it returned.
func (mw LoggingMiddleware) GetStats() stats.Stats {
	start := time.Now()
	all := mw.next.GetStats()

	// GetStats takes no context, so the record is not tied to one.
	mw.log(context.Background(), start, nil, slog.String(logOperation, operationGetStats), slog.Int(logStats, len(all)))

	return all
}

// logKeyed logs a call that addresses one key.
func (mw LoggingMiddleware) logKeyed(ctx context.Context, start time.Time, err error, operation, key string, detail slog.Attr) {
	level := mw.levelOf(err)
	if !mw.takes(ctx, level) {
		return
	}

	if mw.keys {
		mw.write(
			ctx, level, start, err,
			slog.String(logOperation, operation),
			slog.Int(logKeyLength, len(key)),
			slog.String(logKey, strings.Clone(key)),
			detail,
		)

		return
	}

	mw.write(ctx, level, start, err, slog.String(logOperation, operation), slog.Int(logKeyLength, len(key)), detail)
}

// logBatch logs a call that addresses several keys.
func (mw LoggingMiddleware) logBatch(
	ctx context.Context,
	start time.Time,
	err error,
	operation string,
	keys []string,
	details ...slog.Attr,
) {
	level := mw.levelOf(err)
	if !mw.takes(ctx, level) {
		return
	}

	// The fields of a batch: the operation, the number of keys, the keys on
	// request and two details at most.
	var fields [5]slog.Attr

	attrs := append(fields[:0], slog.String(logOperation, operation), slog.Int(logKeyCount, len(keys)))

	if mw.keys {
		attrs = append(attrs, slog.Any(logKeys, copiedKeys(keys)))
	}

	attrs = append(attrs, details...)

	mw.write(ctx, level, start, err, attrs...)
}

// log logs a call that began at start and returned err, with the fields
// given.
func (mw LoggingMiddleware) log(ctx context.Context, start time.Time, err error, attrs ...slog.Attr) {
	level := mw.levelOf(err)
	if !mw.takes(ctx, level) {
		return
	}

	mw.write(ctx, level, start, err, attrs...)
}

// levelOf returns the level of the record of a call that returned err.
func (mw LoggingMiddleware) levelOf(err error) slog.Level {
	if err != nil {
		return slog.LevelError
	}

	return mw.level
}

// takes tells whether the logger takes a record of the given level.
//
// It is asked exactly once per call, and before anything is built for the
// record alone, such as the copies of the keys. A logger may answer
// differently from one question to the next, because its level changed or
// because it samples: the one answer decides both what is built and whether
// it is written.
func (mw LoggingMiddleware) takes(ctx context.Context, level slog.Level) bool {
	return mw.printer != nil || mw.handler.Enabled(ctx, level)
}

// write hands the record of a call to the logger. The caller has asked takes.
func (mw LoggingMiddleware) write(ctx context.Context, level slog.Level, start time.Time, err error, attrs ...slog.Attr) {
	elapsed := mw.elapsed(start)

	if mw.printer != nil {
		mw.printer.Printf("%s", newLogLine(level, elapsed, err, attrs))

		return
	}

	// The record is handed to the handler directly, with no program counter:
	// slog.Logger would look up its caller, which costs more than the rest
	// of the record and would name this file for every call.
	record := slog.NewRecord(time.Now(), level, logMessage, 0)
	record.AddAttrs(attrs...)
	record.AddAttrs(slog.Duration(logElapsed, elapsed))

	if err != nil {
		record.AddAttrs(errorField(err))
	}

	// A handler that fails to write has nowhere to report it, and the cache
	// operation the record is about has already returned its own result.
	_ = mw.handler.Handle(ctx, record)
}

// errorField is the field of a record that holds the error of a call.
//
// It holds the message of the error, not the error: a handler given the
// error itself lets it expand into fields of its own choosing, and an error
// can carry whatever its author attached to it, a key or a value included.
func errorField(err error) slog.Attr {
	return slog.String(logError, err.Error())
}

// copiedKeys returns copies of the first keys of a call, as many as a record
// lists. A record must not share memory with the caller: a logger may write
// it after the call has returned, and the caller may have reused the memory
// of its keys by then.
func copiedKeys(keys []string) []string {
	copies := make([]string, min(len(keys), maxLoggedKeys))
	for i := range copies {
		copies[i] = strings.Clone(keys[i])
	}

	return copies
}

// logLine is the record of a call for a Logger. It renders itself as text
// when it is formatted, so a logger that drops the line without formatting
// it, as the standard library logger does when it writes to io.Discard, does
// not pay for the rendering.
type logLine struct {
	level slog.Level
	// fields holds the fields of the record, and count tells how many.
	fields [lineFields]slog.Attr
	count  int
}

// newLogLine copies the fields of a record into a line. The copy is what
// lets the caller keep its own fields on the stack.
func newLogLine(level slog.Level, elapsed time.Duration, err error, attrs []slog.Attr) *logLine {
	line := &logLine{level: level}

	for _, attr := range attrs {
		line.add(attr)
	}

	line.add(slog.Duration(logElapsed, elapsed))

	if err != nil {
		line.add(errorField(err))
	}

	return line
}

// String renders the line as key=value pairs, the way slog's text handler
// does: level, message, then the fields in order. It leaves the time out,
// because the logger that prints the line adds its own.
func (l *logLine) String() string {
	text := make([]byte, 0, lineSize)

	text = append(text, "level="...)
	text = append(text, l.level.String()...)
	text = append(text, ` msg="`+logMessage+`"`...)

	for _, field := range l.fields[:l.count] {
		text = append(text, ' ')
		text = append(text, field.Key...)
		text = append(text, '=')
		text = appendValue(text, field.Value)
	}

	return string(text)
}

// add appends a field to the line. A line is sized for the records the
// middleware writes; a field beyond that size is left out instead of growing
// the line of every call to make room for it.
func (l *logLine) add(field slog.Attr) {
	if l.count == len(l.fields) {
		return
	}

	l.fields[l.count] = field
	l.count++
}

// appendValue appends the text of the value of a field.
func appendValue(text []byte, value slog.Value) []byte {
	switch value.Kind() {
	case slog.KindInt64:
		return strconv.AppendInt(text, value.Int64(), decimal)
	case slog.KindBool:
		return strconv.AppendBool(text, value.Bool())
	case slog.KindDuration:
		// A duration is made of digits, a decimal point and unit letters:
		// nothing that needs quoting.
		return append(text, value.Duration().String()...)
	case slog.KindString:
		return appendText(text, value.String())
	case slog.KindAny, slog.KindFloat64, slog.KindUint64, slog.KindTime, slog.KindGroup, slog.KindLogValuer:
		return appendText(text, fmt.Sprint(value.Any()))
	default:
		// A kind slog has gained since. Its own formatting is the best there
		// is, and quoting it is always safe.
		return strconv.AppendQuote(text, value.String())
	}
}

// appendText appends a string, quoted unless it is plain enough to stand in
// a line on its own. Quoting is what keeps a key or an error message that
// holds a line break or a key=value pair of its own from passing for more
// than one field, or more than one line.
func appendText(text []byte, value string) []byte {
	if isPlain(value) {
		return append(text, value...)
	}

	return strconv.AppendQuote(text, value)
}

// isPlain reports whether a string is made of visible ASCII characters other
// than the quote and the equals sign, and so reads unambiguously unquoted.
func isPlain(value string) bool {
	if value == "" {
		return false
	}

	for i := range len(value) {
		char := value[i]
		if char <= ' ' || char >= unicode.MaxASCII || char == '"' || char == '=' {
			return false
		}
	}

	return true
}
