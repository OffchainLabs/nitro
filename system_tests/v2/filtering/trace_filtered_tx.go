// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"encoding/json"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

var withFilteredDelayedSequencing = systest.Compose(
	systest.WithL1(),
	systest.WithArbOS(params.ArbosVersion_TransactionFiltering),
	systest.WithArbOSInit(params.ArbOSInit{TransactionFilteringEnabled: true}),
	systest.WithNodeConfigOverride(func(c *arbnode.Config) { c.DelayedSequencer.FinalizeDistance = 1 }),
	systest.WithAddressFilter(),
)

var traceFilteredTxTests = []systest.Scenario{
	systest.Test(testRunTraceFilteredTxBalancedCallstack, withFilteredDelayedSequencing),
	systest.Test(testRunTraceFilteredTxChainPolicyMessage, withFilteredDelayedSequencing),
}

// sequenceOnchainFilteredLegacyDelayedTx sends a legacy delayed transfer to a
// filtered address, then resolves the halt through the onchain filter.
func sequenceOnchainFilteredLegacyDelayedTx(env *systest.Env) (*types.Transaction, *types.Receipt) {
	env.L2.Info.GenerateAccount("FilteredUser")
	env.L2.Info.GenerateAccount("Sender")
	env.L2.Info.GenerateAccount("Filterer")
	env.L2.TransferBalance("Owner", "Sender", big.NewInt(1e18))
	env.L2.TransferBalance("Owner", "Filterer", big.NewInt(1e18))
	env.L2.AddTransactionFilterer("Filterer")

	filtered := env.L2.Info.GetAddress("FilteredUser")
	env.L2.SetFilteredAddresses(filtered)

	sender := env.L2.Info.GetInfoWithPrivKey("Sender")
	// A legacy tx matches the failure seen on robinhood-testnet block 0x48F051C.
	delayedTx := env.L2.Info.SignTxAs("Sender", &types.LegacyTx{
		Nonce:    sender.Nonce.Add(1) - 1,
		To:       &filtered,
		Value:    big.NewInt(1e12),
		Gas:      env.L2.Info.TransferGas,
		GasPrice: new(big.Int).Set(env.L2.Info.GasPrice),
	})
	env.PostSignedTxToDelayedInbox(delayedTx)

	env.L1.WaitForDelayBlocks()
	env.L2.WaitForDelayedSequencerHalt([]common.Hash{delayedTx.Hash()})
	env.L2.AddFilteredTransaction("Filterer", delayedTx.Hash())
	env.L2.WaitForDelayedSequencerResume()

	receipt, err := env.L2.WaitForTx(delayedTx, 10*time.Second)
	env.Require(err, "filtered delayed tx")
	env.Equal(types.ReceiptStatusFailed, receipt.Status, "filtered tx should be mined with failed status")
	env.Equal(delayedTx.Gas(), receipt.GasUsed, "filtered tx should consume all its gas")
	return delayedTx, receipt
}

// testRunTraceFilteredTxBalancedCallstack checks that every tracer handles an onchain-filtered
// tx, whose skipped EVM call leaves no top-level frame unless emitSkippedCallFrame fakes one.
func testRunTraceFilteredTxBalancedCallstack(env *systest.Env) {
	delayedTx, receipt := sequenceOnchainFilteredLegacyDelayedTx(env)
	sender := env.L2.Info.GetAddress("Sender")
	filtered := env.L2.Info.GetAddress("FilteredUser")
	l2rpc := env.L2.Client.Client()

	// Production traces with onlyTopCall.
	for _, cfg := range []map[string]any{
		{"tracer": "callTracer"},
		{"tracer": "callTracer", "tracerConfig": map[string]any{"onlyTopCall": true}},
	} {
		var frame callFrame
		env.Require(l2rpc.CallContext(env.Ctx, &frame, "debug_traceTransaction", delayedTx.Hash(), cfg),
			"debug_traceTransaction %v", cfg)
		env.Equal("CALL", frame.Type, "frame type (%v)", cfg)
		env.Equal(sender, frame.From, "frame.from (%v)", cfg)
		env.NotNil(frame.To, "frame.to (%v)", cfg)
		env.Equal(filtered, *frame.To, "frame.to (%v)", cfg)
		env.NotEmpty(frame.Error, "the skipped frame should carry the filter error (%v)", cfg)
		env.Empty(frame.Calls, "the synthetic top-level frame should have no children (%v)", cfg)
	}

	for _, tracer := range []string{"flatCallTracer", "erc7562Tracer"} {
		var txTrace json.RawMessage
		env.Require(l2rpc.CallContext(env.Ctx, &txTrace, "debug_traceTransaction", delayedTx.Hash(),
			map[string]any{"tracer": tracer}), "debug_traceTransaction with %s", tracer)
		env.NotEmpty(txTrace, "tracer %s returned an empty trace", tracer)
	}

	// The incident surfaced in block-level tracing.
	for _, tracer := range []string{"callTracer", "flatCallTracer", "erc7562Tracer"} {
		var blockTrace []blockTraceEntry
		env.Require(l2rpc.CallContext(env.Ctx, &blockTrace, "debug_traceBlockByNumber",
			rpc.BlockNumber(receipt.BlockNumber.Int64()), map[string]any{"tracer": tracer}),
			"debug_traceBlockByNumber with %s", tracer)
		found := false
		for _, entry := range blockTrace {
			if entry.TxHash != delayedTx.Hash() {
				continue
			}
			found = true
			env.Empty(entry.Error, "tracer %s: the filtered tx entry should carry no error", tracer)
			env.NotEmpty(entry.Result, "tracer %s: the filtered tx entry should have a result", tracer)
		}
		env.True(found, "tracer %s: the block trace should include the filtered tx", tracer)
	}
}

func testRunTraceFilteredTxChainPolicyMessage(env *systest.Env) {
	delayedTx, _ := sequenceOnchainFilteredLegacyDelayedTx(env)
	l2rpc := env.L2.Client.Client()

	var frame callFrame
	env.Require(l2rpc.CallContext(env.Ctx, &frame, "debug_traceTransaction", delayedTx.Hash(),
		map[string]any{"tracer": "callTracer"}))
	env.Equal(state.ChainPolicyRejectionMessage, frame.Error,
		"a filtered delayed tx should trace with the same chain-policy message as an RPC rejection")
}

// callFrame holds the callTracer output fields the scenarios assert on.
type callFrame struct {
	Type  string          `json:"type"`
	From  common.Address  `json:"from"`
	To    *common.Address `json:"to"`
	Error string          `json:"error"`
	Calls []callFrame     `json:"calls"`
}

type blockTraceEntry struct {
	TxHash common.Hash     `json:"txHash"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}
