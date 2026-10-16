// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package systest starts real Nitro nodes in-process and runs registered
// scenarios against them. A [Scenario] is a func(*Env) registered with [Test]
// from a suite package, which is any directory under system_tests/v2 other
// than systest. The README in system_tests/v2 covers running and adding tests.
//
// # Concepts
//
//   - A topology is the set of nodes a scenario gets. The default is one L2
//     sequencer with no parent chain.
//   - A matrix runs a test once per value of a setting. Each run is a cell,
//     named with a suffix such as /arbos40 or /path.
//   - Weight is how much of the machine a run takes, from 1 to 4. The runner
//     keeps the total weight of running tests under -systest.max-weight.
//   - A category is an opt-in group. A test outside the default category runs
//     only when -systest.categories names it.
//
// # Topologies
//
// A test picks at most one topology option, and weight follows from it:
//
//   - none: the L2 sequencer, weight 1
//   - [WithL1]: L1 and the L2 sequencer, weight 2
//   - [WithMultiNode]: L1, the L2 sequencer, and an L2 follower, weight 3
//   - [WithStakingValidation]: L1, the L2 sequencer, and an L2 follower that
//     validates and stakes, weight 4
//
// Any test that validates weighs 4, and no option sets weight directly.
//
// [WithL3] adds an L3 sequencer on the L2 to any topology but the default, and
// [WithL3Follower] an L3 follower. Each L3 node adds 1 to the weight, up to 4.
//
// The L1 is a separate process running the pinned upstream geth for the
// NITRO_TEST_L1_FORK preset in l1-forks.json.
//
// # Rules
//
// Test names are one namespace across all suite packages. A duplicate name
// panics when the registering package loads, and a name can't contain "/".
//
// Scenarios never call t.Parallel. The runner decides what runs in parallel,
// and a scenario uses [Env.Go] or [Env.Group] for concurrent work.
//
// Validation is opt-in, through [WithValidation] or [WithStakingValidation].
// It runs after the scenario returns and validates through the last block that
// holds a non-internal transaction.
// It uses JIT unless [WithValidator] or [MatrixValidator] picks another validator.
//
// [WithCategory] moves a test out of the default category. [Compose] combines
// options into one reusable preset:
//
//	var Challenge = systest.Compose(systest.WithCategory("challenge"), systest.WithL1())
package systest
