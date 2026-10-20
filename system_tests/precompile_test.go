// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/gethhook"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

func TestDisableArbOwnerEthCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).DontParalellise()
	builder.execConfig.DisableArbOwnerEthCall = true
	// The DisableArbOwnerEthCall flag is set on the global OwnerPrecompile singleton,
	// so it persists across tests running in the same process. We must:
	// 1. Not run in parallel (DontParalellise above) to avoid affecting concurrent tests
	// 2. Reset the flag even when Build fails, since Build is what sets it, to avoid
	//    affecting subsequent tests
	t.Cleanup(func() {
		gethhook.GetOwnerPrecompile().SetDisableEthCall(false)
	})
	cleanup := builder.Build(t)
	defer cleanup()

	arbOwnerABI, err := precompilesgen.ArbOwnerMetaData.GetAbi()
	Require(t, err)
	calldata, err := arbOwnerABI.Pack("getAllChainOwners")
	Require(t, err)
	arbOwnerAddr := types.ArbOwnerAddress

	expectedErrMsg := "ArbOwner precompile is disabled outside on-chain execution"

	// eth_call should fail
	_, err = builder.L2.Client.CallContract(ctx, ethereum.CallMsg{
		To:   &arbOwnerAddr,
		Data: calldata,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), expectedErrMsg) {
		Fatal(t, "eth_call to ArbOwner expected error containing", expectedErrMsg, "got", err)
	}

	// eth_estimateGas should fail
	_, err = builder.L2.Client.EstimateGas(ctx, ethereum.CallMsg{
		To:   &arbOwnerAddr,
		Data: calldata,
	})
	if err == nil || !strings.Contains(err.Error(), expectedErrMsg) {
		Fatal(t, "eth_estimateGas to ArbOwner expected error containing", expectedErrMsg, "got", err)
	}

	// On-chain transaction should still succeed
	auth := builder.L2Info.GetDefaultTransactOpts("Owner", ctx)
	auth.GasLimit = 32_000_000
	arbOwner, err := precompilesgen.NewArbOwner(arbOwnerAddr, builder.L2.Client)
	Require(t, err)
	tx, err := arbOwner.AddChainOwner(&auth, common.HexToAddress("0xdeadbeef"))
	Require(t, err)
	_, err = builder.L2.EnsureTxSucceeded(tx)
	Require(t, err)
}

func TestArbOwnerEthCallEnabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	builder := NewNodeBuilder(ctx).DefaultConfig(t, false).DontParalellise()
	cleanup := builder.Build(t)
	defer cleanup()

	arbOwnerABI, err := precompilesgen.ArbOwnerMetaData.GetAbi()
	Require(t, err)
	calldata, err := arbOwnerABI.Pack("getAllChainOwners")
	Require(t, err)
	arbOwnerAddr := types.ArbOwnerAddress

	// eth_call should succeed when DisableArbOwnerEthCall is false (default)
	_, err = builder.L2.Client.CallContract(ctx, ethereum.CallMsg{
		To:   &arbOwnerAddr,
		Data: calldata,
	}, nil)
	Require(t, err)

	// eth_estimateGas should succeed when DisableArbOwnerEthCall is false (default)
	_, err = builder.L2.Client.EstimateGas(ctx, ethereum.CallMsg{
		To:   &arbOwnerAddr,
		Data: calldata,
	})
	Require(t, err)
}
