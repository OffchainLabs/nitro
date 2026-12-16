// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package validation

import (
	"math/big"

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
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func init() {
	systest.Test(testRunMultiGasValidationReads, systest.WithSequencer(systest.ValidatesOnRequest()), systest.MatrixArbOS(params.ArbosVersion_60, params.ArbosVersion_61), withDeepArbOSStorage())
}

// withDeepArbOSStorage fills the genesis address table so the ArbOS storage trie is deep, as on a live
// chain. In a shallow trie the trie nodes a slot read needs are also on the paths of other reads.
func withDeepArbOSStorage() systest.TestOption {
	return systest.WithInitDataOverride(func(info *statetransfer.ArbosInitializationInfo) {
		for i := range 4096 {
			info.AddressTableContents = append(info.AddressTableContents, common.BigToAddress(big.NewInt(int64(i)+0x10000)))
		}
	})
}

// The deployed ArbOS 60 and 61 replay binaries read the multi-gas pricing state
// on every block. The node no longer prices multi-gas, but its recording must
// still cover those reads or validation fails with a missing preimage.
func testRunMultiGasValidationReads(env *systest.Env) {
	isV60 := env.L2.ArbOSVersion() == params.ArbosVersion_60

	env.L2.Info.GenerateAccount("User2")
	transfer := env.L2.Info.PrepareTx("Owner", "User2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	receipt := env.L2.Send(transfer)
	// Every ArbOS 60 tx reads the per-resource fees in EndTxHook; ArbOS 61 reads them only in GetMultiGasBaseFee.
	requireMultiGasReadsRecorded(env, receipt.BlockNumber.Uint64(), isV60)

	gasInfoAbi, err := precompilesgen.ArbGasInfoMetaData.GetAbi()
	env.Require(err)
	for _, method := range []string{"getMultiGasPricingConstraints", "getMultiGasBaseFee"} {
		data, err := gasInfoAbi.Pack(method)
		env.Require(err)
		receipt := env.L2.Send(env.L2.Info.PrepareTxTo("Owner", &types.ArbGasInfoAddress, 1e6, nil, data))
		requireMultiGasReadsRecorded(env, receipt.BlockNumber.Uint64(), method == "getMultiGasBaseFee" || isV60)
	}

	arbOwner, err := precompilesgen.NewArbOwner(types.ArbOwnerAddress, env.L2.Client)
	env.Require(err)
	auth := env.L2.Info.GetDefaultTransactOpts("Owner", env.Ctx)
	receipt = env.L2.Succeeds(arbOwner.SetMultiGasPricingConstraints(&auth, nil))
	requireMultiGasReadsRecorded(env, receipt.BlockNumber.Uint64(), isV60)

	// The reads must not change what the getters answer.
	arbGasInfo, err := precompilesgen.NewArbGasInfo(types.ArbGasInfoAddress, env.L2.Client)
	env.Require(err)
	constraints, err := arbGasInfo.GetMultiGasPricingConstraints(&bind.CallOpts{Context: env.Ctx})
	env.Require(err)
	env.Empty(constraints, "multi-gas constraints")
}

// requireMultiGasReadsRecorded records the block and resolves, from the recorded
// preimages alone, the ArbOS 60/61 multi-gas slots the deployed replay reads.
func requireMultiGasReadsRecorded(env *systest.Env, blockNum uint64, withFees bool) {
	pos := arbutil.MessageIndex(blockNum)
	msg, err := env.L2.Consensus().TxStreamer.GetMessage(pos)
	env.Require(err)
	result, err := env.L2.Internals().Exec.Recorder.RecordBlockCreation(env.Ctx, pos, msg, nil)
	env.Require(err)
	prevHeader, err := env.L2.Client.HeaderByNumber(env.Ctx, new(big.Int).SetUint64(blockNum-1))
	env.Require(err)

	diskdb := rawdb.NewMemoryDatabase()
	for hash, preimage := range result.Preimages {
		env.Require(diskdb.Put(hash.Bytes(), preimage))
	}
	tdb := triedb.NewDatabase(diskdb, triedb.HashDefaults)
	stateTrie, err := trie.NewStateTrie(trie.StateTrieID(prevHeader.Root), tdb)
	env.Require(err)
	account, err := stateTrie.GetAccount(types.ArbosStateAddress)
	env.Require(err, "ArbOS state account not resolvable from the recording")
	storageTrie, err := trie.NewStateTrie(trie.StorageTrieID(prevHeader.Root, crypto.Keccak256Hash(types.ArbosStateAddress.Bytes()), account.Root), tdb)
	env.Require(err)

	for _, slot := range multiGasV61Slots(withFees) {
		_, err := storageTrie.GetStorage(types.ArbosStateAddress, slot.Bytes())
		env.Require(err, "block %d: multi-gas slot %v not resolvable from the recording", blockNum, slot)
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
