// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"strings"

	"github.com/offchainlabs/nitro/arbnode"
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

// WithSeqCoordinator puts env.L2 and every FollowerSequences follower behind a
// sequencer coordinator on r's instance. Priorities follow build order, with
// env.L2 first. The build returns once env.L2 is chosen.
//
// Each member's MyUrl is a placeholder, because priorities are written before
// any node has an address. A standby's forward to the chosen sequencer fails
// at dial.
//
// The option registers r and any CoordinatorSwitchTo instance as pre-builds.
// -systest.follower-exec never adds an external follower to the test. Panics if
// r is nil, if it's applied twice, if the switch target is r, if the test also
// passes WithPreBuild for either instance, or if the test has no parent chain.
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
	e.NotNil(h.Consensus, "%s has no consensus node", h.name)
	e.NotNil(h.Consensus.SeqCoordinator, "%s has no sequencer coordinator; register the test with WithSeqCoordinator", h.name)
	e.Require(e.await(waitSpec{
		node: h.name,
		desc: "to become the chosen sequencer",
		check: func() (bool, string, error) {
			return h.Consensus.SeqCoordinator.CurrentlyChosen(), "", nil
		},
	}))
}

// coordinatorURL is the MyUrl of the node named name. A standby creates its
// forwarder once because the HTTP dial is lazy. The .invalid host never resolves.
func coordinatorURL(name string) string { return "http://" + name + ".invalid" }

// coordinatorMembers names the nodes behind the coordinator, in priority order.
func coordinatorMembers(spec Spec, ov overrides) []string {
	members := []string{"l2"}
	for _, fp := range followersFor(spec, ov.Followers) {
		if fp.spec.sequences {
			members = append(members, fp.name)
		}
	}
	return members
}

// writePriorities writes the members' priorities to every instance. Call it
// before any member starts.
func (c *coordinatorSpec) writePriorities(e *Env, members []string) {
	e.t.Helper()
	urls := make([]string, len(members))
	for i, m := range members {
		urls[i] = coordinatorURL(m)
	}
	for _, r := range c.instances() {
		e.Require(r.Get(e).Client.Set(e.Ctx, redisutil.PRIORITIES_KEY, strings.Join(urls, ","), 0).Err(), "writing coordinator priorities")
	}
}

// join configures cfg, the config of the node named name, as a member.
func (c *coordinatorSpec) join(e *Env, cfg *arbnode.Config, name string) {
	cfg.SeqCoordinator.Enable = true
	cfg.SeqCoordinator.RedisUrl = c.redis.Get(e).URL
	if c.switchTo != nil {
		cfg.SeqCoordinator.NewRedisUrl = c.switchTo.Get(e).URL
	}
	cfg.SeqCoordinator.MyUrl = coordinatorURL(name)
}

func (c *coordinatorSpec) instances() []*PreBuild[*Redis] {
	if c.switchTo == nil {
		return []*PreBuild[*Redis]{c.redis}
	}
	return []*PreBuild[*Redis]{c.redis, c.switchTo}
}
