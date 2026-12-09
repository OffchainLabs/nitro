// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package bold

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/protocol"
	"github.com/offchainlabs/nitro/bold/protocol/sol"
	mel0rollupgen "github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/util/testhelpers/fakecontract"
)

func TestReadBoldAssertionCreationInfo_DecodesPreMelLog(t *testing.T) {
	ctx := context.Background()
	assertionHash := common.HexToHash("0xa1")
	const creationBlock = 100
	inboxMaxCount := big.NewInt(7)
	assertion := rollupgen.AssertionInputs{
		BeforeStateData: rollupgen.BeforeStateData{ConfigData: rollupgen.ConfigData{RequiredStake: big.NewInt(1)}},
	}
	backend := newFakeRollupBackend(t, assertionCreatedLog(t, rollupgen.RollupCoreMetaData, assertionHash, creationBlock, assertion, inboxMaxCount))
	backend.answer(rollupgen.RollupUserLogicMetaData, "getAssertionCreationBlockForLogLookup", big.NewInt(creationBlock))
	rollup, err := rollupgen.NewRollupUserLogic(fakeRollupAddr, backend)
	require.NoError(t, err)

	got, err := ReadBoldAssertionCreationInfo(ctx, rollup, backend, fakeRollupAddr, assertionHash)
	require.NoError(t, err)
	require.Equal(t, protocol.ContractGenerationV3_2_0, got.Generation)
	require.Equal(t, inboxMaxCount, got.InboxMaxCount)
	require.Equal(t, common.Hash{}, got.TargetParentChainBlockHash)
	require.Equal(t, protocol.AssertionHash{Hash: assertionHash}, got.AssertionHash)
	require.Equal(t, uint64(creationBlock), got.CreationParentBlock)
	require.Equal(t, uint64(creationBlock), got.CreationL1Block)
	require.Equal(t, [][]common.Hash{sol.AssertionCreatedTopics(), {assertionHash}}, backend.query.Topics)
	require.Equal(t, []common.Address{fakeRollupAddr}, backend.query.Addresses)
}

func TestReadBoldAssertionCreationInfo_DecodesMel0Log(t *testing.T) {
	ctx := context.Background()
	assertionHash := common.HexToHash("0xa1")
	target := common.HexToHash("0x7a")
	const creationBlock = 100
	assertion := mel0rollupgen.AssertionInputs{
		BeforeStateData: mel0rollupgen.BeforeStateData{ConfigData: mel0rollupgen.ConfigData{RequiredStake: big.NewInt(1)}},
	}
	backend := newFakeRollupBackend(t, assertionCreatedLog(t, mel0rollupgen.RollupCoreMetaData, assertionHash, creationBlock, assertion, target))
	backend.answer(rollupgen.RollupUserLogicMetaData, "getAssertionCreationBlockForLogLookup", big.NewInt(creationBlock))
	rollup, err := rollupgen.NewRollupUserLogic(fakeRollupAddr, backend)
	require.NoError(t, err)

	got, err := ReadBoldAssertionCreationInfo(ctx, rollup, backend, fakeRollupAddr, assertionHash)
	require.NoError(t, err)
	require.Equal(t, protocol.ContractGenerationMel0, got.Generation)
	require.Equal(t, target, got.TargetParentChainBlockHash)
	require.Nil(t, got.InboxMaxCount)
	require.Equal(t, [][]common.Hash{sol.AssertionCreatedTopics(), {assertionHash}}, backend.query.Topics)
}

// assertionCreatedLog builds an AssertionCreated log in meta's ABI. The third
// non-indexed argument is inboxMaxCount in v3_2_0 and
// targetParentChainBlockHash in mel0.
func assertionCreatedLog(t *testing.T, meta *bind.MetaData, assertionHash common.Hash, block uint64, assertion any, inboxMaxCountOrTarget any) types.Log {
	t.Helper()
	parsed, err := meta.GetAbi()
	require.NoError(t, err)
	event := parsed.Events["AssertionCreated"]
	data, err := event.Inputs.NonIndexed().Pack(
		assertion,
		common.HexToHash("0xacc"),
		inboxMaxCountOrTarget,
		common.HexToHash("0xee"),
		big.NewInt(1_000),
		common.HexToAddress("0xc1"),
		uint64(20),
	)
	require.NoError(t, err)
	return types.Log{
		Topics:      []common.Hash{event.ID, assertionHash, common.HexToHash("0xa0")},
		Data:        data,
		BlockNumber: block,
	}
}

var fakeRollupAddr = common.HexToAddress("0x1234")

// fakeRollupBackend answers contract calls to fakeRollupAddr from the answers
// it is given, returns its logs for any filter query and records the query, and
// answers HeaderByNumber with a header of the requested number. Every other
// backend method panics.
type fakeRollupBackend struct {
	bind.ContractBackend
	t      *testing.T
	caller *fakecontract.Caller
	logs   []types.Log
	query  ethereum.FilterQuery
}

func newFakeRollupBackend(t *testing.T, logs ...types.Log) *fakeRollupBackend {
	return &fakeRollupBackend{
		t:      t,
		caller: fakecontract.NewCaller(t),
		logs:   logs,
	}
}

func (b *fakeRollupBackend) answer(meta *bind.MetaData, method string, outputs ...any) {
	b.t.Helper()
	b.caller.Answer(fakeRollupAddr, meta, method, outputs...)
}

func (b *fakeRollupBackend) CallContract(ctx context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return b.caller.CallContract(ctx, call, blockNumber)
}

func (b *fakeRollupBackend) FilterLogs(_ context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	b.query = query
	return b.logs, nil
}

func (b *fakeRollupBackend) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	return &types.Header{Number: number}, nil
}
