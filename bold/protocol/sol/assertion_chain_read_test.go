// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/protocol"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
)

func TestAssertionChain_ReadAssertionCreationInfo_DecodesEveryGeneration(t *testing.T) {
	ctx := context.Background()
	f := newCreatedFixture()
	const createdAtL1Block = 77

	for _, tc := range []struct {
		name string
		log  types.Log
		gen  protocol.ContractGeneration
	}{
		{"pre-MEL log carries the bound", f.preMelLog(t), protocol.ContractGenerationV3_2_0},
		{"transitional log names a target, not a bound", f.transitionalLog(t), protocol.ContractGenerationMel0},
		{"mel0 log names a target, not a bound", f.mel0Log(t), protocol.ContractGenerationMel0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The fake backend answers only the two calls the read makes: the
			// block for the log lookup and the assertion node.
			backend := newFakeRollupBackend(tc.log)
			backend.answer(t, rollupgen.RollupUserLogicMetaData, "getAssertionCreationBlockForLogLookup", new(big.Int).SetUint64(f.block))
			backend.answer(t, rollupgen.RollupCoreMetaData, "getAssertion", rollupgen.AssertionNode{CreatedAtBlock: createdAtL1Block})
			chain := chainOver(t, backend)

			got, err := chain.ReadAssertionCreationInfo(ctx, protocol.AssertionHash{Hash: f.assertionHash})
			require.NoError(t, err)
			want := f.info(tc.gen)
			want.CreationL1Block = createdAtL1Block
			require.Equal(t, want, got)
			require.Equal(t, [][]common.Hash{AssertionCreatedTopics(), {f.assertionHash}}, backend.queries[0].Topics)
		})
	}
}

func TestAssertionChain_ReadAssertionCreationInfo_GenesisFiltersEveryTopic(t *testing.T) {
	ctx := context.Background()
	const deploymentBlock = 3
	f := newCreatedFixture()
	f.parentHash = common.Hash{}
	f.block = deploymentBlock
	backend := newFakeRollupBackend(f.preMelLog(t))
	backend.answer(t, rollupgen.RollupCoreMetaData, "rollupDeploymentBlock", big.NewInt(deploymentBlock))
	backend.answer(t, rollupgen.RollupCoreMetaData, "getAssertion", rollupgen.AssertionNode{CreatedAtBlock: deploymentBlock})
	chain := chainOver(t, backend)

	got, err := chain.ReadAssertionCreationInfo(ctx, protocol.AssertionHash{})
	require.NoError(t, err)
	require.Equal(t, protocol.ContractGenerationV3_2_0, got.Generation)
	require.Equal(t, f.inboxMaxCount, got.InboxMaxCount)
	require.Equal(t, protocol.AssertionHash{Hash: f.assertionHash}, got.AssertionHash)
	query := backend.queries[0]
	require.Equal(t, [][]common.Hash{AssertionCreatedTopics()}, query.Topics)
	require.Equal(t, big.NewInt(deploymentBlock), query.FromBlock)
	require.Equal(t, big.NewInt(deploymentBlock), query.ToBlock)
}

// chainOver returns an AssertionChain over the fake backend, built without
// the constructor's chain reads.
func chainOver(t *testing.T, backend *fakeRollupBackend) *AssertionChain {
	t.Helper()
	rollupAddr := common.HexToAddress("0x1234")
	core, err := rollupgen.NewRollupCore(rollupAddr, backend)
	require.NoError(t, err)
	userLogic, err := rollupgen.NewRollupUserLogic(rollupAddr, backend)
	require.NoError(t, err)
	return &AssertionChain{
		backend:    backend,
		rollup:     core,
		userLogic:  userLogic,
		rollupAddr: rollupAddr,
	}
}

// fakeRollupBackend answers contract calls by method selector, returns its
// logs for any filter query and records each query. Every other backend
// method panics.
type fakeRollupBackend struct {
	protocol.ChainBackend
	outputs map[[4]byte][]byte
	logs    []types.Log
	queries []ethereum.FilterQuery
}

func newFakeRollupBackend(logs ...types.Log) *fakeRollupBackend {
	return &fakeRollupBackend{
		outputs: make(map[[4]byte][]byte),
		logs:    logs,
	}
}

func (b *fakeRollupBackend) answer(t *testing.T, meta *bind.MetaData, method string, outputs ...any) {
	t.Helper()
	parsed, err := meta.GetAbi()
	require.NoError(t, err)
	m, ok := parsed.Methods[method]
	require.True(t, ok, method)
	packed, err := m.Outputs.Pack(outputs...)
	require.NoError(t, err)
	b.outputs[[4]byte(m.ID)] = packed
}

func (b *fakeRollupBackend) CallContract(_ context.Context, call ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	if len(call.Data) < 4 {
		return nil, fmt.Errorf("call without a selector")
	}
	out, ok := b.outputs[[4]byte(call.Data[:4])]
	if !ok {
		return nil, fmt.Errorf("unexpected call %#x", call.Data[:4])
	}
	return out, nil
}

func (b *fakeRollupBackend) FilterLogs(_ context.Context, query ethereum.FilterQuery) ([]types.Log, error) {
	b.queries = append(b.queries, query)
	return b.logs, nil
}
