// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

const (
	// externalL1CallTimeout is the unscaled bound applied by externalL1CallCtx,
	// so a stalled geth fails a polling loop's own deadline instead of hanging
	// the package.
	externalL1CallTimeout       = 5 * time.Second
	externalL1DelayedMessageGas = 250_000
)

// go does not accept big.Int constants
func externalL1FaucetBalance() *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(45), nil)
}

// externalL1CallCtx bounds one RPC, scaled the way pollUntil scales the
// surrounding loop so slow hardware widens both together.
func externalL1CallCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, time.Duration(float64(externalL1CallTimeout)*GetTestTimeoutScale()))
}

type ExternalL1Params struct {
	// Info is the L1 test info to use; nil creates a fresh NewL1TestInfo.
	Info *BlockchainTestInfo
	// GethBinary optionally selects a specific geth binary. Empty means
	// "resolve it": NITRO_TEST_L1_GETH first, then the pinned binary for Fork.
	GethBinary string
	// Fork selects the L1 fork preset the external geth runs with.
	Fork forks.Fork
	// WithClientWrapper wraps the returned client so tests can intercept and
	// stall L1 RPC traffic.
	WithClientWrapper bool
	// GenesisOverrides is layered on top of the fork preset's
	// forkScheduleOverrides from l1-forks.json and merged into the genesis
	// chain config. The caller wins per key; a nil value deletes the key.
	GenesisOverrides map[string]interface{}
}

type ExternalL1 struct {
	Info          *BlockchainTestInfo
	Client        *ethclient.Client
	GethClient    *gethclient.Client
	ClientWrapper *ClientWrapper // nil unless WithClientWrapper was set
	MiningClient  *externall1.MiningClient
	BlobReader    containers.Option[daprovider.BlobReader]
	// Close shuts down the geth process. It is idempotent and also registered
	// via t.Cleanup.
	Close func()
}

func CreateExternalL1(t *testing.T, ctx context.Context, params ExternalL1Params) *ExternalL1 {
	t.Helper()

	l1info := params.Info
	fork := params.Fork
	if l1info == nil {
		l1info = NewL1TestInfo(t)
	}
	if !l1info.HasAccount("Faucet") {
		l1info.GenerateAccount("Faucet")
	}
	for _, acct := range DefaultChainAccounts {
		if !l1info.HasAccount(acct) {
			l1info.GenerateAccount(acct)
		}
	}
	// Only the Amsterdam fork changes account-creation cost. A caller-owned
	// schedule on the osaka fork (e.g. the Osaka->BPO1 transition test) keeps
	// the 21,000 gas baseline.
	if fork >= forks.Amsterdam {
		l1info.TransferGas = max(l1info.TransferGas, uint64(externall1.AmsterdamNewAccountTransferGas))
		l1info.NewAccountTransferGas = externall1.AmsterdamNewAccountTransferGas
	}

	l1 := externall1.Start(t, ctx, externall1.Params{
		GethBinary:       params.GethBinary,
		Fork:             fork,
		Alloc:            map[common.Address]*big.Int{l1info.GetAddress("Faucet"): externalL1FaucetBalance()},
		GenesisOverrides: params.GenesisOverrides,
	})
	client := l1.Client

	var fundingTxs []*types.Transaction
	externalAccountBalance := new(big.Int).Exp(big.NewInt(10), big.NewInt(36), nil)
	for _, acct := range DefaultChainAccounts {
		fundingTxs = append(fundingTxs, l1info.PrepareTx(
			"Faucet",
			acct,
			l1info.NewAccountTransferGas,
			new(big.Int).Set(externalAccountBalance),
			nil,
		))
	}
	faucetAddress := l1info.GetAddress("Faucet")
	for _, account := range l1info.ArbInitData.Accounts {
		if account.Addr == faucetAddress || account.EthBalance == nil || account.EthBalance.Sign() == 0 {
			continue
		}
		address := account.Addr
		fundingTxs = append(fundingTxs, l1info.PrepareTxTo(
			"Faucet",
			&address,
			l1info.NewAccountTransferGas,
			new(big.Int).Set(account.EthBalance),
			nil,
		))
	}
	SendWaitTestTransactions(t, ctx, client, fundingTxs)

	var clientWrapper *ClientWrapper
	if params.WithClientWrapper {
		clientWrapper = NewClientWrapper(l1.MiningClient, l1info)
		client = ethclient.NewClient(clientWrapper)
	}
	return &ExternalL1{
		Info:          l1info,
		Client:        client,
		GethClient:    l1.GethClient,
		ClientWrapper: clientWrapper,
		MiningClient:  l1.MiningClient,
		BlobReader:    containers.Some[daprovider.BlobReader](l1.BlobReader),
		Close:         l1.Close,
	}
}
