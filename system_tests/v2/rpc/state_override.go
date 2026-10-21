// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var stateOverrideTests = []systest.Scenario{
	systest.Test(testRunEthCallMoveArbosPrecompile),
}

func testRunEthCallMoveArbosPrecompile(env *systest.Env) {
	arbSysABI, err := precompilesgen.ArbSysMetaData.GetAbi()
	env.Require(err)
	calldata, err := arbSysABI.Pack("arbChainID")
	env.Require(err)

	l2rpc := env.L2.Client.Client()
	moveTo := common.HexToAddress("0x1111")
	call := map[string]any{"to": types.ArbSysAddress, "input": hexutil.Bytes(calldata)}

	var result hexutil.Bytes
	err = l2rpc.CallContext(env.Ctx, &result, "eth_call", call, "latest", map[common.Address]any{
		types.ArbSysAddress: map[string]any{"movePrecompileToAddress": moveTo},
	})
	env.ErrorContains(err, "is an ArbOS precompile and cannot be moved")

	identity := common.BytesToAddress([]byte{0x04})
	env.Require(l2rpc.CallContext(env.Ctx, &result, "eth_call", call, "latest", map[common.Address]any{
		identity: map[string]any{"movePrecompileToAddress": moveTo},
	}), "moving a standard precompile")
	env.Equal(hexutil.Bytes(common.LeftPadBytes(env.L2.ChainID().Bytes(), 32)), result, "arbChainID after moving the identity precompile")
}
