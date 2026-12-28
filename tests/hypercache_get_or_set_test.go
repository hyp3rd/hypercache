package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

type hyperCacheGetOrSetCase struct {
	name          string
	key           string
	value         any
	expiry        time.Duration
	expectedValue any
	expectedErr   error
	// replacement, when set, is offered in a second GetOrSet after the
	// first value has had time to expire.
	replacement any
}

func runGetOrSetCase(t *testing.T, cache *hypercache.HyperCache[backend.InMemory], tc hyperCacheGetOrSetCase) {
	t.Helper()

	val, err := cache.GetOrSet(context.TODO(), tc.key, tc.value, tc.expiry)
	require.Equal(t, tc.expectedErr, err)

	if err != nil {
		gotVal, ok := cache.Get(context.TODO(), tc.key)
		require.False(t, ok)
		require.Nil(t, gotVal)

		return
	}

	require.Equal(t, tc.expectedValue, val)

	if tc.replacement != nil {
		// An expired item counts as missing: the next GetOrSet stores
		// and returns its own value instead of reporting the expiry.
		require.Eventually(t, func() bool {
			_, ok := cache.Get(context.TODO(), tc.key)

			return !ok
		}, time.Second, time.Millisecond, "the first value never expired")

		val, err = cache.GetOrSet(context.TODO(), tc.key, tc.replacement, 0)
		require.NoError(t, err)
		require.Equal(t, tc.replacement, val)

		tc.expectedValue = tc.replacement
	}

	gotVal, ok := cache.Get(context.TODO(), tc.key)
	require.True(t, ok)
	require.Equal(t, tc.expectedValue, gotVal)
}

func TestHyperCache_GetOrSet(t *testing.T) { //nolint:paralleltest // subtests share cache instance and depend on insertion order
	tests := []hyperCacheGetOrSetCase{
		{
			name:          "get or set with valid key and value",
			key:           testKey1,
			value:         testValue1,
			expectedValue: testValue1,
		},
		{
			name:          "get or set with valid key and value with expiry",
			key:           testKey2,
			value:         testValue2,
			expiry:        time.Second,
			expectedValue: testValue2,
		},
		{
			name:        "get or set with nil value",
			key:         "key4",
			value:       nil,
			expectedErr: sentinel.ErrNilValue,
		},
		{
			name:          "get or set with key that has expired",
			key:           "key5",
			value:         "value5",
			expiry:        time.Millisecond,
			expectedValue: "value5",
			replacement:   "value5-again",
		},
		{
			name:          "get or set with key that already exists",
			key:           testKey1,
			value:         "value6",
			expectedValue: testValue1,
		},
	}

	cache, err := hypercache.NewInMemoryWithDefaults(context.TODO(), 10)
	require.NoError(t, err)

	t.Cleanup(func() { _ = cache.Stop(context.TODO()) })

	for _, tc := range tests { //nolint:paralleltest // subtests share cache instance
		t.Run(tc.name, func(t *testing.T) {
			runGetOrSetCase(t, cache, tc)
		})
	}
}
