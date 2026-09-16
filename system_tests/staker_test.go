// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// race detection makes things slow and miss timeouts
//go:build !race

package arbtest

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/staker/validatorwallet"
)

func makeBackgroundTxs(ctx context.Context, builder *NodeBuilder) error {
	for i := uint64(0); ctx.Err() == nil; i++ {
		time.Sleep(time.Millisecond * 100)
		builder.L2Info.Accounts["BackgroundUser"].Nonce.Store(i)
		tx := builder.L2Info.PrepareTx("BackgroundUser", "BackgroundUser", builder.L2Info.TransferGas, common.Big0, nil)
		err := builder.L2.Client.SendTransaction(ctx, tx)
		if err != nil {
			return err
		}
		_, err = builder.L2.EnsureTxSucceeded(tx)
		if err != nil {
			return err
		}
	}
	return nil
}

func TestGetValidatorWalletContractWithDataposterOnlyUsedToCreateValidatorWalletContract(t *testing.T) {
	ctx, cancelCtx := context.WithCancel(context.Background())
	defer cancelCtx()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, true).WithPreBoldDeployment()
	cleanup := builder.Build(t)
	defer cleanup()

	balance := big.NewInt(params.Ether)
	balance.Mul(balance, big.NewInt(100))
	builder.L1Info.GenerateAccount("ValidatorA")
	builder.L1.TransferBalance(t, "Faucet", "ValidatorA", balance, builder.L1Info)
	l1auth := builder.L1Info.GetDefaultTransactOpts("ValidatorA", ctx)

	parentChainID, err := builder.L1.Client.ChainID(ctx)
	Require(t, err)

	dataPoster, err := arbnode.DataposterOnlyUsedToCreateValidatorWalletContract(
		ctx,
		builder.L2.ConsensusNode.L1Reader,
		&l1auth,
		&builder.nodeConfig.Staker.DataPoster,
		parentChainID,
	)
	if err != nil {
		Fatal(t, "error creating data poster to create validator wallet contract", "err", err)
	}
	getExtraGas := func() uint64 { return builder.nodeConfig.Staker.ExtraGas }

	valWalletAddrAPtr, err := validatorwallet.GetValidatorWalletContract(ctx, builder.L2.ConsensusNode.DeployInfo.ValidatorWalletCreator, 0, builder.L2.ConsensusNode.L1Reader, true, dataPoster, getExtraGas)
	Require(t, err)
	valWalletAddrA := *valWalletAddrAPtr
	valWalletAddrCheck, err := validatorwallet.GetValidatorWalletContract(ctx, builder.L2.ConsensusNode.DeployInfo.ValidatorWalletCreator, 0, builder.L2.ConsensusNode.L1Reader, true, dataPoster, getExtraGas)
	Require(t, err)
	if valWalletAddrA == *valWalletAddrCheck {
		Require(t, err, "didn't cache validator wallet address", valWalletAddrA.String(), "vs", valWalletAddrCheck.String())
	}
}
