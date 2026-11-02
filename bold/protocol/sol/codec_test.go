// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"math/big"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/bold/protocol"
	mel0challengeV2gen "github.com/offchainlabs/nitro/solgen/go/mel0/challengeV2gen"
	mel0rollupgen "github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/challengeV2gen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
)

func TestNewRollupCodec_UnknownGeneration_ReturnsErrUnsupportedContractGeneration(t *testing.T) {
	_, err := newRollupCodec(protocol.ContractGeneration(99), common.Address{}, nil)
	require.ErrorIs(t, err, protocol.ErrUnsupportedContractGeneration)
	require.ErrorContains(t, err, "unknown(99)")
}

func TestNewChallengeCodec_UnknownGeneration_ReturnsErrUnsupportedContractGeneration(t *testing.T) {
	_, err := newChallengeCodec(protocol.ContractGeneration(99), common.Address{}, nil)
	require.ErrorIs(t, err, protocol.ErrUnsupportedContractGeneration)
	require.ErrorContains(t, err, "unknown(99)")
}

func TestRollupCodec_StakeOnNewAssertion_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newRollupCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)

			tx, err := codec.stakeOnNewAssertion(unsentTxOpts(), parentOf(gen.contract), protocol.ExecutionState{}, common.Hash{})
			require.NoError(t, err)
			require.Equal(t, methodID(t, gen.rollupAbi, "stakeOnNewAssertion", 2), tx.Data()[:4])

			args := unpackCallInputs(t, gen.rollupAbi, tx.Data())
			requireParentEndState(t, gen.contract, reflect.ValueOf(args[0]).FieldByName("BeforeStateData").FieldByName("ConfigData"))
		})
	}
}

func TestRollupCodec_NewStakeOnNewAssertion_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newRollupCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)

			tx, err := codec.newStakeOnNewAssertion(unsentTxOpts(), big.NewInt(1), parentOf(gen.contract), protocol.ExecutionState{}, common.Hash{}, common.Address{})
			require.NoError(t, err)
			require.Equal(t, methodID(t, gen.rollupAbi, "newStakeOnNewAssertion", 4), tx.Data()[:4])

			args := unpackCallInputs(t, gen.rollupAbi, tx.Data())
			requireParentEndState(t, gen.contract, reflect.ValueOf(args[1]).FieldByName("BeforeStateData").FieldByName("ConfigData"))
		})
	}
}

func TestRollupCodec_ConfirmAssertion_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newRollupCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)

			parent := parentOf(gen.contract)
			assertion := childOf(parent)
			tx, err := codec.confirmAssertion(unsentTxOpts(), assertion, parent, common.Hash{})
			require.NoError(t, err)
			require.Equal(t, methodID(t, gen.rollupAbi, "confirmAssertion", 6), tx.Data()[:4])

			args := unpackCallInputs(t, gen.rollupAbi, tx.Data())
			require.Equal(t, [32]byte(assertion.AssertionHash.Hash), args[0])
			require.Equal(t, [32]byte(parent.AssertionHash.Hash), args[1])
			requireParentEndState(t, gen.contract, reflect.ValueOf(args[4]))
		})
	}
}

func TestChallengeCodec_ConfirmEdgeByOneStepProof_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newChallengeCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)

			tx, err := codec.confirmEdgeByOneStepProof(unsentTxOpts(), common.Hash{}, protocol.OneStepData{}, parentOf(gen.contract), nil, nil)
			require.NoError(t, err)
			require.Equal(t, methodID(t, gen.challengeAbi, "confirmEdgeByOneStepProof", 5), tx.Data()[:4])

			args := unpackCallInputs(t, gen.challengeAbi, tx.Data())
			requireParentEndState(t, gen.contract, reflect.ValueOf(args[2]))
		})
	}
}

func TestRollupCodec_RejectsParentOfOtherGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newRollupCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)
			other := parentOf(otherGeneration(gen.contract))

			for _, c := range rollupCalls(codec, other) {
				t.Run(c.name, func(t *testing.T) {
					_, err := c.call()
					require.ErrorIs(t, err, protocol.ErrUnsupportedContractGeneration)
				})
			}
		})
	}
}

func TestChallengeCodec_RejectsParentOfOtherGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newChallengeCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)

			_, err = codec.confirmEdgeByOneStepProof(unsentTxOpts(), common.Hash{}, protocol.OneStepData{}, parentOf(otherGeneration(gen.contract)), nil, nil)
			require.ErrorIs(t, err, protocol.ErrUnsupportedContractGeneration)
		})
	}
}

func TestRollupCodecV3_2_0_RejectsInboxMaxCountOverflow(t *testing.T) {
	codec, err := newRollupCodec(protocol.ContractGenerationV3_2_0, common.Address{}, nil)
	require.NoError(t, err)
	parent := parentOf(protocol.ContractGenerationV3_2_0)
	parent.InboxMaxCount = new(big.Int).Lsh(big.NewInt(1), 64)

	for _, c := range rollupCalls(codec, parent) {
		t.Run(c.name, func(t *testing.T) {
			_, err := c.call()
			require.ErrorIs(t, err, ErrInboxMaxCountOverflow)
		})
	}
}

func TestAssertionChain_RollupCodecFor_SelectsByParentGeneration(t *testing.T) {
	chain := &AssertionChain{rollupCodecs: map[protocol.ContractGeneration]rollupCodec{
		protocol.ContractGenerationV3_2_0: &rollupCodecV3_2_0{},
		protocol.ContractGenerationMel0:   &rollupCodecMel0{},
	}}
	tests := []struct {
		name    string
		parent  protocol.ContractGeneration
		want    rollupCodec
		wantErr error
	}{
		{name: "v3_2_0 parent uses v3_2_0 bindings", parent: protocol.ContractGenerationV3_2_0, want: &rollupCodecV3_2_0{}},
		{name: "mel0 parent uses mel0 bindings", parent: protocol.ContractGenerationMel0, want: &rollupCodecMel0{}},
		{name: "unknown parent generation", parent: protocol.ContractGeneration(99), wantErr: protocol.ErrUnsupportedContractGeneration},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chain.rollupCodecFor(&protocol.AssertionCreatedInfo{Generation: tt.parent})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.IsType(t, tt.want, got)
		})
	}
}

func TestGenerations_SelectorsDiffer(t *testing.T) {
	gens := generations()
	require.Len(t, gens, 2)
	for _, method := range []struct {
		name      string
		numInputs int
		abiOf     func(generationFixture) func() (*abi.ABI, error)
	}{
		{name: "stakeOnNewAssertion", numInputs: 2, abiOf: func(g generationFixture) func() (*abi.ABI, error) { return g.rollupAbi }},
		{name: "newStakeOnNewAssertion", numInputs: 4, abiOf: func(g generationFixture) func() (*abi.ABI, error) { return g.rollupAbi }},
		{name: "confirmAssertion", numInputs: 6, abiOf: func(g generationFixture) func() (*abi.ABI, error) { return g.rollupAbi }},
		{name: "confirmEdgeByOneStepProof", numInputs: 5, abiOf: func(g generationFixture) func() (*abi.ABI, error) { return g.challengeAbi }},
	} {
		t.Run(method.name, func(t *testing.T) {
			require.NotEqual(t,
				methodID(t, method.abiOf(gens[0]), method.name, method.numInputs),
				methodID(t, method.abiOf(gens[1]), method.name, method.numInputs),
			)
		})
	}
}

// Fixtures

type generationFixture struct {
	contract     protocol.ContractGeneration
	rollupAbi    func() (*abi.ABI, error)
	challengeAbi func() (*abi.ABI, error)
}

func generations() []generationFixture {
	return []generationFixture{
		{
			contract:     protocol.ContractGenerationV3_2_0,
			rollupAbi:    rollupgen.RollupUserLogicMetaData.GetAbi,
			challengeAbi: challengeV2gen.EdgeChallengeManagerMetaData.GetAbi,
		},
		{
			contract:     protocol.ContractGenerationMel0,
			rollupAbi:    mel0rollupgen.RollupUserLogicMetaData.GetAbi,
			challengeAbi: mel0challengeV2gen.EdgeChallengeManagerMetaData.GetAbi,
		},
	}
}

func otherGeneration(gen protocol.ContractGeneration) protocol.ContractGeneration {
	if gen == protocol.ContractGenerationV3_2_0 {
		return protocol.ContractGenerationMel0
	}
	return protocol.ContractGenerationV3_2_0
}

// parentOf builds a parent creation info carrying the end-state field of gen.
func parentOf(gen protocol.ContractGeneration) *protocol.AssertionCreatedInfo {
	parent := &protocol.AssertionCreatedInfo{
		Generation:    gen,
		RequiredStake: big.NewInt(1),
		AssertionHash: protocol.AssertionHash{Hash: common.Hash{0x0a}},
	}
	switch gen {
	case protocol.ContractGenerationV3_2_0:
		parent.InboxMaxCount = big.NewInt(1)
	case protocol.ContractGenerationMel0:
		parent.TargetParentChainBlockHash = common.Hash{0x01}
	}
	return parent
}

func childOf(parent *protocol.AssertionCreatedInfo) *protocol.AssertionCreatedInfo {
	return &protocol.AssertionCreatedInfo{
		Generation:          parent.Generation,
		ParentAssertionHash: parent.AssertionHash,
		AssertionHash:       protocol.AssertionHash{Hash: common.Hash{0x0b}},
	}
}

type namedCall struct {
	name string
	call func() (*types.Transaction, error)
}

func rollupCalls(codec rollupCodec, parent *protocol.AssertionCreatedInfo) []namedCall {
	return []namedCall{
		{name: "stakeOnNewAssertion", call: func() (*types.Transaction, error) {
			return codec.stakeOnNewAssertion(unsentTxOpts(), parent, protocol.ExecutionState{}, common.Hash{})
		}},
		{name: "newStakeOnNewAssertion", call: func() (*types.Transaction, error) {
			return codec.newStakeOnNewAssertion(unsentTxOpts(), big.NewInt(1), parent, protocol.ExecutionState{}, common.Hash{}, common.Address{})
		}},
		{name: "confirmAssertion", call: func() (*types.Transaction, error) {
			return codec.confirmAssertion(unsentTxOpts(), childOf(parent), parent, common.Hash{})
		}},
	}
}

// unsentTxOpts builds a transaction locally, with no backend calls.
func unsentTxOpts() *bind.TransactOpts {
	return &bind.TransactOpts{
		Nonce:    big.NewInt(0),
		GasPrice: big.NewInt(1),
		GasLimit: 1_000_000,
		NoSend:   true,
		Signer: func(_ common.Address, tx *types.Transaction) (*types.Transaction, error) {
			return tx, nil
		},
	}
}

// methodID finds a method by raw name and input count, which tells overloads apart.
func methodID(t *testing.T, getAbi func() (*abi.ABI, error), rawName string, numInputs int) []byte {
	t.Helper()
	parsed, err := getAbi()
	require.NoError(t, err)
	for _, method := range parsed.Methods {
		if method.RawName == rawName && len(method.Inputs) == numInputs {
			return method.ID
		}
	}
	t.Fatalf("no method %s with %d inputs", rawName, numInputs)
	return nil
}

// unpackCallInputs decodes the arguments of calldata against the method its selector names.
func unpackCallInputs(t *testing.T, getAbi func() (*abi.ABI, error), calldata []byte) []any {
	t.Helper()
	parsed, err := getAbi()
	require.NoError(t, err)
	method, err := parsed.MethodById(calldata[:4])
	require.NoError(t, err)
	args, err := method.Inputs.Unpack(calldata[4:])
	require.NoError(t, err)
	return args
}

// requireParentEndState checks that an unpacked ConfigData carries the end-state field parentOf(gen) sets.
func requireParentEndState(t *testing.T, gen protocol.ContractGeneration, config reflect.Value) {
	t.Helper()
	parent := parentOf(gen)
	switch gen {
	case protocol.ContractGenerationV3_2_0:
		require.Equal(t, parent.InboxMaxCount.Uint64(), config.FieldByName("NextInboxPosition").Interface())
	case protocol.ContractGenerationMel0:
		require.Equal(t, [32]byte(parent.TargetParentChainBlockHash), config.FieldByName("TargetParentChainBlockHash").Interface())
	default:
		t.Fatalf("no end-state field for %s", gen)
	}
}
