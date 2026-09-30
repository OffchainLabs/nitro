// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"context"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

// TestStylusActivationRefusedOverRpc pins both halves of the node-level switch:
// a default node refuses the activation that gas estimation drives, while the
// transaction that activates onchain is untouched.
func TestStylusActivationRefusedOverRpc(t *testing.T) {
	env := setupActivationGasTest(t, func(b *NodeBuilder) {
		b.execConfig.StylusTarget.AllowOffchainActivation = false
	})
	defer env.cleanup()

	program := deployUnactivatedWasm(t, env, rustFile("keccak"))

	// A zero gas limit makes bind estimate first, and estimation is not
	// executed onchain.
	env.auth.GasLimit = 0
	env.auth.Value = oneEth
	_, err := env.arbWasm.ActivateProgram(&env.auth, program)
	if err == nil {
		Fatal(t, "estimated activation should have been refused")
	}
	if !strings.Contains(err.Error(), programs.ErrOffchainActivationNotAllowed.Error()) {
		Fatal(t, "estimated activation failed with", err, "want", programs.ErrOffchainActivationNotAllowed)
	}

	// The same activation still succeeds as a transaction.
	env.auth.GasLimit = 32_000_000
	env.ensure(env.arbWasm.ActivateProgram(&env.auth, program))
}

// TestStylusActivationAllowedOverRpcWhenConfigured is the opt-in half: the node
// serves the estimate, so the ordinary deploy flow works again.
func TestStylusActivationAllowedOverRpcWhenConfigured(t *testing.T) {
	env := setupActivationGasTest(t, func(b *NodeBuilder) {
		b.execConfig.StylusTarget.AllowOffchainActivation = true
	})
	defer env.cleanup()

	program := deployUnactivatedWasm(t, env, rustFile("keccak"))

	env.auth.GasLimit = 0
	env.auth.Value = oneEth
	env.ensure(env.arbWasm.ActivateProgram(&env.auth, program))
}

type activationGasTest struct {
	auth     bind.TransactOpts
	ctx      context.Context
	l2client *ethclient.Client
	arbWasm  *precompilesgen.ArbWasm
	ensure   func(*types.Transaction, error) *types.Receipt
	cleanup  func()
}

func setupActivationGasTest(t *testing.T, builderOpts ...func(*NodeBuilder)) activationGasTest {
	t.Helper()
	builderOpts = append(builderOpts, func(b *NodeBuilder) {
		b.WithArbOSVersion(params.ArbosVersion_59)
	})
	builder, auth, cleanup := setupProgramTest(t, true, builderOpts...)
	ctx := builder.ctx
	l2client := builder.L2.Client

	ensure := func(tx *types.Transaction, err error) *types.Receipt {
		t.Helper()
		Require(t, err)
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		return receipt
	}

	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, l2client)
	Require(t, err)

	return activationGasTest{auth: auth, ctx: ctx, l2client: l2client, arbWasm: arbWasm, ensure: ensure, cleanup: cleanup}
}

// deployUnactivatedWasm deploys raw wasm bytecode at a new address without activating it.
// An explicit 32M gas limit bypasses estimation, which would fail for unactivated bytecode.
func deployUnactivatedWasm(t *testing.T, env activationGasTest, wasmFile string) common.Address {
	t.Helper()
	wasm, _ := readWasmFile(t, wasmFile)
	env.auth.GasLimit = 32_000_000
	return deployContract(t, env.ctx, env.auth, env.l2client, wasm)
}
