// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/util/redisutil"
)

func TestWithRedisDB(t *testing.T) {
	for in, want := range map[string]string{ // #nosec G101
		"redis://localhost:6379/0":                "redis://localhost:6379/7",
		"redis://localhost:6379":                  "redis://localhost:6379/7",
		"redis://:pw@localhost:6379/0?protocol=3": "redis://:pw@localhost:6379/7?protocol=3",
		"rediss://user:pw@cache.example:6380/3":   "rediss://user:pw@cache.example:6380/7",
		"redis://localhost:6379?db=0":             "redis://localhost:6379/7",
	} {
		got, err := withRedisDB(in, 7)
		if err != nil || got != want {
			t.Errorf("withRedisDB(%q, 7) = %q, %v; want %q", in, got, err, want)
		}
	}
	if got, err := withRedisDB("redis+sentinel://h:26379/mymaster", 7); err == nil {
		t.Errorf("withRedisDB accepted a sentinel URL as %q", got)
	}
}

func TestRedisDBPoolSkipsReservedAndBlocksWhenEmpty(t *testing.T) {
	var p redisDBPool
	p.once.Do(func() {})
	p.fill(3, 1)
	ctx := t.Context()
	first, err := p.acquire(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.acquire(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || first == 1 || second == 1 {
		t.Fatalf("acquired databases %d and %d, want 0 and 2", first, second)
	}

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := p.acquire(short, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire from an empty pool returned %v, want it to wait for the deadline", err)
	}

	p.release(first)
	if db, err := p.acquire(ctx, ""); err != nil || db != first {
		t.Fatalf("acquire after release = %d, %v; want %d", db, err, first)
	}
}

func TestStartRedisWithoutFlagRunsMiniredis(t *testing.T) {
	if redisutil.IsSharedTestRedisInstance() {
		t.Skip("--test_redis is set")
	}
	r := StartRedis(&PreBuildEnv{T: t, Ctx: t.Context()})
	if err := r.Client.Set(t.Context(), "k", "v", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Client.Get(t.Context(), "k").Result(); err != nil || got != "v" {
		t.Fatalf("Get = %q, %v; want v", got, err)
	}
}
