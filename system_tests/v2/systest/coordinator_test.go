// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/util/redisutil"
)

func TestWithSeqCoordinatorPanics(t *testing.T) {
	r, other := NewRedis(), NewRedis()
	cases := []struct {
		name string
		fn   func(*builder)
		want string
	}{
		{"nil Redis", func(b *builder) { WithSeqCoordinator(nil) }, "requires a non-nil Redis"},
		{"switch to itself", func(b *builder) { WithSeqCoordinator(r, CoordinatorSwitchTo(r)) }, "needs a different Redis"},
		{"applied twice", func(b *builder) { WithSeqCoordinator(r)(b); WithSeqCoordinator(other)(b) }, "WithSeqCoordinator applied twice"},
		{"Redis also passed to WithPreBuild", func(b *builder) { WithPreBuild(r)(b); WithSeqCoordinator(r)(b) }, "WithPreBuild applied twice"},
		{"switch target also passed to WithPreBuild", func(b *builder) {
			WithSeqCoordinator(r, CoordinatorSwitchTo(other))(b)
			WithPreBuild(other)(b)
		}, "WithPreBuild applied twice"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mustPanic(t, c.want, func() { c.fn(newBuilder()) })
		})
	}
}

func TestWithSeqCoordinatorWithoutAParentChain(t *testing.T) {
	b := newBuilder()
	WithFollower(Sequences())(b)
	WithSeqCoordinator(NewRedis())(b)
	b.validate()
	if b.freeze("").parentChain {
		t.Fatal("WithSeqCoordinator added a parent chain")
	}
}

func TestWithSeqCoordinatorReachesEveryCell(t *testing.T) {
	r, next := NewRedis(), NewRedis()
	b := newBuilder()
	b.name = "X"
	WithL1()(b)
	WithFollower(Sequences())(b)
	WithSeqCoordinator(r, CoordinatorSwitchTo(next))(b)
	MatrixStateScheme(StateSchemeHash, StateSchemePath)(b)
	b.validate()
	for _, cell := range expandMatrix(b, scheduleParams{}) {
		c := cell.overrides.coordinator
		if c == nil || !slices.Equal([]preBuilder{c.redis, c.switchTo}, []preBuilder{r, next}) {
			t.Fatalf("cell %q coordinator = %+v", cell.Spec.Name, c)
		}
		if !slices.Equal(cell.overrides.preBuilds, []preBuilder{r, next}) {
			t.Fatalf("cell %q pre-builds = %v, want both instances", cell.Spec.Name, cell.overrides.preBuilds)
		}
	}
}

func TestCoordinatorMembersAreSequencingFollowers(t *testing.T) {
	b := newBuilder()
	WithL1()(b)
	WithFollower(Sequences())(b)
	WithFollower()(b)
	WithFollower(Sequences())(b)
	got := coordinatorMembers(overrides{Followers: b.followers})
	if want := []string{"l2", "follower", "follower3"}; !slices.Equal(got, want) {
		t.Fatalf("members = %v, want %v", got, want)
	}
}

func TestCoordinatorWritesPrioritiesAndJoins(t *testing.T) {
	r, next := NewRedis(), NewRedis()
	s := &PreBuildEnv{T: t, Ctx: t.Context()}
	e := newEnv(t, context.Background(), Spec{})
	e.preBuilt = map[any]any{r: StartRedis(s), next: StartRedis(s)}
	c := &coordinatorSpec{redis: r, switchTo: next}

	c.writePriorities(e, []string{"l2", "follower"})
	l2URL, followerURL := e.coordinatorURL("l2"), e.coordinatorURL("follower")
	for _, p := range []*PreBuild[*Redis]{r, next} {
		got, err := p.Get(e).Client.Get(t.Context(), redisutil.PRIORITIES_KEY).Result()
		if err != nil || got != l2URL+","+followerURL {
			t.Fatalf("priorities = %q, %v", got, err)
		}
	}

	cfg := &NodeConfig{Node: arbnode.ConfigDefaultL1Test(), Stack: &node.Config{}}
	c.join(e, cfg, "follower")
	sc := cfg.Node.SeqCoordinator
	if !sc.Enable || sc.RedisUrl != r.Get(e).URL || sc.NewRedisUrl != next.Get(e).URL || sc.MyUrl != followerURL {
		t.Fatalf("SeqCoordinator = %+v", sc)
	}
	if cfg.Stack.IPCPath != followerURL || cfg.Stack.IPCEndpoint() != followerURL {
		t.Fatalf("IPCPath = %q, endpoint %q, want %q", cfg.Stack.IPCPath, cfg.Stack.IPCEndpoint(), followerURL)
	}
	if len(followerURL) >= 104 {
		t.Fatalf("socket path %q has %d bytes, past macOS's limit", followerURL, len(followerURL))
	}
	if err := cfg.Node.Validate(); err != nil {
		t.Fatalf("joined config fails validation: %v", err)
	}
}

func TestSetCoordinatorPrioritiesWritesEveryInstance(t *testing.T) {
	r, next := NewRedis(), NewRedis()
	s := &PreBuildEnv{T: t, Ctx: t.Context()}
	e := newEnv(t, context.Background(), Spec{})
	e.preBuilt = map[any]any{r: StartRedis(s), next: StartRedis(s)}
	c := &coordinatorSpec{redis: r, switchTo: next}
	c.writePriorities(e, []string{"l2", "follower"})

	member := func(name string) *L2Handle {
		cfg := &NodeConfig{Node: arbnode.ConfigDefaultL1Test(), Stack: &node.Config{}}
		c.join(e, cfg, name)
		return &L2Handle{ChainHandle: ChainHandle{name: name, e: e}, boot: &nodeBoot{nodeCfg: cfg.Node}}
	}
	l2, follower := member("l2"), member("follower")
	e.SetCoordinatorPriorities(follower, l2)

	want := e.CoordinatorURL(follower) + "," + e.CoordinatorURL(l2)
	for _, p := range []*PreBuild[*Redis]{r, next} {
		got, err := p.Get(e).Client.Get(t.Context(), redisutil.PRIORITIES_KEY).Result()
		if err != nil || got != want {
			t.Fatalf("priorities = %q, %v, want %q", got, err, want)
		}
	}
}
