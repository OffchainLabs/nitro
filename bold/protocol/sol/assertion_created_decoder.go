// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/protocol"
	"github.com/offchainlabs/nitro/solgen/go/mel0/rollup_transitiongen"
	mel0rollupgen "github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
)

var ErrUnknownAssertionCreatedTopic = errors.New("unknown AssertionCreated topic")

// An upgraded chain holds three AssertionCreated shapes, told apart by topic0.
// The v3_2_0 log carries the children's batch bound, inboxMaxCount. The
// transitional log, emitted for any child of a pre-MEL parent after the
// upgrade, embeds that parent's legacy config and names the children's target
// block beside it. The
// mel0 log names the target block throughout. The last two both fix a target
// for the children, so both tag the assertion mel0.
var (
	preMelAssertionCreatedTopic       = assertionCreatedTopic(rollupgen.RollupCoreMetaData)
	transitionalAssertionCreatedTopic = assertionCreatedTopic(rollup_transitiongen.IRollupCoreTransitionMetaData)
	mel0AssertionCreatedTopic         = assertionCreatedTopic(mel0rollupgen.RollupCoreMetaData)
)

// AssertionCreatedTopics lists the topic0 of every AssertionCreated shape, for
// an OR filter on the first topic.
func AssertionCreatedTopics() []common.Hash {
	return []common.Hash{preMelAssertionCreatedTopic, transitionalAssertionCreatedTopic, mel0AssertionCreatedTopic}
}

// DecodeAssertionCreated decodes an AssertionCreated log of any contract
// generation, tagging the assertion's Generation by the log's topic. It fills
// what the log carries: a v3_2_0 log yields InboxMaxCount, a mel0 one
// TargetParentChainBlockHash. CreationL1Block needs a chain read and is left
// to the caller.
func DecodeAssertionCreated(log types.Log) (*protocol.AssertionCreatedInfo, error) {
	if len(log.Topics) == 0 {
		return nil, ErrUnknownAssertionCreatedTopic
	}
	switch log.Topics[0] {
	case preMelAssertionCreatedTopic:
		return decodePreMelAssertionCreated(log)
	case transitionalAssertionCreatedTopic:
		return decodeTransitionalAssertionCreated(log)
	case mel0AssertionCreatedTopic:
		return decodeMel0AssertionCreated(log)
	default:
		return nil, fmt.Errorf("%w: %#x", ErrUnknownAssertionCreatedTopic, log.Topics[0])
	}
}

func decodePreMelAssertionCreated(log types.Log) (*protocol.AssertionCreatedInfo, error) {
	filterer, err := rollupgen.NewRollupCoreFilterer(common.Address{}, nil)
	if err != nil {
		return nil, err
	}
	ev, err := filterer.ParseAssertionCreated(log)
	if err != nil {
		return nil, err
	}
	return &protocol.AssertionCreatedInfo{
		ConfirmPeriodBlocks: ev.ConfirmPeriodBlocks,
		RequiredStake:       ev.RequiredStake,
		ParentAssertionHash: protocol.AssertionHash{Hash: ev.ParentAssertionHash},
		BeforeState:         ev.Assertion.BeforeState,
		AfterState:          ev.Assertion.AfterState,
		Generation:          protocol.ContractGenerationV3_2_0,
		InboxMaxCount:       ev.InboxMaxCount,
		AfterInboxBatchAcc:  ev.AfterInboxBatchAcc,
		AssertionHash:       protocol.AssertionHash{Hash: ev.AssertionHash},
		WasmModuleRoot:      ev.WasmModuleRoot,
		ChallengeManager:    ev.ChallengeManager,
		TransactionHash:     log.TxHash,
		CreationParentBlock: log.BlockNumber,
	}, nil
}

func decodeTransitionalAssertionCreated(log types.Log) (*protocol.AssertionCreatedInfo, error) {
	filterer, err := rollup_transitiongen.NewIRollupCoreTransitionFilterer(common.Address{}, nil)
	if err != nil {
		return nil, err
	}
	ev, err := filterer.ParseAssertionCreated(log)
	if err != nil {
		return nil, err
	}
	return &protocol.AssertionCreatedInfo{
		ConfirmPeriodBlocks:        ev.ConfirmPeriodBlocks,
		RequiredStake:              ev.RequiredStake,
		ParentAssertionHash:        protocol.AssertionHash{Hash: ev.ParentAssertionHash},
		BeforeState:                fromTransitionalState(ev.Assertion.BeforeState),
		AfterState:                 fromTransitionalState(ev.Assertion.AfterState),
		Generation:                 protocol.ContractGenerationMel0,
		TargetParentChainBlockHash: ev.TargetParentChainBlockHash,
		AfterInboxBatchAcc:         ev.AfterInboxBatchAcc,
		AssertionHash:              protocol.AssertionHash{Hash: ev.AssertionHash},
		WasmModuleRoot:             ev.WasmModuleRoot,
		ChallengeManager:           ev.ChallengeManager,
		TransactionHash:            log.TxHash,
		CreationParentBlock:        log.BlockNumber,
	}, nil
}

func decodeMel0AssertionCreated(log types.Log) (*protocol.AssertionCreatedInfo, error) {
	filterer, err := mel0rollupgen.NewRollupCoreFilterer(common.Address{}, nil)
	if err != nil {
		return nil, err
	}
	ev, err := filterer.ParseAssertionCreated(log)
	if err != nil {
		return nil, err
	}
	return &protocol.AssertionCreatedInfo{
		ConfirmPeriodBlocks:        ev.ConfirmPeriodBlocks,
		RequiredStake:              ev.RequiredStake,
		ParentAssertionHash:        protocol.AssertionHash{Hash: ev.ParentAssertionHash},
		BeforeState:                fromMel0State(ev.Assertion.BeforeState),
		AfterState:                 fromMel0State(ev.Assertion.AfterState),
		Generation:                 protocol.ContractGenerationMel0,
		TargetParentChainBlockHash: ev.TargetParentChainBlockHash,
		AfterInboxBatchAcc:         ev.AfterInboxBatchAcc,
		AssertionHash:              protocol.AssertionHash{Hash: ev.AssertionHash},
		WasmModuleRoot:             ev.WasmModuleRoot,
		ChallengeManager:           ev.ChallengeManager,
		TransactionHash:            log.TxHash,
		CreationParentBlock:        log.BlockNumber,
	}, nil
}

// Helpers

func assertionCreatedTopic(meta *bind.MetaData) common.Hash {
	parsed, err := meta.GetAbi()
	if err != nil {
		panic(err)
	}
	event, ok := parsed.Events["AssertionCreated"]
	if !ok {
		panic("ABI missing AssertionCreated event")
	}
	return event.ID
}

// The generations' AssertionState shapes are identical. The protocol keeps
// the v3_2_0 one, so these convert to it; toMel0AssertionState converts the
// other way.

func fromMel0State(s mel0rollupgen.AssertionState) rollupgen.AssertionState {
	return rollupgen.AssertionState{
		GlobalState:    rollupgen.GlobalState(s.GlobalState),
		MachineStatus:  s.MachineStatus,
		EndHistoryRoot: s.EndHistoryRoot,
	}
}

func fromTransitionalState(s rollup_transitiongen.AssertionState) rollupgen.AssertionState {
	return rollupgen.AssertionState{
		GlobalState:    rollupgen.GlobalState(s.GlobalState),
		MachineStatus:  s.MachineStatus,
		EndHistoryRoot: s.EndHistoryRoot,
	}
}
