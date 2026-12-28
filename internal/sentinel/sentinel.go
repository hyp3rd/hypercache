// Package sentinel provides standardized error definitions for the hypercache system.
// This package centralizes all error types used across the hypercache components,
// ensuring consistent error handling and messaging throughout the application.
//
// The errors defined here cover various scenarios including:
// - Invalid configuration parameters (backend types, keys, expiration, capacity)
// - Cache operation failures (key not found, expired keys, full cache)
// - Component initialization errors (nil clients, missing algorithms/serializers)
// - Runtime operation errors (timeouts, cancellations)
//
// All errors are created using the ewrap package to provide enhanced error
// wrapping and context capabilities.
package sentinel

import (
	"github.com/hyp3rd/ewrap"
)

var (
	// ErrInvalidBackendType is returned when an invalid backend type is passed to the cache.
	ErrInvalidBackendType = ewrap.New("invalid backend type")

	// ErrInvalidKey is returned when an invalid key is used to access an item in the cache.
	// An invalid key is a key that is either empty or consists only of whitespace characters.
	ErrInvalidKey = ewrap.New("invalid key")

	// ErrKeyTooLong is returned when a key is longer than the backend can carry. The distributed backend limits
	// keys to backend.MaxDistKeyBytes.
	ErrKeyTooLong = ewrap.New("key is too long")

	// ErrKeyNotFound is returned when a key is not found in the cache.
	ErrKeyNotFound = ewrap.New("key not found")

	// ErrNilValue is returned when a nil value is attempted to be set in the cache.
	ErrNilValue = ewrap.New("nil value")

	// ErrNilClient is returned when a nil client is passed to the cache.
	ErrNilClient = ewrap.New("nil client")

	// ErrKeyExpired is returned when a key is found in the cache but has expired.
	ErrKeyExpired = ewrap.New("key expired")

	// ErrInvalidExpiration is returned when an invalid expiration is passed to a cache item.
	ErrInvalidExpiration = ewrap.New("expiration cannot be negative")

	// ErrInvalidCapacity is returned when an invalid capacity is passed to the cache.
	ErrInvalidCapacity = ewrap.New("capacity cannot be negative")

	// ErrAlgorithmNotFound is returned when an algorithm is not found.
	ErrAlgorithmNotFound = ewrap.New("algorithm not found")

	// ErrStatsCollectorNotFound is returned when an algorithm is not found.
	ErrStatsCollectorNotFound = ewrap.New("stats collector not found")

	// ErrParamCannotBeEmpty is returned when a parameter cannot be empty.
	ErrParamCannotBeEmpty = ewrap.New("param cannot be empty")

	// ErrSerializerNotFound is returned when a serializer is not found.
	ErrSerializerNotFound = ewrap.New("serializer not found")

	// ErrInvalidSize is returned when an invalid size is passed to the cache.
	ErrInvalidSize = ewrap.New("invalid size")

	// ErrInvalidMaxCacheSize is returned when an invalid max cache size is passed to the cache.
	ErrInvalidMaxCacheSize = ewrap.New("invalid max cache size")

	// ErrCacheFull is returned when the cache is full.
	ErrCacheFull = ewrap.New("cache is full")

	// ErrBackendNotFound is returned when a backend is not found.
	ErrBackendNotFound = ewrap.New("backend not found")

	// ErrTimeoutOrCanceled is returned when a timeout or cancellation occurs.
	ErrTimeoutOrCanceled = ewrap.New("the operation timed out or was canceled")

	// ErrUnauthorized is returned when an HTTP request to the dist transport is missing or carries an invalid auth token.
	ErrUnauthorized = ewrap.New("unauthorized")

	// ErrInsecureAuthConfig is returned by NewDistMemory when a DistHTTPAuth value would silently disable inbound
	// authentication despite outbound signing being configured (ClientSign set with neither Token nor ServerVerify).
	// Operators who genuinely want asymmetric auth must set DistHTTPAuth.AllowAnonymousInbound explicitly.
	ErrInsecureAuthConfig = ewrap.New("dist HTTP auth: ClientSign without inbound verifier (set Token, ServerVerify, or AllowAnonymousInbound)")

	// ErrDraining is returned by Set/Remove when the dist backend has been Drained — the node is preparing to
	// shut down, /health is reporting 503, and new writes must be redirected by the caller. Reads still succeed
	// because the node continues to hold data while in-flight ownership transfers complete.
	ErrDraining = ewrap.New("dist node is draining")

	// ErrNodeCatchingUp is what a dist node answers a peer's read with while it is still pulling its data back
	// after a start. It has forgotten the writes it acknowledged before, so its answer cannot count toward a
	// read's consistency level; the reader asks another owner.
	ErrNodeCatchingUp = ewrap.New("dist node is still catching up after its start")

	// ErrTypeMismatch is returned by the typed cache wrapper when a stored value is not assertable to the wrapper's V parameter.
	ErrTypeMismatch = ewrap.New("cached value type mismatch")

	// ErrNotOwner is returned when a distributed backend instance is not the ring owner for a key.
	ErrNotOwner = ewrap.New("not ring owner")

	// ErrQuorumFailed is returned when a consistency quorum/all requirement cannot be satisfied.
	ErrQuorumFailed = ewrap.New("consistency quorum not achieved")

	// ErrClusterTooSmall is returned by Set/Remove on a dist node that sees fewer cluster members than its
	// configured minimum (WithDistMinClusterSize): the node is alone or on the small side of a partition, and
	// accepting the write there would let two sides of the cluster diverge. Nothing was applied.
	ErrClusterTooSmall = ewrap.New("dist node sees fewer cluster members than the configured minimum")

	// ErrNoOtherMember is returned by Decommission on a dist node that sees no other member on the ring: there
	// is nobody to hand its data to. Nothing changed; the node keeps serving.
	ErrNoOtherMember = ewrap.New("no other cluster member to hand the data over to")
)
