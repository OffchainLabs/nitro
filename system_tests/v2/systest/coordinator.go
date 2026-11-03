// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/offchainlabs/nitro/util/redisutil"
)

// coordinatorSpec is what WithSeqCoordinator declared for a test.
type coordinatorSpec struct {
	redis    *PreBuild[*Redis]
	switchTo *PreBuild[*Redis]
}

// CoordinatorOption configures WithSeqCoordinator.
type CoordinatorOption func(*coordinatorSpec)

// CoordinatorSwitchTo sets every member's NewRedisUrl to r's instance and
// writes the priorities there too. Writing redisutil.SWITCHED_REDIS to the
// chosen key of the first instance then moves the members over.
func CoordinatorSwitchTo(r *PreBuild[*Redis]) CoordinatorOption {
	return func(c *coordinatorSpec) { c.switchTo = r }
}

// WithSeqCoordinator puts env.L2 and every Sequences follower behind a
// sequencer coordinator on r's instance. Priorities follow build order, with
// env.L2 first, until env.SetCoordinatorPriorities replaces them. The build
// returns once env.L2 is chosen.
//
// Each member's MyUrl is its IPC socket, so a standby forwards transactions to
// the chosen sequencer.
//
// The option registers r and any CoordinatorSwitchTo instance as pre-builds.
// -systest.follower-exec never adds an external follower to the test. Panics if
// r is nil, if it's applied twice, if the switch target is r, or if the test
// also passes WithPreBuild for either instance.
func WithSeqCoordinator(r *PreBuild[*Redis], opts ...CoordinatorOption) TestOption {
	if r == nil {
		panic("systest: WithSeqCoordinator requires a non-nil Redis")
	}
	spec := &coordinatorSpec{redis: r}
	for _, o := range opts {
		o(spec)
	}
	// pointercheck rejects == between two pointer variables, but not between interfaces.
	if preBuilder(spec.switchTo) == preBuilder(r) {
		panic("systest: CoordinatorSwitchTo needs a different Redis from WithSeqCoordinator's")
	}
	return func(b *builder) {
		if b.coordinator != nil {
			panic("systest: WithSeqCoordinator applied twice")
		}
		b.coordinator = spec
		WithoutExternalFollower()(b)
		for _, p := range spec.instances() {
			WithPreBuild(p)(b)
		}
	}
}

// WaitForChosenSequencer waits until h holds the sequencer coordinator's
// lockout. Fails the scenario if h has no coordinator.
func (e *Env) WaitForChosenSequencer(h *L2Handle) {
	e.t.Helper()
	e.NotNil(h.consensus, "%s has no consensus node", h.name)
	e.NotNil(h.consensus.SeqCoordinator, "%s has no sequencer coordinator; register the test with WithSeqCoordinator", h.name)
	e.Require(e.await(waitSpec{
		node: h.name,
		desc: "to become the chosen sequencer",
		check: func() (bool, string, error) {
			return h.consensus.SeqCoordinator.CurrentlyChosen(), "", nil
		},
	}))
}

// coordinatorURL is the MyUrl of the node named name. It's an IPC socket
// because priorities name every member before any member has an HTTP port.
func (e *Env) coordinatorURL(name string) string {
	e.t.Helper()
	if e.coordinatorDir == "" {
		// Under t.TempDir, a long scenario name puts the socket path past macOS's 104-byte limit.
		dir, err := os.MkdirTemp("", "coord")
		e.Require(err, "creating the coordinator socket directory")
		e.t.Cleanup(func() { _ = os.RemoveAll(dir) })
		e.coordinatorDir = dir
	}
	return filepath.Join(e.coordinatorDir, name+".ipc")
}

// coordinatorMembers names the nodes behind the coordinator, in priority order.
func coordinatorMembers(ov overrides) []string {
	members := []string{"l2"}
	for _, fp := range followersFor(ov) {
		if fp.spec.sequences {
			members = append(members, fp.name)
		}
	}
	return members
}

// CoordinatorURL is h's URL in the sequencer coordinator's priorities, which
// a node outside the coordinator can dial. Fails the scenario if h isn't a member.
func (e *Env) CoordinatorURL(h *L2Handle) string {
	e.t.Helper()
	e.True(h.boot != nil && h.boot.nodeCfg.SeqCoordinator.Enable,
		"%s isn't behind the sequencer coordinator; give it Sequences and register the test with WithSeqCoordinator", h.name)
	return h.boot.nodeCfg.SeqCoordinator.MyUrl
}

// SetCoordinatorPriorities ranks hs highest first, in every Redis instance
// WithSeqCoordinator uses. Fails the scenario if any of hs isn't a member.
func (e *Env) SetCoordinatorPriorities(hs ...*L2Handle) {
	e.t.Helper()
	e.NotNil(e.coordinator, "the test has no sequencer coordinator; register it with WithSeqCoordinator")
	urls := make([]string, len(hs))
	for i, h := range hs {
		urls[i] = e.CoordinatorURL(h)
	}
	e.coordinator.setPriorities(e, urls)
}

// writePriorities writes the members' priorities to every instance. Call it
// before any member starts.
func (c *coordinatorSpec) writePriorities(e *Env, members []string) {
	e.t.Helper()
	e.coordinator = c
	urls := make([]string, len(members))
	for i, m := range members {
		urls[i] = e.coordinatorURL(m)
	}
	c.setPriorities(e, urls)
}

func (c *coordinatorSpec) setPriorities(e *Env, urls []string) {
	e.t.Helper()
	for _, r := range c.instances() {
		e.Require(r.Get(e).Client.Set(e.Ctx, redisutil.PRIORITIES_KEY, strings.Join(urls, ","), 0).Err(), "writing coordinator priorities")
	}
}

// join configures cfg, the config of the node named name, as a member.
func (c *coordinatorSpec) join(e *Env, cfg *NodeConfig, name string) {
	sc := &cfg.Node.SeqCoordinator
	sc.Enable = true
	sc.RedisUrl = c.redis.Get(e).URL
	if c.switchTo != nil {
		sc.NewRedisUrl = c.switchTo.Get(e).URL
	}
	sc.MyUrl = e.coordinatorURL(name)
	cfg.Stack.IPCPath = sc.MyUrl
}

func (c *coordinatorSpec) instances() []*PreBuild[*Redis] {
	if c.switchTo == nil {
		return []*PreBuild[*Redis]{c.redis}
	}
	return []*PreBuild[*Redis]{c.redis, c.switchTo}
}
