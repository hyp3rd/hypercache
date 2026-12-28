package middleware

import "errors"

// What the tests expect the middlewares to emit. The names are spelled out
// here instead of taken from the constants of the package: dashboards, alerts
// and log queries are written against these strings, so a test that followed
// a renamed constant would not notice the contract changing.
const (
	// The values of the outcome attribute of a measurement.
	wantOutcomeOK      = "ok"
	wantOutcomeError   = "error"
	wantOutcomeHit     = "hit"
	wantOutcomeMiss    = "miss"
	wantOutcomePartial = "partial"

	// The fields of a log record.
	fieldOperation  = "operation"
	fieldKeyLength  = "key_length"
	fieldKey        = "key"
	fieldKeyCount   = "key_count"
	fieldKeys       = "keys"
	fieldHit        = "hit"
	fieldItems      = "items"
	fieldFailed     = "failed"
	fieldFilters    = "filters"
	fieldExpiration = "expiration"
	fieldStats      = "stats"
	fieldElapsed    = "elapsed"
	fieldError      = "err"

	// The attributes of a span.
	spanAttrKeyLength    = "key.len"
	spanAttrHit          = "hit"
	spanAttrExpirationMS = "expiration.ms"
	spanAttrKeysCount    = "keys.count"
	spanAttrResultCount  = "result.count"
	spanAttrFailedCount  = "failed.count"
	spanAttrItemsCount   = "items.count"
)

// What the tests pass to the cache.
const (
	// testKey and testOtherKey are keys with nothing to hide.
	testKey      = "key"
	testOtherKey = "other"
	// privateKey is a key that holds personal data, as keys often do.
	privateKey = "session:alice@example.com"
	// privateUser is the part of privateKey, and of a session value, that
	// identifies a person.
	privateUser = "alice"
	// secret is a value that must not leave the cache.
	secret = "s3cr3t-bearer-token"
)

var (
	// errBackend is the failure the fake service reports.
	errBackend = errors.New("backend unavailable")
	// errSecret is a cached value that is an error and carries the secret.
	errSecret = errors.New("wrapped " + secret)
)
