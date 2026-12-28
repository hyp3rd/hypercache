package backend

import (
	"os"
	"testing"
)

// TestRedisIntegration_RealServers states whether the suite also ran
// against real servers. Every test that ranges over redisTargets runs
// against the in-process doubles and, in addition, against each deployment
// named in the environment:
//
//	HYPERCACHE_TEST_REDIS_ADDR           address of a Redis server
//	HYPERCACHE_TEST_REDIS_CLUSTER_ADDRS  comma-separated addresses of a Redis Cluster
//	HYPERCACHE_TEST_REDIS_PASSWORD       password for either, if they need one
//
// The suite writes under namespaces of its own and removes what it wrote,
// so the servers may hold other data. A variable that is set and points
// nowhere fails the tests that need it; this test only skips when none is
// set.
func TestRedisIntegration_RealServers(t *testing.T) {
	t.Parallel()

	if os.Getenv(envRedisAddr) == "" && os.Getenv(envRedisClusterAddrs) == "" {
		t.Skipf("no real server configured: set %s or %s to run the Redis suite against one", envRedisAddr, envRedisClusterAddrs)
	}

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSet(t, backend, "probe", "v", 0)
			assertValue(t, backend, "probe", "v")

			t.Logf("%s: %d master(s), real server: %v", target.name, fx.masters(t), !fx.isFake())
		})
	}
}
