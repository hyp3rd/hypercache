package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache"
)

func TestHyperCache_Get(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		key  string
		// value is stored under key before the read, unless it is nil.
		value  any
		expiry time.Duration
		// expired makes the test wait for the stored value to expire
		// before it reads.
		expired       bool
		expectedValue any
		expectedFound bool
	}{
		{
			name:          "get with valid key",
			key:           testKey1,
			value:         testValue1,
			expectedValue: testValue1,
			expectedFound: true,
		},
		{
			name:          "get with valid key and value with expiry",
			key:           testKey2,
			value:         testValue2,
			expiry:        time.Hour,
			expectedValue: testValue2,
			expectedFound: true,
		},
		{
			name:    "get with expired key",
			key:     "key4",
			value:   "value4",
			expiry:  time.Millisecond,
			expired: true,
		},
		{
			name: "get with non-existent key",
			key:  "key5",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cache, err := hypercache.NewInMemoryWithDefaults(context.Background(), 10)
			require.NoError(t, err)

			t.Cleanup(func() { _ = cache.Stop(context.Background()) })

			if tc.value != nil {
				require.NoError(t, cache.Set(t.Context(), tc.key, tc.value, tc.expiry))
			}

			if tc.expired {
				require.Eventually(t, func() bool {
					_, found := cache.Get(t.Context(), tc.key)

					return !found
				}, 5*time.Second, time.Millisecond, "the value never expired")

				// The read that found the value expired removed it.
				require.Zero(t, cache.Count(t.Context()))
			}

			val, found := cache.Get(t.Context(), tc.key)
			require.Equal(t, tc.expectedFound, found)
			require.Equal(t, tc.expectedValue, val)
		})
	}
}
