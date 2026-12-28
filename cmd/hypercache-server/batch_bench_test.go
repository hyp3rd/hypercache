package main

import (
	"context"
	"strconv"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/client"
)

const (
	benchBatchItems = 200
	benchBatchValue = 256
)

func benchBatch() []client.BatchSetItem {
	items := make([]client.BatchSetItem, benchBatchItems)
	for i := range items {
		items[i] = client.BatchSetItem{Key: "bench-batch-" + strconv.Itoa(i), Value: make([]byte, benchBatchValue)}
	}

	return items
}

// BenchmarkBatch_LiveCluster measures a batch of 200 items through the
// client API of a three-node cluster that replicates every key to all
// three over the peer transport: what a batch costs end to end.
func BenchmarkBatch_LiveCluster(b *testing.B) {
	nodes := startLiveCluster(b, 3, openPolicy())
	c := contractClient(b, apiURLs(nodes))
	ctx := context.Background()
	items := benchBatch()

	keys := make([]string, len(items))
	for i, item := range items {
		keys[i] = item.Key
	}

	b.Run("put", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			results, err := c.BatchSet(ctx, items)
			if err != nil || len(results) != len(items) {
				b.Fatalf("batch set: %d results, %v", len(results), err)
			}
		}
	})

	b.Run("get", func(b *testing.B) {
		b.ReportAllocs()

		for b.Loop() {
			results, err := c.BatchGet(ctx, keys)
			if err != nil || len(results) != len(keys) {
				b.Fatalf("batch get: %d results, %v", len(results), err)
			}
		}
	})
}
