package rediscluster

import (
	"strings"

	"github.com/hyp3rd/ewrap"
	"github.com/redis/go-redis/v9"

	"github.com/hyp3rd/hypercache/internal/constants"
)

// Store is a redis cluster store instance with a ClusterClient.
type Store struct {
	Client *redis.ClusterClient
}

// New creates a redis cluster store from the given options.
//
// The options are handed to go-redis as they are. In particular the store
// installs no dialer of its own: go-redis builds every node connection
// from DialTimeout and TLSConfig, so a TLS configuration is what makes the
// connections encrypted, and credentials are only sent once the handshake
// has completed.
func New(opts ...Option) (*Store, error) {
	opt := &redis.ClusterOptions{
		MaxRetries:   constants.RedisClientMaxRetries,
		DialTimeout:  constants.RedisDialTimeout,
		ReadTimeout:  constants.RedisClientReadTimeout,
		WriteTimeout: constants.RedisClientWriteTimeout,
		PoolSize:     constants.RedisClientPoolSize,
		MinIdleConns: constants.RedisClientMinIdleConns,
		PoolTimeout:  constants.RedisClientPoolTimeout,
	}

	ApplyOptions(opt, opts...)

	if len(opt.Addrs) == 0 {
		return nil, ewrap.New("redis cluster addrs are empty")
	}

	for _, addr := range opt.Addrs {
		if strings.TrimSpace(addr) == "" {
			return nil, ewrap.New("redis cluster address is empty")
		}
	}

	cli := redis.NewClusterClient(opt)

	return &Store{Client: cli}, nil
}
