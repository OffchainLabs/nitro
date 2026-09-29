// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
)

// stylusTestDir is resolved from this file because TestRunner and the suite
// IDE wrappers run from different working directories.
var stylusTestDir = func() string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), "..", "..", "..", "crates", "stylus", "tests")
}()

// RustProgram is the path of a Rust Stylus test program built by `make test-go-deps`.
func RustProgram(name string) string {
	return filepath.Join(stylusTestDir, "target", "wasm32-unknown-unknown", "release", name+".wasm")
}

// WatProgram is the path of a WAT Stylus test program, compiled when it is deployed.
func WatProgram(name string) string {
	return filepath.Join(stylusTestDir, name+".wat")
}

// readWasm returns the file's program as deployable Stylus code.
func readWasm(file string) ([]byte, error) {
	source, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("%w (run `make test-go-deps` to build the Stylus test programs)", err)
	}
	wasm, err := programs.Wat2Wasm(source)
	if err != nil {
		return nil, err
	}
	// Choosing by name covers both dictionaries across programs and keeps each
	// program's code size the same from run to run.
	name := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	// #nosec G115 -- the value is 0 or 1
	dict := arbcompress.Dictionary(len(name) % 2)
	compressed, err := arbcompress.Compress(wasm, arbcompress.LEVEL_WELL, dict)
	if err != nil {
		return nil, err
	}
	return append(state.NewStylusPrefix(byte(dict)), compressed...), nil
}

// DeployCode deploys code as a contract's runtime code and returns its address.
func (c *ChainHandle) DeployCode(from string, code []byte) common.Address {
	c.e.t.Helper()
	initCode := program.New().ReturnViaCodeCopy(code).Bytes()
	gas := c.EstimateGas(ethereum.CallMsg{From: c.Info.GetAddress(from), Data: initCode})
	// The padding absorbs a parent-chain price update between estimate and inclusion.
	tx := c.Info.PrepareTxTo(from, nil, gas+gas/5, nil, initCode)
	c.SendTx(tx)
	return c.EnsureTxSucceeded(tx).ContractAddress
}

// DeployWasm deploys and activates the Stylus program in a .wasm or .wat file.
func (h *L2Handle) DeployWasm(from, file string) common.Address {
	h.e.t.Helper()
	program := h.DeployUnactivatedWasm(from, file)
	h.ActivateWasm(from, program)
	return program
}

// DeployUnactivatedWasm deploys the Stylus program in a .wasm or .wat file
// without activating it. Calls to the program fail until ActivateWasm runs.
func (h *L2Handle) DeployUnactivatedWasm(from, file string) common.Address {
	h.e.t.Helper()
	wasm, err := readWasm(file)
	h.e.Require(err, "read Stylus program %s", file)
	return h.DeployCode(from, wasm)
}

// ActivateWasm activates a deployed Stylus program and waits for it to succeed.
func (h *L2Handle) ActivateWasm(from string, program common.Address) *types.Receipt {
	h.e.t.Helper()
	return h.EnsureTxSucceeded(h.ActivateWasmTx(from, program))
}

// ActivateWasmTx sends an activation of a deployed Stylus program without
// waiting on it, for scenarios that expect activation to fail.
func (h *L2Handle) ActivateWasmTx(from string, program common.Address) *types.Transaction {
	h.e.t.Helper()
	arbWasm, err := precompilesgen.NewArbWasm(types.ArbWasmAddress, h.Client)
	h.e.Require(err, "bind ArbWasm")
	auth := h.TransactOpts(from)
	// ArbWasm refunds whatever the data fee leaves of the value.
	auth.Value = big.NewInt(params.Ether)
	// The limit is fixed because estimation fails on an activation set up to fail.
	auth.GasLimit = 32_000_000
	tx, err := arbWasm.ActivateProgram(&auth, program)
	h.e.Require(err, "activate Stylus program %v", program)
	return tx
}
