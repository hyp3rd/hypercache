package backend

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Environment variables that point the suite at real servers. Unset, the
// suite runs against in-process doubles only.
const (
	envRedisAddr         = "HYPERCACHE_TEST_REDIS_ADDR"
	envRedisClusterAddrs = "HYPERCACHE_TEST_REDIS_CLUSTER_ADDRS"
	envRedisPassword     = "HYPERCACHE_TEST_REDIS_PASSWORD"
)

const (
	// redisSlots is the number of hash slots of a Redis Cluster.
	redisSlots = 16384
	// fakeMasters is the number of masters in the cluster double.
	fakeMasters = 3
	// mainLabel names the namespace a test gets when it asks for none.
	mainLabel = "main"
)

// ttlNone is what a TTL lookup returns for a key that does not expire.
const ttlNone = time.Duration(-1)

// fakeRedis is the in-process Redis double. It answers the Redis protocol
// on a real socket and lets a test move its clock and inject failures. It
// does not page its scans and it does not reject commands that span hash
// slots, which is why paging and slots have tests of their own.
type fakeRedis = miniredis.Miniredis

// redisBackend is the surface the Redis and Redis Cluster backends share.
// The suite is written against it so that every expectation holds for both.
type redisBackend interface {
	Get(ctx context.Context, key string) (*cache.Item, bool)
	GetE(ctx context.Context, key string) (*cache.Item, bool, error)
	Set(ctx context.Context, item *cache.Item) error
	Remove(ctx context.Context, keys ...string) error
	List(ctx context.Context, filters ...IFilter) ([]*cache.Item, error)
	Clear(ctx context.Context) error
	Count(ctx context.Context) int
	CountE(ctx context.Context) (int, error)
	Capacity() int
	SetCapacity(capacity int)
}

// redisFixture is one Redis deployment with the clients a test needs: the
// recorded one the backend under test uses, and a plain one for looking at
// the servers behind the backend's back.
type redisFixture struct {
	// id is unique to the fixture and part of every name it hands out, so
	// tests sharing a real server cannot see each other's keys.
	id string

	fakes []*fakeRedis

	single    *redis.Client
	clustered *redis.ClusterClient

	adminSingle    *redis.Client
	adminClustered *redis.ClusterClient

	// issued records the commands as the backend hands them to its
	// client. wire records them as they are sent to each node, after the
	// cluster client has routed them. On a single node they are the same.
	issued *commandLog
	wire   *commandLog
}

// redisSetup is the configuration of a backend under test.
type redisSetup struct {
	// namespace is passed through the namespace option when not empty.
	namespace string
	// keysSetName is passed through the keys-set-name option when not
	// empty.
	keysSetName string
	serializer  Serializer
	capacity    int
}

// redisTarget is a deployment the suite can run against.
type redisTarget struct {
	name    string
	cluster bool
	start   func(tb testing.TB) *redisFixture
}

// redisTargets returns the in-process doubles, plus the real deployments
// the environment points at.
func redisTargets() []redisTarget {
	targets := []redisTarget{
		{name: "redis", start: startFakeRedis},
		{name: "redis cluster", cluster: true, start: startFakeCluster},
	}

	addr := os.Getenv(envRedisAddr)
	if addr != "" {
		targets = append(targets, redisTarget{name: "real redis", start: func(tb testing.TB) *redisFixture {
			tb.Helper()

			return connectRedis(tb, addr, os.Getenv(envRedisPassword))
		}})
	}

	addrs := os.Getenv(envRedisClusterAddrs)
	if addrs != "" {
		targets = append(targets, redisTarget{name: "real redis cluster", cluster: true, start: func(tb testing.TB) *redisFixture {
			tb.Helper()

			return connectCluster(tb, strings.Split(addrs, ","))
		}})
	}

	return targets
}

// clusterTargets returns the cluster deployments among redisTargets.
func clusterTargets() []redisTarget {
	return slices.DeleteFunc(redisTargets(), func(target redisTarget) bool { return !target.cluster })
}

// fakeTargets returns the deployments whose servers a test controls.
func fakeTargets() []redisTarget {
	const doubles = 2

	return redisTargets()[:doubles]
}

func newFixtureID(tb testing.TB) string {
	tb.Helper()

	const idBytes = 6

	raw := make([]byte, idBytes)

	_, err := rand.Read(raw)
	if err != nil {
		tb.Fatalf("random id: %v", err)
	}

	return hex.EncodeToString(raw)
}

// Timeouts of the suite's clients: long enough for a loaded machine, and
// with no retries, so that a test of a failure does not wait for them.
const (
	testDialTimeout = 5 * time.Second
	testIOTimeout   = 10 * time.Second
)

func testClientOptions(addr, password string) *redis.Options {
	return &redis.Options{
		Addr:          addr,
		Password:      password,
		MaxRetries:    -1,
		DialerRetries: 1,
		DialTimeout:   testDialTimeout,
		ReadTimeout:   testIOTimeout,
		WriteTimeout:  testIOTimeout,
	}
}

func testClusterOptions(password string) *redis.ClusterOptions {
	return &redis.ClusterOptions{
		Password:      password,
		MaxRetries:    -1,
		DialerRetries: 1,
		DialTimeout:   testDialTimeout,
		ReadTimeout:   testIOTimeout,
		WriteTimeout:  testIOTimeout,
	}
}

func startFakeRedis(tb testing.TB) *redisFixture {
	tb.Helper()

	server := miniredis.RunT(tb)
	fx := connectRedis(tb, server.Addr(), "")

	fx.fakes = []*fakeRedis{server}

	return fx
}

func connectRedis(tb testing.TB, addr, password string) *redisFixture {
	tb.Helper()

	log := &commandLog{}

	fx := &redisFixture{
		id:          newFixtureID(tb),
		single:      redis.NewClient(testClientOptions(addr, password)),
		adminSingle: redis.NewClient(testClientOptions(addr, password)),
		issued:      log,
		wire:        log,
	}

	fx.single.AddHook(log)

	tb.Cleanup(func() {
		_ = fx.single.Close()
		_ = fx.adminSingle.Close()
	})

	err := fx.adminSingle.Ping(tb.Context()).Err()
	if err != nil {
		tb.Fatalf("redis at %s is not reachable: %v", addr, err)
	}

	return fx
}

// fakeTopology spreads the hash slots evenly over the given addresses, the
// way a cluster with that many masters and no replicas does.
func fakeTopology(addrs []string) func(context.Context) ([]redis.ClusterSlot, error) {
	return func(context.Context) ([]redis.ClusterSlot, error) {
		slots := make([]redis.ClusterSlot, 0, len(addrs))
		width := redisSlots / len(addrs)

		for i, addr := range addrs {
			end := (i+1)*width - 1
			if i == len(addrs)-1 {
				end = redisSlots - 1
			}

			slots = append(slots, redis.ClusterSlot{Start: i * width, End: end, Nodes: []redis.ClusterNode{{Addr: addr}}})
		}

		return slots, nil
	}
}

// startFakeCluster runs several independent doubles behind a cluster
// client that is told which slots each one serves. The client routes every
// command by slot, so the keys really are spread over the servers and each
// server only knows its share, as the masters of a real cluster do.
func startFakeCluster(tb testing.TB) *redisFixture {
	tb.Helper()

	servers := make([]*fakeRedis, 0, fakeMasters)
	addrs := make([]string, 0, fakeMasters)

	for range fakeMasters {
		server := miniredis.RunT(tb)

		servers = append(servers, server)
		// The address is read once: the client asks for the topology
		// again later, possibly after a test has stopped the server.
		addrs = append(addrs, server.Addr())
	}

	options, admin := testClusterOptions(""), testClusterOptions("")

	options.ClusterSlots = fakeTopology(addrs)
	admin.ClusterSlots = fakeTopology(addrs)

	fx := newClusterFixture(tb, options, admin)

	fx.fakes = servers

	return fx
}

func connectCluster(tb testing.TB, addrs []string) *redisFixture {
	tb.Helper()

	password := os.Getenv(envRedisPassword)
	options, admin := testClusterOptions(password), testClusterOptions(password)

	options.Addrs = addrs
	admin.Addrs = addrs

	return newClusterFixture(tb, options, admin)
}

func newClusterFixture(tb testing.TB, options, admin *redis.ClusterOptions) *redisFixture {
	tb.Helper()

	fx := &redisFixture{
		id:             newFixtureID(tb),
		clustered:      redis.NewClusterClient(options),
		adminClustered: redis.NewClusterClient(admin),
		issued:         &commandLog{},
		wire:           &commandLog{},
	}

	fx.clustered.AddHook(fx.issued)
	fx.clustered.OnNewNode(func(node *redis.Client) { node.AddHook(fx.wire) })

	tb.Cleanup(func() {
		_ = fx.clustered.Close()
		_ = fx.adminClustered.Close()
	})

	err := fx.adminClustered.Ping(tb.Context()).Err()
	if err != nil {
		tb.Fatalf("redis cluster is not reachable: %v", err)
	}

	return fx
}

// isCluster reports whether the fixture is a cluster.
func (f *redisFixture) isCluster() bool { return f.clustered != nil }

// isFake reports whether the servers are in-process doubles, whose clock
// and failures a test can control.
func (f *redisFixture) isFake() bool { return len(f.fakes) > 0 }

// masters is the number of nodes that hold keys.
func (f *redisFixture) masters(tb testing.TB) int {
	tb.Helper()

	if !f.isCluster() {
		return 1
	}

	var (
		mu    sync.Mutex
		count int
	)

	err := f.adminClustered.ForEachMaster(tb.Context(), func(context.Context, *redis.Client) error {
		mu.Lock()
		defer mu.Unlock()

		count++

		return nil
	})
	if err != nil {
		tb.Fatalf("counting masters: %v", err)
	}

	return count
}

// namespace returns a namespace no other fixture uses.
func (f *redisFixture) namespace(label string) string {
	return "test-" + f.id + "-" + label
}

// name returns what a key of the main namespace is called in Redis.
func (f *redisFixture) name(key string) string {
	return f.namespace(mainLabel) + ":" + key
}

// foreignKey returns a key outside every namespace, unique to the fixture.
func (f *redisFixture) foreignKey(label string) string {
	return "other-app-" + f.id + "-" + label
}

// open builds the backend under test on the recorded client. A setup
// without a namespace gets the fixture's main one, so that tests sharing a
// server stay apart; the test of the default namespace uses build.
func (f *redisFixture) open(tb testing.TB, setup redisSetup) redisBackend {
	tb.Helper()

	if setup.namespace == "" && setup.keysSetName == "" {
		setup.namespace = f.namespace(mainLabel)
	}

	backend := f.build(tb, setup)
	ctx := context.WithoutCancel(tb.Context())

	tb.Cleanup(func() { _ = backend.Clear(ctx) })

	return backend
}

// build constructs a backend exactly as configured, on the recorded
// client.
func (f *redisFixture) build(tb testing.TB, setup redisSetup) redisBackend {
	tb.Helper()

	return f.buildOn(tb, f.single, f.clustered, setup)
}

// openUnrecorded builds a backend on the plain client. A benchmark uses it
// so that it measures the backend and not the recording of its commands.
func (f *redisFixture) openUnrecorded(tb testing.TB) redisBackend {
	tb.Helper()

	backend := f.buildOn(tb, f.adminSingle, f.adminClustered, redisSetup{namespace: f.namespace(mainLabel)})
	ctx := context.WithoutCancel(tb.Context())

	tb.Cleanup(func() { _ = backend.Clear(ctx) })

	return backend
}

// buildOn constructs a backend on whichever of the two clients is set.
func (f *redisFixture) buildOn(tb testing.TB, single *redis.Client, clustered *redis.ClusterClient, setup redisSetup) redisBackend {
	tb.Helper()

	var (
		built any
		err   error
	)

	if f.isCluster() {
		built, err = NewRedisCluster(clusterOptions(clustered, setup)...)
	} else {
		built, err = NewRedis(singleOptions(single, setup)...)
	}

	if err != nil {
		tb.Fatalf("building the backend: %v", err)
	}

	backend, ok := built.(redisBackend)
	if !ok {
		tb.Fatalf("%T does not provide the shared Redis surface", built)
	}

	return backend
}

func singleOptions(client *redis.Client, setup redisSetup) []Option[Redis] {
	options := []Option[Redis]{WithRedisClient(client), WithCapacity[Redis](setup.capacity)}

	if setup.namespace != "" {
		options = append(options, WithRedisNamespace(setup.namespace))
	}

	if setup.keysSetName != "" {
		options = append(options, WithKeysSetName(setup.keysSetName))
	}

	if setup.serializer != nil {
		options = append(options, WithSerializer(setup.serializer))
	}

	return options
}

func clusterOptions(client *redis.ClusterClient, setup redisSetup) []Option[RedisCluster] {
	options := []Option[RedisCluster]{WithRedisClusterClient(client), WithCapacity[RedisCluster](setup.capacity)}

	if setup.namespace != "" {
		options = append(options, WithRedisClusterNamespace(setup.namespace))
	}

	if setup.keysSetName != "" {
		options = append(options, WithClusterKeysSetName(setup.keysSetName))
	}

	if setup.serializer != nil {
		options = append(options, WithClusterSerializer(setup.serializer))
	}

	return options
}

// admin returns the plain client; it routes by slot on a cluster.
func (f *redisFixture) admin() redis.UniversalClient {
	if f.isCluster() {
		return f.adminClustered
	}

	return f.adminSingle
}

// eachMaster runs visit on every node that holds keys.
func (f *redisFixture) eachMaster(tb testing.TB, visit func(ctx context.Context, node *redis.Client) error) {
	tb.Helper()

	var err error

	if f.isCluster() {
		err = f.adminClustered.ForEachMaster(tb.Context(), visit)
	} else {
		err = visit(tb.Context(), f.adminSingle)
	}

	if err != nil {
		tb.Fatalf("visiting the servers: %v", err)
	}
}

// names returns every key on every server that carries the fixture's id,
// whatever its type.
func (f *redisFixture) names(tb testing.TB) []string {
	tb.Helper()

	var (
		mu    sync.Mutex
		names []string
	)

	f.eachMaster(tb, func(ctx context.Context, node *redis.Client) error {
		found, err := scanAll(ctx, node, "*"+f.id+"*")

		mu.Lock()
		defer mu.Unlock()

		names = append(names, found...)

		return err
	})

	slices.Sort(names)

	return slices.Compact(names)
}

func scanAll(ctx context.Context, node *redis.Client, pattern string) ([]string, error) {
	var (
		names  []string
		cursor uint64
	)

	for {
		page, next, err := node.Scan(ctx, cursor, pattern, redisBatchSize).Result()
		if err != nil {
			return nil, fmt.Errorf("scanning for %q: %w", pattern, err)
		}

		names = append(names, page...)

		if next == 0 {
			return names, nil
		}

		cursor = next
	}
}

// put writes a plain string the backend knows nothing about, and removes
// it when the test ends.
func (f *redisFixture) put(tb testing.TB, name, value string) {
	tb.Helper()

	err := f.admin().Set(tb.Context(), name, value, 0).Err()
	if err != nil {
		tb.Fatalf("writing %q: %v", name, err)
	}

	ctx := context.WithoutCancel(tb.Context())

	tb.Cleanup(func() { _ = f.admin().Del(ctx, name).Err() })
}

// putHash writes a key of a type the backends never use.
func (f *redisFixture) putHash(tb testing.TB, name string) {
	tb.Helper()

	err := f.admin().HSet(tb.Context(), name, "field", "value").Err()
	if err != nil {
		tb.Fatalf("writing %q: %v", name, err)
	}

	ctx := context.WithoutCancel(tb.Context())

	tb.Cleanup(func() { _ = f.admin().Del(ctx, name).Err() })
}

// exists reports whether name is present on its server.
func (f *redisFixture) exists(tb testing.TB, name string) bool {
	tb.Helper()

	count, err := f.admin().Exists(tb.Context(), name).Result()
	if err != nil {
		tb.Fatalf("checking %q: %v", name, err)
	}

	return count == 1
}

// assertStored fails the test unless name is present on its server.
func (f *redisFixture) assertStored(tb testing.TB, name string) {
	tb.Helper()

	if !f.exists(tb, name) {
		tb.Errorf("%q is not on the server", name)
	}
}

// assertNotStored fails the test if name is present on its server.
func (f *redisFixture) assertNotStored(tb testing.TB, name string) {
	tb.Helper()

	if f.exists(tb, name) {
		tb.Errorf("%q is on the server", name)
	}
}

// assertNothingLeft fails the test if any key of the fixture is left on
// any server.
func (f *redisFixture) assertNothingLeft(tb testing.TB) {
	tb.Helper()

	left := f.names(tb)
	if len(left) != 0 {
		tb.Errorf("%d keys left on the servers, among them %q", len(left), left[0])
	}
}

// ttl returns the remaining time to live of name in the server's own
// millisecond resolution.
func (f *redisFixture) ttl(tb testing.TB, name string) time.Duration {
	tb.Helper()

	remaining, err := f.admin().PTTL(tb.Context(), name).Result()
	if err != nil {
		tb.Fatalf("reading the TTL of %q: %v", name, err)
	}

	return remaining
}

// advance moves the clock of every double forward. It does nothing on a
// real server, where time passes by itself.
func (f *redisFixture) advance(elapsed time.Duration) {
	for _, server := range f.fakes {
		server.FastForward(elapsed)
	}
}

// failWith makes every double answer every command with an error, until
// the test ends.
func (f *redisFixture) failWith(tb testing.TB, message string) {
	tb.Helper()

	for _, server := range f.fakes {
		server.SetError(message)
	}

	tb.Cleanup(func() {
		for _, server := range f.fakes {
			server.SetError("")
		}
	})
}

// stop shuts every double down.
func (f *redisFixture) stop() {
	for _, server := range f.fakes {
		server.Close()
	}
}
