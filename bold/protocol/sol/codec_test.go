// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sol

import (
	"math/big"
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
			parent, afterState, a := parentOf(gen.contract), childAfterState(), fixtureArgs()

			tx, err := codec.stakeOnNewAssertion(unsentTxOpts(), parent, afterState, a.expectedHash)
			require.NoError(t, err)

			requireCalldata(t, gen.rollupAbi, tx.Data(), "stakeOnNewAssertion",
				gen.assertionInputs(parent, afterState), a.expectedHash)
		})
	}
}

func TestRollupCodec_NewStakeOnNewAssertion_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newRollupCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)
			parent, afterState, a := parentOf(gen.contract), childAfterState(), fixtureArgs()

			tx, err := codec.newStakeOnNewAssertion(unsentTxOpts(), a.stake, parent, afterState, a.expectedHash, a.withdrawal)
			require.NoError(t, err)

			requireCalldata(t, gen.rollupAbi, tx.Data(), "newStakeOnNewAssertion",
				a.stake, gen.assertionInputs(parent, afterState), a.expectedHash, a.withdrawal)
		})
	}
}

func TestRollupCodec_ConfirmAssertion_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newRollupCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)
			parent, a := parentOf(gen.contract), fixtureArgs()
			assertion := childOf(parent)

			tx, err := codec.confirmAssertion(unsentTxOpts(), assertion, parent, a.winningEdge)
			require.NoError(t, err)

			requireCalldata(t, gen.rollupAbi, tx.Data(), "confirmAssertion",
				assertion.AssertionHash.Hash, parent.AssertionHash.Hash, gen.state(assertion.AfterState), a.winningEdge, gen.config(parent), assertion.AfterInboxBatchAcc)
		})
	}
}

func TestChallengeCodec_ConfirmEdgeByOneStepProof_EncodesForParentGeneration(t *testing.T) {
	for _, gen := range generations() {
		t.Run(gen.contract.String(), func(t *testing.T) {
			codec, err := newChallengeCodec(gen.contract, common.Address{}, nil)
			require.NoError(t, err)
			parent, a := parentOf(gen.contract), fixtureArgs()

			tx, err := codec.confirmEdgeByOneStepProof(unsentTxOpts(), a.edgeId, a.oneStep, parent, a.beforeProof, a.afterProof)
			require.NoError(t, err)

			requireCalldata(t, gen.challengeAbi, tx.Data(), "confirmEdgeByOneStepProof",
				a.edgeId, gen.oneStep(a.oneStep), gen.challengeConfig(parent), a.beforeProof, a.afterProof)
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
			a := fixtureArgs()

			_, err = codec.confirmEdgeByOneStepProof(unsentTxOpts(), a.edgeId, a.oneStep, parentOf(otherGeneration(gen.contract)), a.beforeProof, a.afterProof)
			require.ErrorIs(t, err, protocol.ErrUnsupportedContractGeneration)
		})
	}
}

func TestCodecsV3_2_0_RejectAnUnusableInboxMaxCount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		count   *big.Int
		wantErr error
	}{
		{name: "missing", count: nil, wantErr: ErrInboxMaxCountMissing},
		{name: "overflow", count: new(big.Int).Lsh(big.NewInt(1), 64), wantErr: ErrInboxMaxCountOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := parentOf(protocol.ContractGenerationV3_2_0)
			parent.InboxMaxCount = tc.count

			for _, c := range v3_2_0Calls(t, parent) {
				t.Run(c.name, func(t *testing.T) {
					_, err := c.call()
					require.ErrorIs(t, err, tc.wantErr)
					require.ErrorContains(t, err, "0x0a00", "names the parent")
				})
			}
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
				methodByArity(t, method.abiOf(gens[0]), method.name, method.numInputs).ID,
				methodByArity(t, method.abiOf(gens[1]), method.name, method.numInputs).ID,
			)
		})
	}
}

// Fixtures

// generationFixture holds, for one generation, its ABIs and builders for the
// arguments its codec must encode. The builders produce the generation's
// binding types from the same parent and state fixtures the codec receives.
type generationFixture struct {
	contract        protocol.ContractGeneration
	rollupAbi       func() (*abi.ABI, error)
	challengeAbi    func() (*abi.ABI, error)
	config          func(parent *protocol.AssertionCreatedInfo) any
	challengeConfig func(parent *protocol.AssertionCreatedInfo) any
	assertionInputs func(parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState) any
	state           func(rollupgen.AssertionState) any
	oneStep         func(protocol.OneStepData) any
}

func generations() []generationFixture {
	return []generationFixture{
		{
			contract:     protocol.ContractGenerationV3_2_0,
			rollupAbi:    rollupgen.RollupUserLogicMetaData.GetAbi,
			challengeAbi: challengeV2gen.EdgeChallengeManagerMetaData.GetAbi,
			config:       func(parent *protocol.AssertionCreatedInfo) any { return v3_2_0ConfigOf(parent) },
			challengeConfig: func(parent *protocol.AssertionCreatedInfo) any {
				return challengeV2gen.ConfigData(v3_2_0ConfigOf(parent))
			},
			assertionInputs: func(parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState) any {
				return rollupgen.AssertionInputs{
					BeforeStateData: rollupgen.BeforeStateData{
						PrevPrevAssertionHash: parent.ParentAssertionHash.Hash,
						SequencerBatchAcc:     parent.AfterInboxBatchAcc,
						ConfigData:            v3_2_0ConfigOf(parent),
					},
					BeforeState: parent.AfterState,
					AfterState:  afterState.AsSolidityStruct(),
				}
			},
			state: func(s rollupgen.AssertionState) any { return s },
			oneStep: func(d protocol.OneStepData) any {
				return challengeV2gen.OneStepData{BeforeHash: d.BeforeHash, Proof: d.Proof}
			},
		},
		{
			contract:     protocol.ContractGenerationMel0,
			rollupAbi:    mel0rollupgen.RollupUserLogicMetaData.GetAbi,
			challengeAbi: mel0challengeV2gen.EdgeChallengeManagerMetaData.GetAbi,
			config:       func(parent *protocol.AssertionCreatedInfo) any { return mel0ConfigOf(parent) },
			challengeConfig: func(parent *protocol.AssertionCreatedInfo) any {
				return mel0challengeV2gen.ConfigData(mel0ConfigOf(parent))
			},
			assertionInputs: func(parent *protocol.AssertionCreatedInfo, afterState protocol.ExecutionState) any {
				return mel0rollupgen.AssertionInputs{
					BeforeStateData: mel0rollupgen.BeforeStateData{
						PrevPrevAssertionHash: parent.ParentAssertionHash.Hash,
						SequencerBatchAcc:     parent.AfterInboxBatchAcc,
						ConfigData:            mel0ConfigOf(parent),
					},
					BeforeState: mel0StateOf(parent.AfterState),
					AfterState:  mel0StateOf(afterState.AsSolidityStruct()),
				}
			},
			state: func(s rollupgen.AssertionState) any { return mel0StateOf(s) },
			oneStep: func(d protocol.OneStepData) any {
				return mel0challengeV2gen.OneStepData{BeforeHash: d.BeforeHash, Proof: d.Proof}
			},
		},
	}
}

func v3_2_0ConfigOf(parent *protocol.AssertionCreatedInfo) rollupgen.ConfigData {
	return rollupgen.ConfigData{
		WasmModuleRoot:      parent.WasmModuleRoot,
		RequiredStake:       parent.RequiredStake,
		ChallengeManager:    parent.ChallengeManager,
		ConfirmPeriodBlocks: parent.ConfirmPeriodBlocks,
		NextInboxPosition:   parent.InboxMaxCount.Uint64(),
	}
}

func mel0ConfigOf(parent *protocol.AssertionCreatedInfo) mel0rollupgen.ConfigData {
	return mel0rollupgen.ConfigData{
		WasmModuleRoot:             parent.WasmModuleRoot,
		RequiredStake:              parent.RequiredStake,
		ChallengeManager:           parent.ChallengeManager,
		ConfirmPeriodBlocks:        parent.ConfirmPeriodBlocks,
		TargetParentChainBlockHash: parent.TargetParentChainBlockHash,
	}
}

func mel0StateOf(s rollupgen.AssertionState) mel0rollupgen.AssertionState {
	return mel0rollupgen.AssertionState{
		GlobalState: mel0rollupgen.GlobalState{
			Bytes32Vals: s.GlobalState.Bytes32Vals,
			U64Vals:     s.GlobalState.U64Vals,
		},
		MachineStatus:  s.MachineStatus,
		EndHistoryRoot: s.EndHistoryRoot,
	}
}

func otherGeneration(gen protocol.ContractGeneration) protocol.ContractGeneration {
	if gen == protocol.ContractGenerationV3_2_0 {
		return protocol.ContractGenerationMel0
	}
	return protocol.ContractGenerationV3_2_0
}

// parentOf builds the creation info of a parent assertion of generation gen.
// Every field a codec reads is distinct and non-zero, so a value read from
// the wrong field changes the calldata.
func parentOf(gen protocol.ContractGeneration) *protocol.AssertionCreatedInfo {
	parent := &protocol.AssertionCreatedInfo{
		Generation:          gen,
		ConfirmPeriodBlocks: 7,
		RequiredStake:       big.NewInt(11),
		ParentAssertionHash: protocol.AssertionHash{Hash: common.Hash{0x01}},
		BeforeState:         solidityState(0x10),
		AfterState:          solidityState(0x20),
		AfterInboxBatchAcc:  common.Hash{0x02},
		AssertionHash:       protocol.AssertionHash{Hash: common.Hash{0x0a}},
		WasmModuleRoot:      common.Hash{0x03},
		ChallengeManager:    common.Address{0x04},
	}
	switch gen {
	case protocol.ContractGenerationV3_2_0:
		parent.InboxMaxCount = big.NewInt(5)
	case protocol.ContractGenerationMel0:
		parent.TargetParentChainBlockHash = common.Hash{0x05}
	}
	return parent
}

// childOf builds the creation info of a child of parent, for the confirm calls.
func childOf(parent *protocol.AssertionCreatedInfo) *protocol.AssertionCreatedInfo {
	return &protocol.AssertionCreatedInfo{
		Generation:          parent.Generation,
		ParentAssertionHash: parent.AssertionHash,
		BeforeState:         parent.AfterState,
		AfterState:          solidityState(0x30),
		AfterInboxBatchAcc:  common.Hash{0x06},
		AssertionHash:       protocol.AssertionHash{Hash: common.Hash{0x0b}},
	}
}

// childAfterState is the end state of the child the stake calls create.
func childAfterState() protocol.ExecutionState {
	return protocol.ExecutionState{
		GlobalState: protocol.GoGlobalState{
			BlockHash:  common.Hash{0x40},
			SendRoot:   common.Hash{0x41},
			Batch:      6,
			PosInBatch: 3,
		},
		MachineStatus:  protocol.MachineStatusFinished,
		EndHistoryRoot: common.Hash{0x42},
	}
}

// solidityState builds an assertion state from seed. Every field, the
// machine status included, depends on seed.
func solidityState(seed byte) rollupgen.AssertionState {
	return rollupgen.AssertionState{
		GlobalState: rollupgen.GlobalState{
			Bytes32Vals: [2][32]byte{{seed}, {seed + 1}},
			U64Vals:     [2]uint64{uint64(seed) + 2, uint64(seed) + 3},
		},
		MachineStatus:  seed >> 4,
		EndHistoryRoot: common.Hash{seed + 4},
	}
}

// callArgs holds the codec call arguments other than the creation infos and
// the assertion state. All are distinct and non-zero, so a swapped or dropped
// argument changes the calldata. The two proofs have different lengths.
type callArgs struct {
	expectedHash common.Hash
	stake        *big.Int
	withdrawal   common.Address
	winningEdge  common.Hash
	edgeId       common.Hash
	oneStep      protocol.OneStepData
	beforeProof  []common.Hash
	afterProof   []common.Hash
}

func fixtureArgs() callArgs {
	return callArgs{
		expectedHash: common.Hash{0x0c},
		stake:        big.NewInt(13),
		withdrawal:   common.Address{0x0d},
		winningEdge:  common.Hash{0x0e},
		edgeId:       common.Hash{0x0f},
		oneStep: protocol.OneStepData{
			BeforeHash: common.Hash{0x50},
			AfterHash:  common.Hash{0x51},
			Proof:      []byte{1, 2, 3},
		},
		beforeProof: []common.Hash{{0x60}, {0x61}},
		afterProof:  []common.Hash{{0x62}},
	}
}

type namedCall struct {
	name string
	call func() (*types.Transaction, error)
}

func rollupCalls(codec rollupCodec, parent *protocol.AssertionCreatedInfo) []namedCall {
	a := fixtureArgs()
	return []namedCall{
		{name: "stakeOnNewAssertion", call: func() (*types.Transaction, error) {
			return codec.stakeOnNewAssertion(unsentTxOpts(), parent, childAfterState(), a.expectedHash)
		}},
		{name: "newStakeOnNewAssertion", call: func() (*types.Transaction, error) {
			return codec.newStakeOnNewAssertion(unsentTxOpts(), a.stake, parent, childAfterState(), a.expectedHash, a.withdrawal)
		}},
		{name: "confirmAssertion", call: func() (*types.Transaction, error) {
			return codec.confirmAssertion(unsentTxOpts(), childOf(parent), parent, a.winningEdge)
		}},
	}
}

// v3_2_0Calls lists every codec call that encodes parent's v3_2_0 config.
func v3_2_0Calls(t *testing.T, parent *protocol.AssertionCreatedInfo) []namedCall {
	t.Helper()
	rollup, err := newRollupCodec(protocol.ContractGenerationV3_2_0, common.Address{}, nil)
	require.NoError(t, err)
	challenge, err := newChallengeCodec(protocol.ContractGenerationV3_2_0, common.Address{}, nil)
	require.NoError(t, err)
	a := fixtureArgs()
	return append(rollupCalls(rollup, parent), namedCall{name: "confirmEdgeByOneStepProof", call: func() (*types.Transaction, error) {
		return challenge.confirmEdgeByOneStepProof(unsentTxOpts(), a.edgeId, a.oneStep, parent, a.beforeProof, a.afterProof)
	}})
}

// unsentTxOpts returns options that build a transaction locally, without
// any backend call.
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

// methodByArity returns the one ABI method named rawName with numInputs
// inputs. The input count tells overloads apart. The test fails if there is
// more than one such method, because the choice would depend on map order.
func methodByArity(t *testing.T, getAbi func() (*abi.ABI, error), rawName string, numInputs int) abi.Method {
	t.Helper()
	parsed, err := getAbi()
	require.NoError(t, err)
	var matches []abi.Method
	for _, method := range parsed.Methods {
		if method.RawName == rawName && len(method.Inputs) == numInputs {
			matches = append(matches, method)
		}
	}
	require.Len(t, matches, 1, "methods named %s with %d inputs", rawName, numInputs)
	return matches[0]
}

// requireCalldata checks that calldata calls the method rawName with exactly
// args. It packs the expected calldata from args and decodes both through
// the ABI, so a mismatch shows a readable diff.
func requireCalldata(t *testing.T, getAbi func() (*abi.ABI, error), calldata []byte, rawName string, args ...any) {
	t.Helper()
	method := methodByArity(t, getAbi, rawName, len(args))
	require.Equal(t, method.ID, calldata[:4], "selector of %s", rawName)
	want, err := method.Inputs.Pack(args...)
	require.NoError(t, err)
	wantArgs, err := method.Inputs.Unpack(want)
	require.NoError(t, err)
	gotArgs, err := method.Inputs.Unpack(calldata[4:])
	require.NoError(t, err)
	require.Equal(t, wantArgs, gotArgs, "arguments of %s", rawName)
}
