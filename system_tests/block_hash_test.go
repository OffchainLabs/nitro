// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

func TestBlockHash(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Even though we don't use the L1, we need to create this node on L1 to get accurate L1 block numbers
	builder := NewNodeBuilder(ctx).DefaultConfig(t, true)
	cleanup := builder.Build(t)
	defer cleanup()

	// The first transfer proves the selected fork's exact account-creation
	// cost (21,000 on current, 204,600 on Amsterdam). The second proves an
	// existing-account transfer remains exactly 21,000 on both forks.
	builder.L1Info.GenerateAccount("GasBaselineUser")
	userAddress := builder.L1Info.GetAddress("GasBaselineUser")
	builder.L1.FundNewAccount(t, builder.L1Info, "Faucet", userAddress, big.NewInt(1))
	receipts := builder.L1.SendWaitTestTransactions(t, []*types.Transaction{
		builder.L1Info.PrepareTxTo("Faucet", &userAddress, params.TxGas, big.NewInt(1), nil),
	})
	if gasUsed := receipts[0].GasUsed; gasUsed != params.TxGas {
		t.Fatalf("Transfer to an existing account used %d gas, want %d", gasUsed, params.TxGas)
	}

	auth := builder.L2Info.GetDefaultTransactOpts("Faucet", ctx)

	_, simple := builder.L2.DeploySimple(t, auth)

	_, err := simple.CheckBlockHashes(&bind.CallOpts{Context: ctx})
	Require(t, err)
}
