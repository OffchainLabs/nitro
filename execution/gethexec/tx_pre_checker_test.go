// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
)

func TestTxPreCheckerConfigValidate(t *testing.T) {
	tests := []struct {
		name       string
		maxPending int
		wantErr    bool
	}{
		{"disabled", 0, false},
		{"positive", 100, false},
		{"negative", -1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultTxPreCheckerConfig
			c.MaxPendingConditionalTxs = tt.maxPending
			err := c.Validate()
			if tt.wantErr && err == nil {
				t.Error("expected validation error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestPreCheckTxChecksConditionsLast(t *testing.T) {
	arbos, statedb := arbosState.NewArbosMemoryBackedArbOSState()
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	header := &types.Header{Number: big.NewInt(1), Time: 1000, BaseFee: big.NewInt(100_000_000), Difficulty: common.Big1}
	signer := types.LatestSignerForChainID(chainConfig.ChainID)

	unfunded, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	funded, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	statedb.SetBalance(crypto.PubkeyToAddress(funded.PublicKey), uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)

	contract := common.HexToAddress("0x1234")
	slot, value := common.Hash{1}, common.Hash{2}
	statedb.SetState(contract, slot, value)

	headerTime := math.HexOrDecimal64(header.Time)
	afterHeader := math.HexOrDecimal64(header.Time + 1)
	beforeHeader := math.HexOrDecimal64(header.Time - 1)
	futureL1Block := math.HexOrDecimal64(1)
	staleRoot := common.Hash{3}
	holds := &arbitrum_types.ConditionalOptions{
		TimestampMin:  &headerTime,
		KnownAccounts: map[common.Address]arbitrum_types.RootHashOrSlots{contract: {SlotValue: map[common.Hash]common.Hash{slot: value}}},
	}
	conditions := []*arbitrum_types.ConditionalOptions{
		holds,
		{TimestampMin: &afterHeader},
		{TimestampMax: &beforeHeader},
		{BlockNumberMin: &futureL1Block},
		{KnownAccounts: map[common.Address]arbitrum_types.RootHashOrSlots{contract: {SlotValue: map[common.Hash]common.Hash{slot: {}}}}},
		{KnownAccounts: map[common.Address]arbitrum_types.RootHashOrSlots{contract: {RootHash: &staleRoot}}},
	}

	setL1Price := func(price int64) {
		if err := arbos.L1PricingState().SetPricePerUnit(big.NewInt(price)); err != nil {
			t.Fatal(err)
		}
	}
	signTx := func(key *ecdsa.PrivateKey, nonce, gas uint64) *types.Transaction {
		tx, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID:   chainConfig.ChainID,
			Nonce:     nonce,
			GasFeeCap: header.BaseFee,
			Gas:       gas,
			To:        &contract,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	preCheck := func(tx *types.Transaction, options *arbitrum_types.ConditionalOptions, strictness uint) error {
		return PreCheckTx(nil, chainConfig, header, statedb, arbos, tx, options, &TxPreCheckerConfig{Strictness: strictness})
	}

	setL1Price(0)
	valid := signTx(funded, 0, 100_000)
	for i, options := range conditions {
		err := preCheck(valid, options, TxPreCheckerStrictnessLikelyCompatible)
		if (i == 0) != (err == nil) {
			t.Fatalf("condition %d on a valid tx: have %v", i, err)
		}
	}

	tests := []struct {
		name       string
		key        *ecdsa.PrivateKey
		nonce      uint64
		gas        uint64
		l1Price    int64
		strictness uint
		wantErr    error
	}{
		{
			name:       "unfunded",
			key:        unfunded,
			gas:        100_000,
			strictness: TxPreCheckerStrictnessLikelyCompatible,
			wantErr:    core.ErrInsufficientFunds,
		},
		{
			name:       "nonce too high",
			key:        funded,
			nonce:      5,
			gas:        100_000,
			strictness: TxPreCheckerStrictnessFullValidation,
			wantErr:    core.ErrNonceTooHigh,
		},
		{
			name:       "no gas for L1 data",
			key:        funded,
			gas:        21_000,
			l1Price:    1_000_000_000,
			strictness: TxPreCheckerStrictnessLikelyCompatible,
			wantErr:    core.ErrIntrinsicGas,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setL1Price(test.l1Price)
			tx := signTx(test.key, test.nonce, test.gas)
			var firstErr error
			for i, options := range conditions {
				err := preCheck(tx, options, test.strictness)
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("condition %d: want %v, have %v", i, test.wantErr, err)
				}
				if i == 0 {
					firstErr = err
				} else if err.Error() != firstErr.Error() {
					t.Fatalf("condition %d: have %q, want %q", i, err, firstErr)
				}
			}
		})
	}
}

func TestPreCheckTxCalldataFloor(t *testing.T) {
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	chainConfig.ArbitrumChainParams.InitialArbOSVersion = params.ArbosVersion_70
	arbos, statedb := arbosState.NewArbosMemoryBackedArbOSStateWithConfig(chainConfig)
	header := &types.Header{Number: big.NewInt(1), Time: 1000, BaseFee: big.NewInt(100_000_000), Difficulty: common.Big1}
	signer := types.LatestSignerForChainID(chainConfig.ChainID)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	to := common.HexToAddress("0x1234")
	data := make([]byte, 4000)
	accessList := types.AccessList{{Address: to, StorageKeys: []common.Hash{{1}}}}
	preCheck := func(gas uint64, data []byte, accessList types.AccessList) error {
		tx, err := types.SignNewTx(key, signer, &types.DynamicFeeTx{
			ChainID:    chainConfig.ChainID,
			GasFeeCap:  header.BaseFee,
			Gas:        gas,
			To:         &to,
			Data:       data,
			AccessList: accessList,
		})
		if err != nil {
			t.Fatal(err)
		}
		return PreCheckTx(nil, chainConfig, header, statedb, arbos, tx, nil, &TxPreCheckerConfig{Strictness: TxPreCheckerStrictnessAlwaysCompatible})
	}
	setFeatures := func(eip7623, eip7976 bool) {
		if err := arbos.Features().SetCalldataPriceIncrease(eip7623); err != nil {
			t.Fatal(err)
		}
		if err := arbos.Features().SetCalldataPriceIncrease7976And7981(eip7976); err != nil {
			t.Fatal(err)
		}
	}

	intrinsic := params.TxGas + uint64(len(data))*params.TxDataZeroGas
	floor7623 := params.TxGas + uint64(len(data))*params.TxCostFloorPerToken
	floor7976 := params.TxGas + uint64(len(data))*params.TxTokenPerNonZeroByte*params.TxCostFloorPerToken7976
	legacyAccessListGas := params.TxGas + params.TxAccessListAddressGas + params.TxAccessListStorageKeyGas
	accessListGas7981 := legacyAccessListGas +
		(common.AddressLength+common.HashLength)*params.TxTokenPerNonZeroByte*params.TxCostFloorPerToken7976

	tests := []struct {
		name       string
		eip7623    bool
		eip7976    bool
		gas        uint64
		data       []byte
		accessList types.AccessList
		wantErr    error
	}{
		{name: "floor off/intrinsic gas", gas: intrinsic, data: data},
		{name: "7623/below floor", eip7623: true, gas: floor7623 - 1, data: data, wantErr: core.ErrFloorDataGas},
		{name: "7623/at floor", eip7623: true, gas: floor7623, data: data},
		{name: "7976/below floor", eip7623: true, eip7976: true, gas: floor7976 - 1, data: data, wantErr: core.ErrFloorDataGas},
		{name: "7976/at floor", eip7623: true, eip7976: true, gas: floor7976, data: data},
		{name: "7623/legacy access list gas", eip7623: true, gas: legacyAccessListGas, accessList: accessList},
		{name: "7981/below access list gas", eip7623: true, eip7976: true, gas: accessListGas7981 - 1, accessList: accessList, wantErr: core.ErrIntrinsicGas},
		{name: "7981/at access list gas", eip7623: true, eip7976: true, gas: accessListGas7981, accessList: accessList},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setFeatures(test.eip7623, test.eip7976)
			if err := preCheck(test.gas, test.data, test.accessList); !errors.Is(err, test.wantErr) {
				t.Fatalf("want %v, have %v", test.wantErr, err)
			}
		})
	}
}
