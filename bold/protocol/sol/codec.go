// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/protocol"
	mel0challengeV2gen "github.com/offchainlabs/nitro/solgen/go/mel0/challengeV2gen"
	mel0rollupgen "github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/challengeV2gen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
)

var (
	ErrInboxMaxCountMissing  = errors.New("inbox max count missing")
	ErrInboxMaxCountOverflow = errors.New("inbox max count does not fit in a uint64")
)

// rollupCodec encodes the rollup writes whose ABI differs between contract
// generations. These writes carry the parent assertion's config, whose type
// differs per generation. A codec takes the config from the parent's creation
// info and rejects a parent of another generation.
type rollupCodec interface {
	// stakeOnNewAssertion creates a child of parent that ends at afterState.
	stakeOnNewAssertion(opts *bind.TransactOpts, parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState, expected common.Hash) (*types.Transaction, error)
	// newStakeOnNewAssertion places a new stake of amount, then does what
	// stakeOnNewAssertion does.
	newStakeOnNewAssertion(opts *bind.TransactOpts, amount *big.Int, parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState, expected common.Hash, withdrawal common.Address) (*types.Transaction, error)
	// confirmAssertion confirms assertion, a child of parent.
	confirmAssertion(opts *bind.TransactOpts, assertion, parent *protocol.AssertionCreatedInfo, winningEdge common.Hash) (*types.Transaction, error)
}

// challengeCodec encodes the challenge manager write whose ABI differs between
// contract generations.
type challengeCodec interface {
	// confirmEdgeByOneStepProof confirms edge with a one-step proof. The edge
	// disputes a child of parent.
	confirmEdgeByOneStepProof(opts *bind.TransactOpts, edgeId common.Hash, data protocol.OneStepData, parent *protocol.AssertionCreatedInfo, beforeHistoryInclusionProof, afterHistoryInclusionProof []common.Hash) (*types.Transaction, error)
}

func newRollupCodec(gen protocol.ContractGeneration, rollup common.Address, backend bind.ContractTransactor) (rollupCodec, error) {
	switch gen {
	case protocol.ContractGenerationV3_2_0:
		userLogic, err := rollupgen.NewRollupUserLogicTransactor(rollup, backend)
		if err != nil {
			return nil, err
		}
		return &rollupCodecV3_2_0{userLogic: userLogic}, nil
	case protocol.ContractGenerationMel0:
		userLogic, err := mel0rollupgen.NewRollupUserLogicTransactor(rollup, backend)
		if err != nil {
			return nil, err
		}
		return &rollupCodecMel0{userLogic: userLogic}, nil
	default:
		return nil, fmt.Errorf("%w: %s", protocol.ErrUnsupportedContractGeneration, gen)
	}
}

func newChallengeCodec(gen protocol.ContractGeneration, manager common.Address, backend bind.ContractTransactor) (challengeCodec, error) {
	switch gen {
	case protocol.ContractGenerationV3_2_0:
		writer, err := challengeV2gen.NewEdgeChallengeManagerTransactor(manager, backend)
		if err != nil {
			return nil, err
		}
		return &challengeCodecV3_2_0{writer: writer}, nil
	case protocol.ContractGenerationMel0:
		writer, err := mel0challengeV2gen.NewEdgeChallengeManagerTransactor(manager, backend)
		if err != nil {
			return nil, err
		}
		return &challengeCodecMel0{writer: writer}, nil
	default:
		return nil, fmt.Errorf("%w: %s", protocol.ErrUnsupportedContractGeneration, gen)
	}
}

// The v3_2_0 codec. The parent's config has nextInboxPosition.

type rollupCodecV3_2_0 struct {
	userLogic *rollupgen.RollupUserLogicTransactor
}

func (c *rollupCodecV3_2_0) stakeOnNewAssertion(opts *bind.TransactOpts, parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState, expected common.Hash) (*types.Transaction, error) {
	inputs, err := v3_2_0AssertionInputs(parent, afterState)
	if err != nil {
		return nil, err
	}
	return c.userLogic.StakeOnNewAssertion(opts, inputs, expected)
}

func (c *rollupCodecV3_2_0) newStakeOnNewAssertion(opts *bind.TransactOpts, amount *big.Int, parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState, expected common.Hash, withdrawal common.Address) (*types.Transaction, error) {
	inputs, err := v3_2_0AssertionInputs(parent, afterState)
	if err != nil {
		return nil, err
	}
	return c.userLogic.NewStakeOnNewAssertion50f32f68(opts, amount, inputs, expected, withdrawal)
}

func (c *rollupCodecV3_2_0) confirmAssertion(opts *bind.TransactOpts, assertion, parent *protocol.AssertionCreatedInfo, winningEdge common.Hash) (*types.Transaction, error) {
	prevConfig, err := v3_2_0Config(parent)
	if err != nil {
		return nil, err
	}
	return c.userLogic.ConfirmAssertion(opts, assertion.AssertionHash.Hash, parent.AssertionHash.Hash, assertion.AfterState, winningEdge, prevConfig, assertion.AfterInboxBatchAcc)
}

type challengeCodecV3_2_0 struct {
	writer *challengeV2gen.EdgeChallengeManagerTransactor
}

func (c *challengeCodecV3_2_0) confirmEdgeByOneStepProof(opts *bind.TransactOpts, edgeId common.Hash, data protocol.OneStepData, parent *protocol.AssertionCreatedInfo, beforeHistoryInclusionProof, afterHistoryInclusionProof []common.Hash) (*types.Transaction, error) {
	prevConfig, err := v3_2_0Config(parent)
	if err != nil {
		return nil, err
	}
	return c.writer.ConfirmEdgeByOneStepProof(
		opts,
		edgeId,
		challengeV2gen.OneStepData{BeforeHash: data.BeforeHash, Proof: data.Proof},
		challengeV2gen.ConfigData(prevConfig),
		toBytes32s(beforeHistoryInclusionProof),
		toBytes32s(afterHistoryInclusionProof),
	)
}

// The mel0 codec. The parent's config has targetParentChainBlockHash. Every
// write here encodes the config, so this codec shares no method with the
// v3_2_0 codec.

type rollupCodecMel0 struct {
	userLogic *mel0rollupgen.RollupUserLogicTransactor
}

func (c *rollupCodecMel0) stakeOnNewAssertion(opts *bind.TransactOpts, parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState, expected common.Hash) (*types.Transaction, error) {
	inputs, err := mel0AssertionInputs(parent, afterState)
	if err != nil {
		return nil, err
	}
	return c.userLogic.StakeOnNewAssertion(opts, inputs, expected)
}

func (c *rollupCodecMel0) newStakeOnNewAssertion(opts *bind.TransactOpts, amount *big.Int, parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState, expected common.Hash, withdrawal common.Address) (*types.Transaction, error) {
	inputs, err := mel0AssertionInputs(parent, afterState)
	if err != nil {
		return nil, err
	}
	return c.userLogic.NewStakeOnNewAssertion1b9d31cb(opts, amount, inputs, expected, withdrawal)
}

func (c *rollupCodecMel0) confirmAssertion(opts *bind.TransactOpts, assertion, parent *protocol.AssertionCreatedInfo, winningEdge common.Hash) (*types.Transaction, error) {
	prevConfig, err := mel0Config(parent)
	if err != nil {
		return nil, err
	}
	return c.userLogic.ConfirmAssertion(opts, assertion.AssertionHash.Hash, parent.AssertionHash.Hash, toMel0AssertionState(assertion.AfterState), winningEdge, prevConfig, assertion.AfterInboxBatchAcc)
}

type challengeCodecMel0 struct {
	writer *mel0challengeV2gen.EdgeChallengeManagerTransactor
}

func (c *challengeCodecMel0) confirmEdgeByOneStepProof(opts *bind.TransactOpts, edgeId common.Hash, data protocol.OneStepData, parent *protocol.AssertionCreatedInfo, beforeHistoryInclusionProof, afterHistoryInclusionProof []common.Hash) (*types.Transaction, error) {
	prevConfig, err := mel0Config(parent)
	if err != nil {
		return nil, err
	}
	return c.writer.ConfirmEdgeByOneStepProof(
		opts,
		edgeId,
		mel0challengeV2gen.OneStepData{BeforeHash: data.BeforeHash, Proof: data.Proof},
		mel0challengeV2gen.ConfigData(prevConfig),
		toBytes32s(beforeHistoryInclusionProof),
		toBytes32s(afterHistoryInclusionProof),
	)
}

// Helpers

func v3_2_0Config(parent *protocol.AssertionCreatedInfo) (rollupgen.ConfigData, error) {
	if parent.Generation != protocol.ContractGenerationV3_2_0 {
		return rollupgen.ConfigData{}, fmt.Errorf("%w: %s parent %#x given to %s bindings", protocol.ErrUnsupportedContractGeneration, parent.Generation, parent.AssertionHash.Hash, protocol.ContractGenerationV3_2_0)
	}
	if parent.InboxMaxCount == nil {
		return rollupgen.ConfigData{}, fmt.Errorf("%w: parent %#x", ErrInboxMaxCountMissing, parent.AssertionHash.Hash)
	}
	if !parent.InboxMaxCount.IsUint64() {
		return rollupgen.ConfigData{}, fmt.Errorf("%w: parent %#x has %v", ErrInboxMaxCountOverflow, parent.AssertionHash.Hash, parent.InboxMaxCount)
	}
	return rollupgen.ConfigData{
		WasmModuleRoot:      parent.WasmModuleRoot,
		RequiredStake:       parent.RequiredStake,
		ChallengeManager:    parent.ChallengeManager,
		ConfirmPeriodBlocks: parent.ConfirmPeriodBlocks,
		NextInboxPosition:   parent.InboxMaxCount.Uint64(),
	}, nil
}

func v3_2_0AssertionInputs(parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState) (rollupgen.AssertionInputs, error) {
	prevConfig, err := v3_2_0Config(parent)
	if err != nil {
		return rollupgen.AssertionInputs{}, err
	}
	return rollupgen.AssertionInputs{
		BeforeStateData: rollupgen.BeforeStateData{
			PrevPrevAssertionHash: parent.ParentAssertionHash.Hash,
			SequencerBatchAcc:     parent.AfterInboxBatchAcc,
			ConfigData:            prevConfig,
		},
		BeforeState: parent.AfterState,
		AfterState:  afterState.AsSolidityStruct(),
	}, nil
}

// toMel0AssertionState copies a v3_2_0 AssertionState into the mel0
// AssertionState type. The two types have the same fields.
func toMel0AssertionState(s rollupgen.AssertionState) mel0rollupgen.AssertionState {
	return mel0rollupgen.AssertionState{
		GlobalState:    mel0rollupgen.GlobalState(s.GlobalState),
		MachineStatus:  s.MachineStatus,
		EndHistoryRoot: s.EndHistoryRoot,
	}
}

func mel0Config(parent *protocol.AssertionCreatedInfo) (mel0rollupgen.ConfigData, error) {
	if parent.Generation != protocol.ContractGenerationMel0 {
		return mel0rollupgen.ConfigData{}, fmt.Errorf("%w: %s parent %#x given to %s bindings", protocol.ErrUnsupportedContractGeneration, parent.Generation, parent.AssertionHash.Hash, protocol.ContractGenerationMel0)
	}
	return mel0rollupgen.ConfigData{
		WasmModuleRoot:             parent.WasmModuleRoot,
		RequiredStake:              parent.RequiredStake,
		ChallengeManager:           parent.ChallengeManager,
		ConfirmPeriodBlocks:        parent.ConfirmPeriodBlocks,
		TargetParentChainBlockHash: parent.TargetParentChainBlockHash,
	}, nil
}

func mel0AssertionInputs(parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState) (mel0rollupgen.AssertionInputs, error) {
	prevConfig, err := mel0Config(parent)
	if err != nil {
		return mel0rollupgen.AssertionInputs{}, err
	}
	return mel0rollupgen.AssertionInputs{
		BeforeStateData: mel0rollupgen.BeforeStateData{
			PrevPrevAssertionHash: parent.ParentAssertionHash.Hash,
			SequencerBatchAcc:     parent.AfterInboxBatchAcc,
			ConfigData:            prevConfig,
		},
		BeforeState: toMel0AssertionState(parent.AfterState),
		AfterState:  toMel0AssertionState(afterState.AsSolidityStruct()),
	}, nil
}

func toBytes32s(hashes []common.Hash) [][32]byte {
	out := make([][32]byte, len(hashes))
	for i, h := range hashes {
		out[i] = h
	}
	return out
}
