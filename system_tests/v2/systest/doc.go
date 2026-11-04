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
// # Nodes
//
// A test declares its nodes, and the topology and weight follow from them:
//
//   - the L2 sequencer alone, weight 1
//   - a parent chain, from [WithL1] or an option that provides one, weight 2
//   - an L2 follower from [WithFollower], weight 3, which reads the sequencer's
//     feed when the test has no parent chain
//
// Any test that validates or has more than one follower weighs 4, and no option
// sets weight directly. [WithSequencer] and [WithFollower] take node options
// such as [Validates] and [Config]. [WithNodeConfig] changes every node.
//
// [WithL3] adds an L3 sequencer whose parent chain is the L2. It requires an L1,
// from [WithL1] or an option that provides one. [WithL3Follower] adds an L3
// follower. Each L3 node adds 1 to the weight, up to 4.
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
// Validation is opt-in, through [Validates] or [Stakes] on a node.
// It runs after the scenario returns and validates through the last block that
// holds a non-internal transaction.
// It uses JIT unless [WithValidatorKind] or [MatrixValidatorKind] picks another validator.
// [ValidatesOnRequest] connects a node to the valnode without a block validator, for
// a scenario that validates chosen messages.
// [L2Handle.RecordBlockInputs] writes a block's validation inputs to a file when
// --recordBlockInputs.enable is set.
//
// [WithSetup] runs before the scenario. [WithCheck] runs after it passes,
// following the harness's own checks such as validation.
//
// [WithCategory] moves a test out of the default category. [Compose] combines
// options into one reusable preset:
//
//	var Challenge = systest.Compose(systest.WithCategory("challenge"), systest.WithL1())
package systest
