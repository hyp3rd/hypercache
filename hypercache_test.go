package hypercache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

func TestHyperCache_New(t *testing.T) {
	t.Parallel()

	// Test that an error is returned when the capacity is negative
	_, err := NewInMemoryWithDefaults(context.TODO(), -1)
	if err == nil {
		t.Error("Expected an error when capacity is negative, got nil")
	}

	// Test that a new HyperCache is returned when the capacity is 0
	cache, err := NewInMemoryWithDefaults(context.TODO(), 0)
	if err != nil {
		t.Errorf("Unexpected error when capacity is 0: %v", err)
	}

	if cache == nil {
		t.Error("Expected a new HyperCache when capacity is 0, got nil")
	}

	// Test that a new HyperCache is returned when the capacity is positive
	cache, err = NewInMemoryWithDefaults(context.TODO(), 10)
	if err != nil {
		t.Errorf("Unexpected error when capacity is positive: %v", err)
	}

	if cache == nil {
		t.Error("Expected a new HyperCache when capacity is positive, got nil")
	}
}

func TestHyperCache_WithStatsCollector(t *testing.T) {
	t.Parallel()

	// Test with default stats collector
	cache, err := NewInMemoryWithDefaults(context.TODO(), 10)
	require.NoError(t, err)
	require.NotNil(t, cache.StatsCollector)
}

func TestHyperCache_WithExpirationInterval(t *testing.T) {
	t.Parallel()

	// Test with default expiration interval
	cache, err := NewInMemoryWithDefaults(context.TODO(), 10)
	require.NoError(t, err)
	require.Equal(t, 30*time.Minute, cache.ExpirationInterval())

	config := &Config[backend.InMemory]{
		BackendType: constants.InMemoryBackend,
		HyperCacheOptions: []Option[backend.InMemory]{
			WithExpirationInterval[backend.InMemory](1 * time.Hour),
		},
		InMemoryOptions: []backend.Option[backend.InMemory]{
			backend.WithCapacity[backend.InMemory](10),
		},
	}
	// Test with custom expiration interval
	hcm := GetDefaultManager()

	cache, err = New(context.TODO(), hcm, config)
	require.NoError(t, err)
	require.Equal(t, 1*time.Hour, cache.ExpirationInterval())
}

func TestHyperCache_WithEvictionInterval(t *testing.T) {
	t.Parallel()

	// Test with default eviction interval
	cache, err := NewInMemoryWithDefaults(context.TODO(), 10)
	require.NoError(t, err)
	require.Equal(t, 10*time.Minute, cache.EvictionInterval())

	// Test with custom eviction interval
	config := &Config[backend.InMemory]{
		BackendType: constants.InMemoryBackend,
		HyperCacheOptions: []Option[backend.InMemory]{
			WithEvictionInterval[backend.InMemory](1 * time.Hour),
		},
		InMemoryOptions: []backend.Option[backend.InMemory]{
			backend.WithCapacity[backend.InMemory](10),
		},
	}
	hcm := GetDefaultManager()
	// Test with custom eviction interval
	cache, err = New(context.TODO(), hcm, config)
	require.NoError(t, err)
	require.Equal(t, 1*time.Hour, cache.EvictionInterval())
}

func TestHyperCache_WithMaxEvictionCount(t *testing.T) {
	t.Parallel()

	// By default a background pass removes as many items as it takes to
	// get back within the capacity: there is no maximum.
	cache, err := NewInMemoryWithDefaults(context.TODO(), 10)
	require.NoError(t, err)
	require.Zero(t, cache.MaxEvictionCount())

	// Test with custom max eviction count
	config := &Config[backend.InMemory]{
		BackendType: constants.InMemoryBackend,
		HyperCacheOptions: []Option[backend.InMemory]{
			WithEvictionInterval[backend.InMemory](1 * time.Hour),
			WithMaxEvictionCount[backend.InMemory](5),
		},
		InMemoryOptions: []backend.Option[backend.InMemory]{
			backend.WithCapacity[backend.InMemory](10),
		},
	}
	hcm := GetDefaultManager()

	cache, err = New(context.TODO(), hcm, config)
	require.NoError(t, err)
	require.Equal(t, uint64(5), cache.MaxEvictionCount())
}
