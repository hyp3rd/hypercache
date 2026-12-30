package client_test

// JSON wire-shape keys shared across test fixtures. The cache
// server's batch/me/etc. endpoints all use snake_case JSON keys;
// declaring them as constants once keeps goconst happy and means a
// future wire-shape rename only touches this file.
const (
	// offlineSeed is a seed for clients that are built and never used:
	// the name does not resolve.
	offlineSeed = "http://cache-0.invalid:8080"

	jsonKey     = "key"
	jsonStored  = "stored"
	jsonOwners  = "owners"
	jsonResults = "results"
	jsonNode    = "node"
)
