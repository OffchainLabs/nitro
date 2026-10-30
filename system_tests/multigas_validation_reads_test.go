// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/ethereum/go-ethereum/triedb"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/statetransfer"
)

// The deployed ArbOS 60 and 61 replay binaries read the multi-gas pricing state
// on every block. The node no longer prices multi-gas, but its recording must
// still cover those reads or validation fails with a missing preimage.
func TestMultiGasValidationReadsArbOS60(t *testing.T) {
	testMultiGasValidationReads(t, params.ArbosVersion_60)
}

func TestMultiGasValidationReadsArbOS61(t *testing.T) {
	testMultiGasValidationReads(t, params.ArbosVersion_61)
}

func testMultiGasValidationReads(t *testing.T, arbosVersion uint64) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).WithArbOSVersion(arbosVersion)
	// A fresh chain's ArbOS storage trie is so shallow that other reads record
	// every node on the multi-gas slots' paths. Grow it like a live chain's.
	filler := make(map[common.Hash]common.Hash)
	for i := range int64(4096) {
		filler[crypto.Keccak256Hash(big.NewInt(i).Bytes())] = common.Hash{1}
	}
	builder.L2Info.ArbInitData.Accounts = append(builder.L2Info.ArbInitData.Accounts, statetransfer.AccountInitializationInfo{
		Addr:         types.ArbosStateAddress,
		Nonce:        1,
		EthBalance:   big.NewInt(0),
		ContractInfo: &statetransfer.AccountInitContractInfo{ContractStorage: filler},
	})
	cleanup := builder.Build(t)
	defer cleanup()

	builder.L2Info.GenerateAccount("User2")
	transfer := builder.L2Info.PrepareTx("Owner", "User2", builder.L2Info.TransferGas, big.NewInt(1e12), nil)
	Require(t, builder.L2.Client.SendTransaction(ctx, transfer))
	receipt, err := builder.L2.EnsureTxSucceeded(transfer)
	Require(t, err)
	// Every ArbOS 60 tx reads the per-resource fees in EndTxHook; ArbOS 61 reads them only in GetMultiGasBaseFee.
	checkMultiGasReadsRecorded(t, builder, receipt.BlockNumber.Uint64(), arbosVersion == params.ArbosVersion_60)

	gasInfoAbi, err := precompilesgen.ArbGasInfoMetaData.GetAbi()
	Require(t, err)
	for _, method := range []string{"getMultiGasPricingConstraints", "getMultiGasBaseFee"} {
		data, err := gasInfoAbi.Pack(method)
		Require(t, err)
		tx := builder.L2Info.PrepareTxTo("Owner", &types.ArbGasInfoAddress, 1e6, nil, data)
		Require(t, builder.L2.Client.SendTransaction(ctx, tx))
		receipt, err := builder.L2.EnsureTxSucceeded(tx)
		Require(t, err)
		checkMultiGasReadsRecorded(t, builder, receipt.BlockNumber.Uint64(), method == "getMultiGasBaseFee" || arbosVersion == params.ArbosVersion_60)
	}

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, builder.L2.Client)
	Require(t, err)
	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	tx, err := arbOwner.SetMultiGasPricingConstraints(&auth, nil)
	Require(t, err)
	receipt, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
	checkMultiGasReadsRecorded(t, builder, receipt.BlockNumber.Uint64(), arbosVersion == params.ArbosVersion_60)

	// The reads must not change what the getters answer.
	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, builder.L2.Client)
	Require(t, err)
	constraints, err := arbGasInfo.GetMultiGasPricingConstraints(&bind.CallOpts{Context: ctx})
	Require(t, err)
	if len(constraints) != 0 {
		t.Fatalf("expected no multi-gas constraints, got %v", constraints)
	}
}

// checkMultiGasReadsRecorded records the block and resolves, from the recorded
// preimages alone, the ArbOS 60/61 multi-gas slots the deployed replay reads.
func checkMultiGasReadsRecorded(t *testing.T, builder *NodeBuilder, blockNum uint64, withFees bool) {
	t.Helper()
	ctx := builder.ctx
	pos := arbutil.MessageIndex(blockNum)
	msg, err := builder.L2.ConsensusNode.TxStreamer.GetMessage(pos)
	Require(t, err)
	result, err := builder.L2.ExecNode.Recorder.RecordBlockCreation(ctx, pos, msg, nil)
	Require(t, err)
	prevHeader, err := builder.L2.Client.HeaderByNumber(ctx, new(big.Int).SetUint64(blockNum-1))
	Require(t, err)

	diskdb := rawdb.NewMemoryDatabase()
	for hash, preimage := range result.Preimages {
		Require(t, diskdb.Put(hash.Bytes(), preimage))
	}
	tdb := triedb.NewDatabase(diskdb, triedb.HashDefaults)
	stateTrie, err := trie.NewStateTrie(trie.StateTrieID(prevHeader.Root), tdb)
	Require(t, err)
	account, err := stateTrie.GetAccount(types.ArbosStateAddress)
	Require(t, err, "ArbOS state account not resolvable from the recording")
	storageTrie, err := trie.NewStateTrie(trie.StorageTrieID(prevHeader.Root, crypto.Keccak256Hash(types.ArbosStateAddress.Bytes()), account.Root), tdb)
	Require(t, err)

	for _, slot := range multiGasV61Slots(withFees) {
		if _, err := storageTrie.GetStorage(types.ArbosStateAddress, slot.Bytes()); err != nil {
			t.Fatalf("block %d: multi-gas slot %v not resolvable from the recording: %v", blockNum, slot, err)
		}
	}
}

// multiGasV61Slots derives, as consensus-v61 does, the slots of the L2 pricing
// multi-gas constraints vector length and of each current-block resource fee.
func multiGasV61Slots(withFees bool) []common.Hash {
	l2PricingKey := crypto.Keccak256([]byte{}, []byte{1})
	slotOf := func(storageKey []byte, offset uint64) common.Hash {
		key := common.BigToHash(new(big.Int).SetUint64(offset))
		mapped := crypto.Keccak256(storageKey, key[:31])[:31]
		return common.BytesToHash(append(mapped, key[31]))
	}
	slots := []common.Hash{slotOf(crypto.Keccak256(l2PricingKey, []byte{1}), 0)}
	if withFees {
		const numResourceKinds = 9
		feesKey := crypto.Keccak256(l2PricingKey, []byte{2})
		for kind := range uint64(numResourceKinds) {
			slots = append(slots, slotOf(feesKey, numResourceKinds+kind))
		}
	}
	return slots
}
