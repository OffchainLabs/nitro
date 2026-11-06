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

// A chain that upgrades to MEL0 emits three versions of the AssertionCreated
// event, which the decoder tells apart by topic0. Each version announces one
// assertion and carries the config that assertion stores for its child
// assertion. An assertion is itself judged by its parent's config: a challenge
// on it runs in the parent's challenge manager against the parent's wasm
// module root.
//
//   - The pre-MEL event carries a pre-MEL config, with inboxMaxCount, the
//     inbox position the child assertion must reach.
//   - The transitional event announces an assertion created after the upgrade
//     whose parent is a pre-MEL assertion. That assertion is judged by the
//     parent's pre-MEL config, which the event embeds. It stores a MEL0 config
//     for its child assertion, with targetParentChainBlockHash, the parent
//     chain block the child assertion must target.
//   - The MEL0 event carries a MEL0 config with targetParentChainBlockHash.
//
// The Generation tag says which type of config an assertion stores, because
// that type decides the ABI of the writes that create or confirm its child
// assertion (see rollupCodec). The transitional and MEL0 events both store a
// MEL0 config, so the decoder tags both assertions mel0.
var (
	preMelAssertionCreatedTopic       = assertionCreatedTopic(rollupgen.RollupCoreMetaData)
	transitionalAssertionCreatedTopic = assertionCreatedTopic(rollup_transitiongen.IRollupCoreTransitionMetaData)
	mel0AssertionCreatedTopic         = assertionCreatedTopic(mel0rollupgen.RollupCoreMetaData)
)

// AssertionCreatedTopics returns the topic0 of each version of the
// AssertionCreated event, for log filters.
func AssertionCreatedTopics() []common.Hash {
	return []common.Hash{preMelAssertionCreatedTopic, transitionalAssertionCreatedTopic, mel0AssertionCreatedTopic}
}

// DecodeAssertionCreated decodes an AssertionCreated log of any contract
// generation. It sets Generation from the log's topic0. A pre-MEL log sets
// InboxMaxCount; a transitional or MEL0 log sets TargetParentChainBlockHash.
// The caller sets CreationL1Block, which needs a chain read.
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

// The AssertionState types of all generations have the same fields. BoLD uses
// the v3_2_0 type, so these convert to it. toMel0AssertionState converts the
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
