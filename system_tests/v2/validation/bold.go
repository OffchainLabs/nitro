// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package validation

import (
	"bytes"
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/dataposter/storage"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbstate"
	"github.com/offchainlabs/nitro/bold/api/db"
	"github.com/offchainlabs/nitro/bold/challenge"
	modes "github.com/offchainlabs/nitro/bold/challenge/types"
	"github.com/offchainlabs/nitro/bold/protocol/sol"
	"github.com/offchainlabs/nitro/bold/state"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/challengeV2gen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/staker/bold"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/validator/server_arb"
)

// postBoldBatch posts a batch of transfers from Owner to Destination, built by
// hand so two inboxes can hold batches that differ in one message.
// The message at divergeAt sends one wei more than its index.
func postBoldBatch(env *systest.Env, inbox common.Address, messages, divergeAt int) {
	var batch bytes.Buffer
	for i := range messages {
		value := int64(i)
		if i == divergeAt {
			value++
		}
		tx, err := env.L2.Info.PrepareTx("Owner", "Destination", 1_000_000, big.NewInt(value), nil).MarshalBinary()
		env.Require(err)
		segment := append([]byte{arbstate.BatchSegmentKindL2Message, arbos.L2MessageKind_SignedTx}, tx...)
		env.Require(rlp.Encode(&batch, segment))
	}
	compressed, err := arbcompress.CompressWell(batch.Bytes())
	env.Require(err)
	seqInbox, err := bridgegen.NewSequencerInbox(inbox, env.L1.Client)
	env.Require(err)
	opts := env.L1.TransactOpts("Sequencer")
	env.L1.Succeeds(seqInbox.AddSequencerL2BatchFromOrigin8f111f3c(&opts, math.MaxBig256,
		append([]byte{daprovider.BrotliMessageHeaderByte}, compressed...), big.NewInt(1), common.Address{}, common.Big0, common.Big0))
}

// startChallengeStack runs a BOLD challenge stack for h's chain that stakes on
// rollup, which needn't be h's own, from a new parent-chain account named name.
func startChallengeStack(env *systest.Env, h *systest.L2Handle, name string, rollup common.Address) {
	env.L1.Info.GenerateAccount(name)
	env.L1.TransferBalance("Faucet", name, new(big.Int).Mul(big.NewInt(100), big.NewInt(params.Ether)))
	n := h.Consensus()
	opts := env.L1.TransactOpts(name)
	dp, err := arbnode.StakerDataposter(env.Ctx, rawdb.NewTable(n.ConsensusDB, storage.StakerPrefix), n.L1Reader, &opts,
		staticNodeConfig{h.Config().Node}, n.SyncMonitor, parent.NewParentChain(env.Ctx, env.L1.ChainID(), n.L1Reader))
	env.Require(err)
	chain, err := sol.NewAssertionChain(env.Ctx, rollup, challengeManager(env, rollup), dp.Auth(), env.L1.Client,
		bold.NewDataPosterTransactor(dp), sol.WithRpcHeadBlockNumber(rpc.LatestBlockNumber))
	env.Require(err)

	lzh := chain.SpecChallengeManager().LayerZeroHeights()
	heights := []state.Height{state.Height(lzh.BlockChallengeHeight)}
	for range chain.SpecChallengeManager().NumBigSteps() {
		heights = append(heights, state.Height(lzh.BigStepChallengeHeight))
	}
	heights = append(heights, state.Height(lzh.SmallStepChallengeHeight))

	cache := env.TempDir()
	pcds := n.GetParentChainDataSource()
	provider, err := bold.NewBOLDStateProvider(n.BlockValidator, n.StatelessBlockValidator, heights[0],
		&bold.StateProviderConfig{ValidatorName: name, MachineLeavesCachePath: cache}, cache, pcds, n.TxStreamer, pcds, nil)
	env.Require(err)
	commitments := state.NewHistoryCommitmentProvider(provider, provider, provider, heights, provider, containers.None[db.Database]())
	stack, err := challenge.NewChallengeStack(chain, commitments,
		challenge.StackWithName(name),
		challenge.StackWithMode(modes.MakeMode),
		challenge.StackWithPostingInterval(3*time.Second),
		challenge.StackWithPollingInterval(time.Second),
		challenge.StackWithMinimumGapToParentAssertion(0),
		challenge.StackWithAverageBlockCreationTime(time.Second),
	)
	env.Require(err)
	stack.Start(env.Ctx)
	env.Cleanup(stack.StopAndWait)
}

// waitForOneStepProofWin waits until asserter confirms an edge on rollup's
// challenge manager by one-step proof, which only the honest party can do.
func waitForOneStepProofWin(env *systest.Env, rollup common.Address, asserter string) {
	chalManager := challengeManager(env, rollup)
	filterer, err := challengeV2gen.NewEdgeChallengeManagerFilterer(chalManager, env.L1.Client)
	env.Require(err)
	winner := env.L1.Info.GetAddress(asserter)
	next := env.L1.BlockNumber()
	// The wait reads receipts because eth_getLogs fails while the parent chain's
	// log index trails its head.
	env.WaitForL1State(asserter+" wins a one-step proof", func() bool {
		for head := env.L1.BlockNumber(); next <= head; next++ {
			receipts, err := env.L1.Client.BlockReceipts(env.Ctx, rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(arbmath.SaturatingCast[int64](next))))
			env.Require(err)
			for _, receipt := range receipts {
				for _, l := range receipt.Logs {
					if l.Address != chalManager {
						continue
					}
					if _, err := filterer.ParseEdgeConfirmedByOneStepProof(*l); err != nil {
						continue
					}
					tx, _, err := env.L1.Client.TransactionByHash(env.Ctx, receipt.TxHash)
					env.Require(err)
					sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
					env.Require(err)
					if sender == winner {
						return true
					}
				}
			}
		}
		return false
	})
}

func challengeManager(env *systest.Env, rollup common.Address) common.Address {
	userLogic, err := rollupgen.NewRollupUserLogic(rollup, env.L1.Client)
	env.Require(err)
	chalManager, err := userLogic.ChallengeManager(env.L1.CallOpts())
	env.Require(err)
	return chalManager
}

// staticNodeConfig is the config fetcher a staker data poster reads.
type staticNodeConfig struct{ cfg *arbnode.Config }

func (c staticNodeConfig) Get() *arbnode.Config { return c.cfg }
func (staticNodeConfig) Start(context.Context)  {}
func (staticNodeConfig) StopAndWait()           {}
func (staticNodeConfig) Started() bool          { return true }

// incorrectIntermediateMachine reports a wrong hash while running from
// incorrectStep on, and the right final hash and global state once finished.
type incorrectIntermediateMachine struct {
	server_arb.MachineInterface
	incorrectStep uint64
}

func (m *incorrectIntermediateMachine) CloneMachineInterface() server_arb.MachineInterface {
	return &incorrectIntermediateMachine{MachineInterface: m.MachineInterface.CloneMachineInterface(), incorrectStep: m.incorrectStep}
}

func (m *incorrectIntermediateMachine) Hash() common.Hash {
	h := m.MachineInterface.Hash()
	if m.GetStepCount() >= m.incorrectStep && m.IsRunning() {
		h[0] ^= 0xFF
	}
	return h
}
