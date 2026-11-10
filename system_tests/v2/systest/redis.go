// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/offchainlabs/nitro/util/redisutil"
	"github.com/offchainlabs/nitro/util/testhelpers/flag"
)

// Redis is one Redis instance a run owns.
type Redis struct {
	URL    string
	Client redis.UniversalClient
	// Miniredis is nil under --test_redis.
	Miniredis *miniredis.Miniredis
}

// StartRedis starts a Redis instance for one run and closes it after the nodes
// stop. Call it from a PreBuild's start, and put URL into node config with a
// WithNodeConfig hook that reads the PreBuild's result.
//
// Under --test_redis, the instance is a database of that server, flushed when
// acquired. The database the flag names is left to v1's tests. A run waits for
// a free database. Two test binaries sharing one server can see each other's
// keys. Without the flag, the instance is a miniredis, whose TTLs never expire
// on their own.
func StartRedis(s *PreBuildEnv) *Redis {
	t := s.T
	t.Helper()
	if !redisutil.IsSharedTestRedisInstance() {
		srv, err := miniredis.Run()
		if err != nil {
			t.Fatalf("systest: starting miniredis: %v", err)
		}
		t.Cleanup(srv.Close)
		r := newRedis(s, fmt.Sprintf("redis://%s/0", srv.Addr()))
		r.Miniredis = srv
		return r
	}
	db, err := sharedRedisDBs.acquire(s.Ctx, *testflag.RedisFlag)
	if err != nil {
		t.Fatalf("systest: acquiring a --test_redis database: %v", err)
	}
	t.Cleanup(func() { sharedRedisDBs.release(db) })
	dbURL, err := withRedisDB(*testflag.RedisFlag, db)
	if err != nil {
		t.Fatalf("systest: %v", err)
	}
	r := newRedis(s, dbURL)
	if err := r.Client.FlushDB(s.Ctx).Err(); err != nil {
		t.Fatalf("systest: flushing database %d of --test_redis: %v", db, err)
	}
	return r
}

// NewRedis returns a PreBuild that only starts a Redis instance. Register it
// with WithPreBuild or WithSeqCoordinator.
func NewRedis() *PreBuild[*Redis] { return NewPreBuild(StartRedis) }

func newRedis(s *PreBuildEnv, redisURL string) *Redis {
	s.T.Helper()
	client, err := redisutil.RedisClientFromURL(redisURL)
	if err != nil {
		s.T.Fatalf("systest: redis client for %s: %v", redisURL, err)
	}
	s.T.Cleanup(func() { _ = client.Close() })
	return &Redis{URL: redisURL, Client: client}
}

// withRedisDB returns redisURL pointing at database db. It drops any db query
// parameter, which go-redis would let override the path.
func withRedisDB(redisURL string, db int) (string, error) {
	u, err := url.Parse(redisURL)
	if err != nil {
		return "", fmt.Errorf("parsing --test_redis %q: %w", redisURL, err)
	}
	if u.Scheme != "redis" && u.Scheme != "rediss" {
		return "", fmt.Errorf("--test_redis %q: systest supports only redis:// and rediss://", redisURL)
	}
	u.Path = "/" + strconv.Itoa(db)
	q := u.Query()
	q.Del("db")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// redisDBPool gives each concurrent run its own database of the --test_redis
// server. Coordinator keys have fixed names, which rules out a per-run key prefix.
type redisDBPool struct {
	once sync.Once
	free chan int
	err  error
}

var sharedRedisDBs redisDBPool

func (p *redisDBPool) acquire(ctx context.Context, redisURL string) (int, error) {
	p.once.Do(func() {
		// With ctx, one run's cancellation would cache an error for every later run.
		countCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		opts, err := redis.ParseURL(redisURL)
		if err != nil {
			p.err = fmt.Errorf("parsing --test_redis %q: %w", redisURL, err)
			return
		}
		var n int
		n, p.err = redisDatabaseCount(countCtx, redisURL)
		if p.err == nil {
			p.fill(n, opts.DB)
		}
	})
	if p.err != nil {
		return 0, p.err
	}
	select {
	case db := <-p.free:
		return db, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (p *redisDBPool) fill(databases, reserved int) {
	p.free = make(chan int, databases)
	for db := range databases {
		if db != reserved {
			p.free <- db
		}
	}
}

func (p *redisDBPool) release(db int) { p.free <- db }

func redisDatabaseCount(ctx context.Context, redisURL string) (int, error) {
	client, err := redisutil.RedisClientFromURL(redisURL)
	if err != nil {
		return 0, err
	}
	defer client.Close()
	cfg, err := client.ConfigGet(ctx, "databases").Result()
	if err != nil {
		return 0, fmt.Errorf("CONFIG GET databases on %s: %w", redisURL, err)
	}
	n, err := strconv.Atoi(cfg["databases"])
	if err != nil || n < 2 {
		return 0, fmt.Errorf("%s has %q databases; systest needs at least 2", redisURL, cfg["databases"])
	}
	return n, nil
}
