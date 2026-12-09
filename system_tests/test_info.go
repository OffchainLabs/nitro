// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"maps"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/l2pricing"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var testL1ChainID = big.NewInt(1337)

type info = *BlockchainTestInfo

var RollupOwner = "RollupOwner"
var Sequencer = "Sequencer"
var Validator = "Validator"
var User = "User"

var DefaultChainAccounts = []string{RollupOwner, Sequencer, Validator, User}

func Require(t *testing.T, err error, text ...interface{}) {
	t.Helper()
	testhelpers.RequireImpl(t, err, text...)
}

func Fatal(t *testing.T, printables ...interface{}) {
	t.Helper()
	testhelpers.FailImpl(t, printables...)
}

type AccountInfo struct {
	Address    common.Address
	PrivateKey *ecdsa.PrivateKey
	Nonce      atomic.Uint64
}

type StructLogRes struct {
	Pc            uint64             `json:"pc"`
	Op            string             `json:"op"`
	Gas           uint64             `json:"gas"`
	GasCost       uint64             `json:"gasCost"`
	Depth         int                `json:"depth"`
	Error         string             `json:"error"`
	Stack         *[]string          `json:"stack"`
	ReturnData    string             `json:"returnData"`
	Memory        *[]string          `json:"memory"`
	Storage       *map[string]string `json:"storage"`
	RefundCounter uint64             `json:"refund"`
}

type BlockchainTestInfo struct {
	T           *testing.T
	Signer      types.Signer
	Accounts    map[string]*AccountInfo
	accountsMu  sync.RWMutex
	ArbInitData statetransfer.ArbosInitializationInfo
	GasPrice    *big.Int
	// The amount of gas needed for a simple transfer tx.
	TransferGas uint64
	// The exact gas consumed by a value transfer that creates its recipient.
	NewAccountTransferGas uint64
}

func NewBlockChainTestInfo(t *testing.T, signer types.Signer, gasPrice *big.Int, transferGas uint64) *BlockchainTestInfo {
	return &BlockchainTestInfo{
		T:                     t,
		Signer:                signer,
		Accounts:              make(map[string]*AccountInfo),
		GasPrice:              new(big.Int).Set(gasPrice),
		TransferGas:           transferGas,
		NewAccountTransferGas: transferGas,
	}
}

func NewArbTestInfo(t *testing.T, chainId *big.Int) *BlockchainTestInfo {
	var transferGas = util.NormalizeL2GasForL1GasInitial(800_000, params.GWei) // include room for aggregator L1 costs
	arbinfo := NewBlockChainTestInfo(
		t,
		types.NewArbitrumSigner(types.NewPragueSigner(chainId)), big.NewInt(l2pricing.InitialBaseFeeWei*2),
		transferGas,
	)
	arbinfo.GenerateGenesisAccount("Owner", new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(9)))
	arbinfo.GenerateGenesisAccount("Faucet", new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(9)))
	return arbinfo
}

func NewL1TestInfo(t *testing.T) *BlockchainTestInfo {
	return NewBlockChainTestInfo(t, types.NewPragueSigner(testL1ChainID), big.NewInt(params.GWei*100), params.TxGas)
}

func GetTestKeyForAccountName(t *testing.T, name string) *ecdsa.PrivateKey {
	keyBytes := crypto.Keccak256([]byte(name))
	keyBytes[0] = 0
	privateKey, err := crypto.ToECDSA(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	return privateKey
}

func GetTestAddressForAccountName(t *testing.T, name string) common.Address {
	privateKey := GetTestKeyForAccountName(t, name)
	return crypto.PubkeyToAddress(privateKey.PublicKey)
}

func (b *BlockchainTestInfo) GenerateAccount(name string) {
	b.T.Helper()

	privateKey := GetTestKeyForAccountName(b.T, name)
	b.accountsMu.Lock()
	defer b.accountsMu.Unlock()
	if b.Accounts[name] != nil {
		b.T.Fatal("account already exists")
	}
	b.Accounts[name] = &AccountInfo{
		PrivateKey: privateKey,
		Address:    crypto.PubkeyToAddress(privateKey.PublicKey),
	}
	log.Info("New Key ", "name", name, "Address", b.Accounts[name].Address)
}

func (b *BlockchainTestInfo) HasAccount(name string) bool {
	b.accountsMu.RLock()
	defer b.accountsMu.RUnlock()
	return b.Accounts[name] != nil
}

// CopyAccounts returns a copy of Accounts that is safe to range over while
// other goroutines add accounts.
func (b *BlockchainTestInfo) CopyAccounts() map[string]*AccountInfo {
	b.accountsMu.RLock()
	defer b.accountsMu.RUnlock()
	return maps.Clone(b.Accounts)
}

func (b *BlockchainTestInfo) GenerateGenesisAccount(name string, balance *big.Int) {
	b.GenerateAccount(name)
	b.ArbInitData.Accounts = append(b.ArbInitData.Accounts, statetransfer.AccountInitializationInfo{
		Addr:       b.GetAddress(name),
		EthBalance: new(big.Int).Set(balance),
	})
}

func (b *BlockchainTestInfo) GetGenesisAlloc() types.GenesisAlloc {
	alloc := make(types.GenesisAlloc)
	for _, info := range b.ArbInitData.Accounts {
		var contractCode []byte
		contractStorage := make(map[common.Hash]common.Hash)
		if info.ContractInfo != nil {
			contractCode = append([]byte{}, info.ContractInfo.Code...)
			for k, v := range info.ContractInfo.ContractStorage {
				contractStorage[k] = v
			}
		}
		alloc[info.Addr] = types.Account{
			Balance: new(big.Int).Set(info.EthBalance),
			Nonce:   info.Nonce,
			Code:    contractCode,
			Storage: contractStorage,
		}
	}
	return alloc
}

func (b *BlockchainTestInfo) SetContract(name string, address common.Address) {
	b.accountsMu.Lock()
	defer b.accountsMu.Unlock()
	b.Accounts[name] = &AccountInfo{
		PrivateKey: nil,
		Address:    address,
	}
}

func (b *BlockchainTestInfo) SetFullAccountInfo(name string, info *AccountInfo) {
	b.accountsMu.Lock()
	defer b.accountsMu.Unlock()
	b.Accounts[name] = &AccountInfo{
		Address:    info.Address,
		PrivateKey: info.PrivateKey,
	}
	b.Accounts[name].Nonce.Store(info.Nonce.Load())
}

func (b *BlockchainTestInfo) GetAddress(name string) common.Address {
	b.T.Helper()
	b.accountsMu.RLock()
	defer b.accountsMu.RUnlock()
	info, ok := b.Accounts[name]
	if !ok {
		b.T.Fatal("not found account: ", name)
	}
	return info.Address
}

func (b *BlockchainTestInfo) GetInfoWithPrivKey(name string) *AccountInfo {
	b.T.Helper()
	b.accountsMu.RLock()
	defer b.accountsMu.RUnlock()
	info, ok := b.Accounts[name]
	if !ok {
		b.T.Fatal("not found account: ", name)
	}
	if info.PrivateKey == nil {
		b.T.Fatal("no private key for account: ", name)
	}
	return info
}

func (b *BlockchainTestInfo) GetDefaultTransactOpts(name string, ctx context.Context) bind.TransactOpts {
	b.T.Helper()
	info := b.GetInfoWithPrivKey(name)
	return bind.TransactOpts{
		From: info.Address,
		Signer: func(address common.Address, tx *types.Transaction) (*types.Transaction, error) {
			if address != info.Address {
				return nil, errors.New("bad address")
			}
			signature, err := crypto.Sign(b.Signer.Hash(tx).Bytes(), info.PrivateKey)
			if err != nil {
				return nil, err
			}
			info.Nonce.Add(1) // we don't set Nonce, but try to keep track..
			return tx.WithSignature(b.Signer, signature)
		},
		GasMargin: 2000, // adjust by 20%
		Context:   ctx,
	}
}

func (b *BlockchainTestInfo) GetDefaultCallOpts(name string, ctx context.Context) *bind.CallOpts {
	b.T.Helper()
	auth := b.GetDefaultTransactOpts(name, ctx)
	return &bind.CallOpts{
		From: auth.From,
	}
}

func (b *BlockchainTestInfo) SignTxAs(name string, data types.TxData) *types.Transaction {
	b.T.Helper()
	info := b.GetInfoWithPrivKey(name)
	tx := types.NewTx(data)
	tx, err := types.SignTx(tx, b.Signer, info.PrivateKey)
	if err != nil {
		b.T.Fatal(err)
	}
	return tx
}

func (b *BlockchainTestInfo) PrepareTx(from, to string, gas uint64, value *big.Int, data []byte) *types.Transaction {
	b.T.Helper()
	addr := b.GetAddress(to)
	return b.PrepareTxTo(from, &addr, gas, value, data)
}

func (b *BlockchainTestInfo) PrepareTxTo(
	from string, to *common.Address, gas uint64, value *big.Int, data []byte,
) *types.Transaction {
	b.T.Helper()
	info := b.GetInfoWithPrivKey(from)
	txNonce := info.Nonce.Add(1) - 1
	if value == nil {
		value = common.Big0
	}
	txData := &types.DynamicFeeTx{
		To:        to,
		Gas:       gas,
		GasTipCap: new(big.Int).Set(b.GasPrice),
		GasFeeCap: new(big.Int).Set(b.GasPrice),
		Value:     value,
		Nonce:     txNonce,
		Data:      data,
	}
	return b.SignTxAs(from, txData)
}
