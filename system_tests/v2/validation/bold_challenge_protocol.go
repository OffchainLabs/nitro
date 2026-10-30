// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package validation

import (
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/validator/server_arb"
	"github.com/offchainlabs/nitro/validator/valnode"
)

func init() {
	systest.Test(testRunChallengeProtocolBOLD, append(challengeOptions(nil),
		systest.Named("ChallengeProtocolBOLDReadInboxChallenge"))...)
	systest.Test(testRunChallengeProtocolBOLD, append(challengeOptions(wrongStepValnode),
		systest.Named("ChallengeProtocolBOLDStartStepChallenge"))...)
}

// evilRollup is the rollup whose inbox the evil party reads. The evil party
// still stakes on the honest rollup, where the challenge happens.
var evilRollup = systest.NewPreBuild(systest.DeployRollup)

// wrongStepValnode serves a machine whose hash is wrong from step 1 on. Step 0
// is the finished machine, because this wrapper runs after BOLD's own. A wrong
// hash there would break the evil party's inclusion proofs.
var wrongStepValnode = systest.NewPreBuild(func(s *systest.PreBuildEnv) *systest.Valnode {
	cfg := valnode.TestValidationConfig
	cfg.UseJit = false
	return systest.StartValnode(s, cfg, server_arb.WithWrapper(func(inner server_arb.MachineInterface) server_arb.MachineInterface {
		return &incorrectIntermediateMachine{MachineInterface: inner, incorrectStep: 1}
	}))
})

// challengeOptions declares an honest sequencer and an evil follower that
// validates on evilValnode when it's set.
func challengeOptions(evilValnode *systest.PreBuild[*systest.Valnode]) []systest.TestOption {
	evil := systest.Config(func(c *systest.NodeConfig, env *systest.Env) {
		rollup := evilRollup.Get(env)
		c.Rollup = &rollup
		if evilValnode != nil {
			c.Node.BlockValidator.ValidationServerConfigs[0].URL = evilValnode.Get(env).URL
		}
	})
	opts := []systest.TestOption{
		systest.WithCategory("challenge"),
		systest.SkipOnRace(),
		systest.WithTimeout(20 * time.Minute),
		systest.WithValidatorKind(systest.ValidatorArbitrator),
		systest.WithDBEngine(systest.DBEnginePebble),
		// Owner signs the hand-built batches from nonce 0.
		systest.WithoutChainOwner(),
		systest.WithPreBuild(evilRollup),
		// WaitForL1State mines fast enough that the default period could confirm an
		// assertion by time before its rival posts. No one-step proof would follow.
		systest.WithRollupConfigOverride(func(c *rollupgen.Config) { c.ConfirmPeriodBlocks = 1200 }),
		systest.WithSequencer(systest.Validates(), systest.Config(func(c *systest.NodeConfig, _ *systest.Env) {
			c.Node.BatchPoster.Enable = false
			// A delayed sequencer would add the batch posting reports as blocks no batch carries.
			c.Node.DelayedSequencer.Enable = false
		})),
		systest.WithFollower(systest.Validates(), evil),
	}
	if evilValnode != nil {
		opts = append(opts, systest.WithPreBuild(evilValnode))
	}
	return opts
}

func testRunChallengeProtocolBOLD(env *systest.Env) {
	honest, evil := env.L2, env.Follower()
	honestInbox, evilInbox := honest.Consensus.DeployInfo.SequencerInbox, evilRollup.Get(env).SequencerInbox
	env.L2.Info.GenerateAccount("Destination")
	owner := env.L2.Info.GetInfoWithPrivKey("Owner")
	env.Equal(honest.HeaderByNumber(common.Big0).Hash(), evil.HeaderByNumber(common.Big0).Hash(), "genesis block hash")

	postBoldBatch(env, honestInbox, 5, -1)
	owner.Nonce.Store(0)
	postBoldBatch(env, evilInbox, 5, -1)
	postBoldBatch(env, honestInbox, 10, -1)
	owner.Nonce.Store(5)
	postBoldBatch(env, evilInbox, 10, 5)

	env.WaitForL1State("both nodes read 15 messages", func() bool {
		return honest.BlockNumber() == 15 && evil.BlockNumber() == 15
	})
	env.True(honest.HeaderByNumber(nil).Hash() != evil.HeaderByNumber(nil).Hash(), "evil chain matches the honest chain")
	batches, err := honest.Consensus.InboxTracker.GetBatchCount()
	env.Require(err)
	validated := func(h *systest.L2Handle) bool {
		info, err := h.Consensus.BlockValidator.ReadLastValidatedInfo()
		return err == nil && info != nil && info.GlobalState.Batch >= batches-1
	}
	env.WaitForL1State("both nodes validate every batch", func() bool { return validated(honest) && validated(evil) })

	rollup := honest.Consensus.DeployInfo.Rollup
	startChallengeStack(env, honest, "honest", rollup)
	startChallengeStack(env, evil, "evil", rollup)
	waitForOneStepProofWin(env, rollup, "honest")
}
