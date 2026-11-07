// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/protocol"
	"github.com/offchainlabs/nitro/solgen/go/mel0/rollup_transitiongen"
	mel0rollupgen "github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
)

var (
	// keccak256("AssertionCreated(bytes32,bytes32,((bytes32,bytes32,(bytes32,uint256,address,uint64,uint64)),((bytes32[2],uint64[2]),uint8,bytes32),((bytes32[2],uint64[2]),uint8,bytes32)),bytes32,uint256,bytes32,uint256,address,uint64)")
	preMelTopic = common.HexToHash("0x901c3aee23cf4478825462caaab375c606ab83516060388344f0650340753630")
	// keccak256("AssertionCreated(bytes32,bytes32,((bytes32,bytes32,(bytes32,uint256,address,uint64,uint64)),((bytes32[2],uint64[2]),uint8,bytes32),((bytes32[2],uint64[2]),uint8,bytes32)),bytes32,bytes32,bytes32,uint256,address,uint64)")
	transitionalTopic = common.HexToHash("0xb59d3830618879267e8336eefb56e7a24ea84e444d5472721e556ee7ec6729ec")
	// keccak256("AssertionCreated(bytes32,bytes32,((bytes32,bytes32,(bytes32,uint256,address,uint64,bytes32)),((bytes32[2],uint64[2]),uint8,bytes32),((bytes32[2],uint64[2]),uint8,bytes32)),bytes32,bytes32,bytes32,uint256,address,uint64)")
	mel0Topic = common.HexToHash("0x696f7b9b169d9a1fff13668d9a4797e1db36c4adbb654ae44068c489081ecf2d")
)

func TestAssertionCreatedTopics_ListsEveryGeneration(t *testing.T) {
	require.Equal(t, []common.Hash{preMelTopic, transitionalTopic, mel0Topic}, AssertionCreatedTopics())
	require.Equal(t, preMelTopic, assertionCreatedTopic(rollupgen.RollupCoreMetaData))
	require.Equal(t, transitionalTopic, assertionCreatedTopic(rollup_transitiongen.IRollupCoreTransitionMetaData))
	require.Equal(t, mel0Topic, assertionCreatedTopic(mel0rollupgen.RollupCoreMetaData))
}

func TestDecodeAssertionCreated_DecodesEveryGeneration(t *testing.T) {
	f := newCreatedFixture()
	for _, tc := range []struct {
		name string
		log  types.Log
		want *protocol.AssertionCreatedInfo
	}{
		{"pre-MEL", f.preMelLog(t), f.info(protocol.ContractGenerationV3_2_0)},
		{"transitional", f.transitionalLog(t), f.info(protocol.ContractGenerationMel0)},
		{"mel0", f.mel0Log(t), f.info(protocol.ContractGenerationMel0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeAssertionCreated(tc.log)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestDecodeAssertionCreated_RejectsUnknownTopic(t *testing.T) {
	_, err := DecodeAssertionCreated(types.Log{Topics: []common.Hash{common.HexToHash("0xdead")}})
	require.ErrorIs(t, err, ErrUnknownAssertionCreatedTopic)
	_, err = DecodeAssertionCreated(types.Log{})
	require.ErrorIs(t, err, ErrUnknownAssertionCreatedTopic)
}

// Fixtures

// createdFixture holds the values of one AssertionCreated event. It can build
// the event in each of the three versions.
type createdFixture struct {
	assertionHash, parentHash          common.Hash
	before, after                      rollupgen.AssertionState
	afterInboxBatchAcc, wasmModuleRoot common.Hash
	requiredStake                      *big.Int
	challengeManager                   common.Address
	confirmPeriodBlocks                uint64
	// A pre-MEL event has inboxMaxCount. Transitional and MEL0 events have target.
	inboxMaxCount *big.Int
	target        common.Hash
	block         uint64
	txHash        common.Hash
}

func newCreatedFixture() createdFixture {
	return createdFixture{
		assertionHash:       common.HexToHash("0xa1"),
		parentHash:          common.HexToHash("0xa0"),
		before:              stateAt(5, common.HexToHash("0xb5"), 1, common.HexToHash("0xe5")),
		after:               stateAt(9, common.HexToHash("0xb9"), 2, common.HexToHash("0xe9")),
		afterInboxBatchAcc:  common.HexToHash("0xacc"),
		wasmModuleRoot:      common.HexToHash("0xee"),
		requiredStake:       big.NewInt(1_000),
		challengeManager:    common.HexToAddress("0xc1"),
		confirmPeriodBlocks: 20,
		inboxMaxCount:       big.NewInt(7),
		target:              common.HexToHash("0x7a"),
		block:               100,
		txHash:              common.HexToHash("0x77"),
	}
}

// stateAt builds an assertion state in which every field depends on the
// arguments.
func stateAt(batch uint64, blockHash common.Hash, status uint8, endHistoryRoot common.Hash) rollupgen.AssertionState {
	return rollupgen.AssertionState{
		GlobalState: rollupgen.GlobalState{
			Bytes32Vals: [2][32]byte{blockHash, {byte(batch)}}, // #nosec G115
			U64Vals:     [2]uint64{batch, batch + 1},
		},
		MachineStatus:  status,
		EndHistoryRoot: endHistoryRoot,
	}
}

// info returns the creation info the fixture's event decodes to. The decoder
// does not set CreationL1Block, which needs a chain read.
func (f createdFixture) info(gen protocol.ContractGeneration) *protocol.AssertionCreatedInfo {
	info := &protocol.AssertionCreatedInfo{
		ConfirmPeriodBlocks: f.confirmPeriodBlocks,
		RequiredStake:       f.requiredStake,
		ParentAssertionHash: protocol.AssertionHash{Hash: f.parentHash},
		BeforeState:         f.before,
		AfterState:          f.after,
		Generation:          gen,
		AfterInboxBatchAcc:  f.afterInboxBatchAcc,
		AssertionHash:       protocol.AssertionHash{Hash: f.assertionHash},
		WasmModuleRoot:      f.wasmModuleRoot,
		ChallengeManager:    f.challengeManager,
		TransactionHash:     f.txHash,
		CreationParentBlock: f.block,
	}
	switch gen {
	case protocol.ContractGenerationV3_2_0:
		info.InboxMaxCount = f.inboxMaxCount
	case protocol.ContractGenerationMel0:
		info.TargetParentChainBlockHash = f.target
	}
	return info
}

// The three event builders fill only requiredStake in the embedded parent
// config. The decoder decodes that config but copies nothing from it.

func (f createdFixture) preMelLog(t *testing.T) types.Log {
	return f.log(t, rollupgen.RollupCoreMetaData,
		rollupgen.AssertionInputs{
			BeforeStateData: rollupgen.BeforeStateData{ConfigData: rollupgen.ConfigData{RequiredStake: big.NewInt(1)}},
			BeforeState:     f.before,
			AfterState:      f.after,
		},
		f.afterInboxBatchAcc, f.inboxMaxCount, f.wasmModuleRoot, f.requiredStake, f.challengeManager, f.confirmPeriodBlocks)
}

func (f createdFixture) transitionalLog(t *testing.T) types.Log {
	return f.log(t, rollup_transitiongen.IRollupCoreTransitionMetaData,
		rollup_transitiongen.LegacyAssertionInputs{
			BeforeStateData: rollup_transitiongen.LegacyBeforeStateData{ConfigData: rollup_transitiongen.LegacyConfigData{RequiredStake: big.NewInt(1)}},
			BeforeState:     transitionalAssertionState(f.before),
			AfterState:      transitionalAssertionState(f.after),
		},
		f.afterInboxBatchAcc, f.target, f.wasmModuleRoot, f.requiredStake, f.challengeManager, f.confirmPeriodBlocks)
}

func (f createdFixture) mel0Log(t *testing.T) types.Log {
	return f.log(t, mel0rollupgen.RollupCoreMetaData,
		mel0rollupgen.AssertionInputs{
			BeforeStateData: mel0rollupgen.BeforeStateData{ConfigData: mel0rollupgen.ConfigData{RequiredStake: big.NewInt(1)}},
			BeforeState:     toMel0AssertionState(f.before),
			AfterState:      toMel0AssertionState(f.after),
		},
		f.afterInboxBatchAcc, f.target, f.wasmModuleRoot, f.requiredStake, f.challengeManager, f.confirmPeriodBlocks)
}

// log builds the AssertionCreated log in meta's ABI. data holds the
// non-indexed arguments.
func (f createdFixture) log(t *testing.T, meta *bind.MetaData, data ...any) types.Log {
	t.Helper()
	parsed, err := meta.GetAbi()
	require.NoError(t, err)
	event := parsed.Events["AssertionCreated"]
	packed, err := event.Inputs.NonIndexed().Pack(data...)
	require.NoError(t, err)
	return types.Log{
		Topics:      []common.Hash{event.ID, f.assertionHash, f.parentHash},
		Data:        packed,
		BlockNumber: f.block,
		TxHash:      f.txHash,
	}
}

func transitionalAssertionState(s rollupgen.AssertionState) rollup_transitiongen.AssertionState {
	return rollup_transitiongen.AssertionState{
		GlobalState:    rollup_transitiongen.GlobalState(s.GlobalState),
		MachineStatus:  s.MachineStatus,
		EndHistoryRoot: s.EndHistoryRoot,
	}
}
