// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package stylus

import (
	"slices"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

var hostioTracerTests = []systest.Scenario{
	systest.Test(testRunStylusTracer, withStorageMultigasArbOS),
}

// testRunStylusTracer asserts the stylusTracer's hostio trace for calls within and across
// Stylus and EVM, and that a JS tracer built on the hostio hook reports the same trace.
func testRunStylusTracer(env *systest.Env) {
	stylusMulticall := env.L2.DeployWasm("Owner", systest.RustProgram("multicall"))
	evmMulticall := deployLocalgen(env, localgen.DeployMultiCallTest)

	key, value := testhelpers.RandomHash(), testhelpers.RandomHash()
	loadStore := multicallAppendLoad(multicallAppendStore(multicallEmptyArgs(), key, value, false, false), key, false)
	callStylus := argsForMulticall(vm.CALL, stylusMulticall, nil, multicallEmptyArgs())
	callEvm := argsForMulticall(vm.CALL, evmMulticall, nil, multicallEmptyArgs())
	// multicall grows no memory at startup, so its pay_for_memory_grow asks for zero pages.
	emptyMulticall := []gethexec.HostioTraceInfo{
		{Name: "user_entrypoint", Args: uint32Bytes(1)},
		{Name: "pay_for_memory_grow", Args: []byte{0x00, 0x00}},
		{Name: "read_args", Outs: []byte{0x00}},
		{Name: "storage_flush_cache", Args: []byte{0x00}},
		{Name: "write_result"},
		{Name: "user_returned", Outs: uint32Bytes(0)},
	}
	callArgs := func(callee common.Address) []byte {
		return append(callee.Bytes(), common.Hex2Bytes("ffffffffffffffff000000000000000000000000000000000000000000000000000000000000000000")...)
	}

	for _, tc := range []struct {
		name     string
		contract common.Address
		args     []byte
		want     []gethexec.HostioTraceInfo
	}{
		{
			name:     "non-recursive hostios",
			contract: stylusMulticall,
			args:     loadStore,
			want: []gethexec.HostioTraceInfo{
				{Name: "user_entrypoint", Args: uint32Bytes(len(loadStore))},
				{Name: "pay_for_memory_grow", Args: []byte{0x00, 0x00}},
				{Name: "read_args", Outs: loadStore},
				{Name: "storage_cache_bytes32", Args: slices.Concat(key.Bytes(), value.Bytes())},
				{Name: "storage_flush_cache", Args: []byte{0x00}},
				{Name: "storage_load_bytes32", Args: key.Bytes(), Outs: value.Bytes()},
				{Name: "storage_flush_cache", Args: []byte{0x00}},
				{Name: "write_result", Args: value.Bytes()},
				{Name: "user_returned", Outs: uint32Bytes(0)},
			},
		},
		{
			name:     "call stylus contract",
			contract: stylusMulticall,
			args:     callStylus,
			want: []gethexec.HostioTraceInfo{
				{Name: "user_entrypoint", Args: uint32Bytes(len(callStylus))},
				{Name: "pay_for_memory_grow", Args: []byte{0x00, 0x00}},
				{Name: "read_args", Outs: callStylus},
				{
					Name:    "call_contract",
					Args:    callArgs(stylusMulticall),
					Outs:    common.Hex2Bytes("0000000000"),
					Address: &stylusMulticall,
					Steps:   (*containers.Stack[gethexec.HostioTraceInfo])(&emptyMulticall),
				},
				{Name: "return_data_size", Outs: uint32Bytes(0)},
				{Name: "storage_flush_cache", Args: []byte{0x00}},
				{Name: "write_result"},
				{Name: "user_returned", Outs: uint32Bytes(0)},
			},
		},
		{
			name:     "call evm contract",
			contract: stylusMulticall,
			args:     callEvm,
			want: []gethexec.HostioTraceInfo{
				{Name: "user_entrypoint", Args: uint32Bytes(len(callEvm))},
				{Name: "pay_for_memory_grow", Args: []byte{0x00, 0x00}},
				{Name: "read_args", Outs: callEvm},
				{
					Name:    "call_contract",
					Args:    callArgs(evmMulticall),
					Outs:    common.Hex2Bytes("0000000000"),
					Address: &evmMulticall,
					Steps:   containers.NewStack[gethexec.HostioTraceInfo](),
				},
				{Name: "return_data_size", Outs: uint32Bytes(0)},
				{Name: "storage_flush_cache", Args: []byte{0x00}},
				{Name: "write_result"},
				{Name: "user_returned", Outs: uint32Bytes(0)},
			},
		},
		{
			name:     "evm contract calling wasm",
			contract: evmMulticall,
			args:     callStylus,
			want: []gethexec.HostioTraceInfo{
				{
					Name:    "evm_call_contract",
					Address: &stylusMulticall,
					Steps:   (*containers.Stack[gethexec.HostioTraceInfo])(&emptyMulticall),
				},
			},
		},
	} {
		tx := env.L2.Info.PrepareTxTo("Owner", &tc.contract, env.L2.Info.TransferGas, nil, tc.args)
		env.L2.SendTx(tx)
		env.L2.EnsureTxSucceeded(tx)

		native := stylusTrace(env, tx.Hash(), "stylusTracer")
		env.Empty(cmp.Diff(tc.want, native, traceOptions...), "%s: stylusTracer trace against the expected one", tc.name)
		js := stylusTrace(env, tx.Hash(), jsStylusTracer)
		env.Empty(cmp.Diff(js, native, traceOptions...), "%s: stylusTracer trace against the JS tracer's", tc.name)
	}
}

// traceOptions compare hostio traces without ink, which varies with the L1 price, and
// with empty and nil byte slices equal.
var traceOptions = []cmp.Option{
	cmpopts.IgnoreFields(gethexec.HostioTraceInfo{}, "StartInk", "EndInk"),
	cmpopts.EquateEmpty(),
}

// jsStylusTracer rebuilds the stylusTracer's nested trace from the JS hostio, enter, and
// exit hooks.
const jsStylusTracer = `
{
    "hostio": function(info) {
        info.args = toHex(info.args);
        info.outs = toHex(info.outs);
        if (this.nests.includes(info.name)) {
            Object.assign(info, this.open.pop());
            info.name = info.name.substring(4) // remove evm_
        }
        this.open.push(info);
    },
    "enter": function(frame) {
        let inner = [];
        let name = "";
        switch (frame.getType()) {
        case "CALL":
                name = "evm_call_contract";
                break;
        case "DELEGATECALL":
                name = "evm_delegate_call_contract";
                break;
        case "STATICCALL":
                name = "evm_static_call_contract";
                break;
        case "CREATE":
                name = "evm_create1";
                break;
        case "CREATE2":
                name = "evm_create2";
                break;
        case "SELFDESTRUCT":
                name = "evm_self_destruct";
                break;
        }
        this.open.push({
            address: toHex(frame.getTo()),
            steps: inner,
            name: name,
        });
        this.stack.push(this.open); // save where we were
        this.open = inner;
    },
    "exit": function(result) {
        this.open = this.stack.pop();
    },
    "result": function() { return this.open; },
    "fault":  function() { return this.open; },
    stack: [],
    open: [],
    nests: ["call_contract", "delegate_call_contract", "static_call_contract"]
}
`
