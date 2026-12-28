// Command service uses a cache through the Service interface, wrapped
// with the logging and stats middleware.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/middleware"
)

const (
	cacheCapacity = 10
	timeoutFactor = 2
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), timeoutFactor*hypercache.DefaultTimeout)
	defer cancel()

	hyperCache, err := hypercache.NewInMemoryWithDefaults(ctx, cacheCapacity)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	// The middleware that records statistics writes to the collector the
	// cache already uses.
	statsCollector := hyperCache.StatsCollector

	// Any logger with a Printf method will do; this is the standard one.
	logger := log.Default()

	// Middleware runs in the order it is listed.
	svc := hypercache.ApplyMiddleware(
		hypercache.Service(hyperCache),
		func(next hypercache.Service) hypercache.Service {
			return middleware.NewLoggingMiddleware(next, logger)
		},
		func(next hypercache.Service) hypercache.Service {
			return middleware.NewStatsCollectorMiddleware(next, statsCollector)
		},
	)

	// Stopping the service stops the cache behind it.
	defer func() {
		stopErr := svc.Stop(ctx)
		if stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()

	err = writeAndRead(ctx, svc)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
}

// writeAndRead runs a few operations through the service.
func writeAndRead(ctx context.Context, svc hypercache.Service) error {
	err := svc.Set(ctx, "key string", "value any", 0)
	if err != nil {
		return err
	}

	value, ok := svc.Get(ctx, "key string")
	if !ok {
		fmt.Fprintln(os.Stdout, "key not found")

		return nil
	}

	fmt.Fprintln(os.Stdout, value)

	for i := range cacheCapacity {
		err = svc.Set(ctx, fmt.Sprintf("key%v", i), fmt.Sprintf("val%v", i), 0)
		if err != nil {
			return err
		}
	}

	items, errs := svc.GetMultiple(ctx, "key1", "key7", "key9", "key9999")
	for k, e := range errs {
		fmt.Fprintf(os.Stderr, "error fetching item %s: %s\n", k, e)
	}

	for k, v := range items {
		fmt.Fprintln(os.Stdout, k, v)
	}

	stored, err := svc.GetOrSet(ctx, "key9999", "val9999", 0)
	if err != nil {
		return err
	}

	fmt.Fprintln(os.Stdout, stored)

	return svc.Remove(ctx, "key9999", "key1")
}
