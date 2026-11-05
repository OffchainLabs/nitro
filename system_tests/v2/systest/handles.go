// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/johannesboyne/gofakes3"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm/program"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// ChainHandle is the client+info surface shared by every layer (L1, L2). Its
// methods use env.Ctx, so they stop once the scenario fails or times out.
type ChainHandle struct {
	// Default in-process client (via stack.Attach). Always populated.
	Client *ethclient.Client
	// Info carries the chain's test accounts and deployed contract addresses.
	Info *arbtest.BlockchainTestInfo

	e    *Env
	name string
}

func (c *ChainHandle) TransactOpts(name string) bind.TransactOpts {
	return c.Info.GetDefaultTransactOpts(name, c.e.Ctx)
}

func (c *ChainHandle) BalanceAt(addr common.Address) *big.Int {
	c.e.t.Helper()
	bal, err := c.Client.BalanceAt(c.e.Ctx, addr, nil)
	c.e.Require(err, "%s BalanceAt %v", c.name, addr)
	return bal
}

func (c *ChainHandle) BalanceAtBlock(addr common.Address, blockNumber *big.Int) *big.Int {
	c.e.t.Helper()
	bal, err := c.Client.BalanceAt(c.e.Ctx, addr, blockNumber)
	c.e.Require(err, "%s BalanceAt %v block %v", c.name, addr, blockNumber)
	return bal
}

func (c *ChainHandle) ChainID() *big.Int {
	c.e.t.Helper()
	id, err := c.Client.ChainID(c.e.Ctx)
	c.e.Require(err, "%s ChainID", c.name)
	return id
}

func (c *ChainHandle) HeaderByNumber(number *big.Int) *types.Header {
	c.e.t.Helper()
	header, err := c.Client.HeaderByNumber(c.e.Ctx, number)
	c.e.Require(err, "%s HeaderByNumber %v", c.name, number)
	return header
}

func (c *ChainHandle) PendingNonceAt(addr common.Address) uint64 {
	c.e.t.Helper()
	nonce, err := c.Client.PendingNonceAt(c.e.Ctx, addr)
	c.e.Require(err, "%s PendingNonceAt %v", c.name, addr)
	return nonce
}

func (c *ChainHandle) CodeAt(addr common.Address, blockNumber *big.Int) []byte {
	c.e.t.Helper()
	code, err := c.Client.CodeAt(c.e.Ctx, addr, blockNumber)
	c.e.Require(err, "%s CodeAt %v", c.name, addr)
	return code
}

func (c *ChainHandle) CallContract(msg ethereum.CallMsg, blockNumber *big.Int) []byte {
	c.e.t.Helper()
	ret, err := c.Client.CallContract(c.e.Ctx, msg, blockNumber)
	c.e.Require(err, "%s CallContract", c.name)
	return ret
}

func (c *ChainHandle) EstimateGas(msg ethereum.CallMsg) uint64 {
	c.e.t.Helper()
	gas, err := c.Client.EstimateGas(c.e.Ctx, msg)
	c.e.Require(err, "%s EstimateGas", c.name)
	return gas
}

func (c *ChainHandle) BlockNumber() uint64 {
	c.e.t.Helper()
	n, err := c.Client.BlockNumber(c.e.Ctx)
	c.e.Require(err, "%s BlockNumber", c.name)
	return n
}

// CallOpts returns call options under the scenario's context, so a call ends with the scenario.
func (c *ChainHandle) CallOpts() *bind.CallOpts {
	return &bind.CallOpts{Context: c.e.Ctx}
}

// Send sends a prepared tx and requires it to succeed.
func (c *ChainHandle) Send(tx *types.Transaction) *types.Receipt {
	c.e.t.Helper()
	c.e.Require(c.Client.SendTransaction(c.e.Ctx, tx), "%s send tx", c.name)
	return c.Succeeds(tx, nil)
}

// SendAll sends every tx, then requires each to succeed.
func (c *ChainHandle) SendAll(txs []*types.Transaction) []*types.Receipt {
	c.e.t.Helper()
	for _, tx := range txs {
		c.e.Require(c.Client.SendTransaction(c.e.Ctx, tx), "%s send tx", c.name)
	}
	receipts := make([]*types.Receipt, 0, len(txs))
	for _, tx := range txs {
		receipts = append(receipts, c.Succeeds(tx, nil))
	}
	return receipts
}

// TrySend sends tx and returns the node's answer without waiting for inclusion.
// When the node refuses tx, TrySend gives tx's nonce back to the sender in Info,
// unless a later tx already took the next nonce or the refusal leaves that nonce in use.
func (c *ChainHandle) TrySend(tx *types.Transaction) error {
	err := c.Client.SendTransaction(c.e.Ctx, tx)
	var answered rpc.Error
	if errors.As(err, &answered) && !nonceStillInUse(err) {
		c.rollBackNonce(tx)
	}
	return err
}

// nonceStillInUse reports whether a node's refusal leaves tx's nonce taken, by tx
// itself after a queue timeout or as a pooled duplicate, or by another tx.
func nonceStillInUse(err error) bool {
	for _, inUse := range []error{context.DeadlineExceeded, txpool.ErrAlreadyKnown, core.ErrNonceTooLow, txpool.ErrReplaceUnderpriced} {
		if strings.Contains(err.Error(), inUse.Error()) {
			return true
		}
	}
	return false
}

func (c *ChainHandle) rollBackNonce(tx *types.Transaction) {
	sender, err := types.Sender(c.Info.Signer, tx)
	if err != nil {
		return
	}
	for _, account := range c.Info.CopyAccounts() {
		if account.Address == sender {
			account.Nonce.CompareAndSwap(tx.Nonce()+1, tx.Nonce())
			return
		}
	}
}

// Succeeds requires a sent tx to succeed and returns its receipt. err is the
// send's error, so a binding call's two results pass straight in, as in
// env.L2.Succeeds(owner.SetL1PricePerUnit(&opts, price)). A tx sent another way passes nil.
func (c *ChainHandle) Succeeds(tx *types.Transaction, err error) *types.Receipt {
	c.e.t.Helper()
	c.requireSent(tx, err)
	receipt, err := ensureTxSucceeded(c.e.Ctx, c.Client, tx)
	c.e.Require(err, "%s Succeeds", c.name)
	return receipt
}

// Reverts requires a sent tx to be mined and revert, with err as in Succeeds.
func (c *ChainHandle) Reverts(tx *types.Transaction, err error) *types.Receipt {
	c.e.t.Helper()
	c.requireSent(tx, err)
	receipt, err := waitForReceipt(c.e.Ctx, c.Client, tx.Hash())
	c.e.Require(err, "%s Reverts wait tx %s", c.name, tx.Hash())
	c.e.Equal(types.ReceiptStatusFailed, receipt.Status, "%s transaction %s unexpectedly succeeded", c.name, tx.Hash())
	return receipt
}

func (c *ChainHandle) requireSent(tx *types.Transaction, err error) {
	c.e.t.Helper()
	c.e.Require(err, "%s send tx", c.name)
	c.e.NotNil(tx, "%s: no tx to wait for", c.name)
}

// Chain is a chain handle that Bind binds a contract on. Its method is unexported
// so that only the harness's handles satisfy it.
type Chain interface{ chain() *ChainHandle }

func (c *ChainHandle) chain() *ChainHandle { return c }

// Bind binds a generated contract at addr on chain, failing the scenario on
// error, as in systest.Bind(env.L2, precompilesgen.NewArbOwner, types.ArbOwnerAddress).
func Bind[T any](chain Chain, newContract func(common.Address, bind.ContractBackend) (*T, error), addr common.Address) *T {
	c := chain.chain()
	c.e.t.Helper()
	contract, err := newContract(addr, c.Client)
	c.e.Require(err, "%s bind %T at %v", c.name, contract, addr)
	return contract
}

// EnsureTxSucceeded polls until tx is included on this chain and fails the test
// if tx reverted.
//
// Deprecated: Use Send to send tx and wait for it, or Succeeds(tx, nil) for a tx already sent.
func (c *ChainHandle) EnsureTxSucceeded(tx *types.Transaction) *types.Receipt {
	c.e.t.Helper()
	return c.Succeeds(tx, nil)
}

// SendTx submits tx to this chain, failing the test if the send is rejected.
//
// Deprecated: Use Send to send tx and wait for success, or env.Require(h.TrySend(tx)) to send without waiting.
func (c *ChainHandle) SendTx(tx *types.Transaction) {
	c.e.t.Helper()
	c.e.Require(c.TrySend(tx), "%s send tx", c.name)
}

// DeployCode deploys code as a contract's runtime code and returns its address.
func (c *ChainHandle) DeployCode(from string, code []byte) common.Address {
	c.e.t.Helper()
	initCode := program.New().ReturnViaCodeCopy(code).Bytes()
	gas := c.EstimateGas(ethereum.CallMsg{From: c.Info.GetAddress(from), Data: initCode})
	// The padding absorbs a parent-chain price update between estimate and inclusion.
	tx := c.Info.PrepareTxTo(from, nil, gas+gas/5, nil, initCode)
	return c.Send(tx).ContractAddress
}

// EnsureTxFailed waits for tx to be mined and fails the test unless it reverted.
//
// Deprecated: Use Reverts(tx, nil), or Reverts(tx, h.TrySend(tx)) to send tx too.
func (c *ChainHandle) EnsureTxFailed(tx *types.Transaction) *types.Receipt {
	c.e.t.Helper()
	return c.Reverts(tx, nil)
}

// WaitForTx waits for tx's receipt with no success checks.
//
// Deprecated: Use WaitForReceipt(tx.Hash()), which fails the scenario instead
// of returning an error.
func (c *ChainHandle) WaitForTx(tx *types.Transaction, timeout time.Duration) (*types.Receipt, error) {
	ctx, cancel := context.WithTimeout(c.e.Ctx, timeout)
	defer cancel()
	return waitForReceipt(ctx, c.Client, tx.Hash())
}

// WaitForReceipt waits for the receipt of a tx known only by its hash, failing
// the test if the scenario ends first. It doesn't check the receipt's status.
func (c *ChainHandle) WaitForReceipt(hash common.Hash) *types.Receipt {
	c.e.t.Helper()
	receipt, err := waitForReceipt(c.e.Ctx, c.Client, hash)
	c.e.Require(err, "%s WaitForReceipt %s", c.name, hash)
	return receipt
}

// RequireNoReceipt waits for tx indexing to settle, then fails the test if tx has a receipt.
func (c *ChainHandle) RequireNoReceipt(tx *types.Transaction) {
	c.e.t.Helper()
	// A node at genesis holds no tx, and its tx indexer reports indexing until a later head arrives.
	if c.BlockNumber() == 0 {
		return
	}
	var err error
	c.e.Require(c.e.await(waitSpec{
		node: c.name,
		desc: "tx indexing to settle",
		check: func() (bool, string, error) {
			_, err = c.Client.TransactionReceipt(c.e.Ctx, tx.Hash())
			return !IsTxIndexing(err), "", nil
		},
	}))
	c.e.True(errors.Is(err, ethereum.NotFound), "%s tx %s has a receipt (err %v)", c.name, tx.Hash(), err)
}

// AdvanceBlocks emits n no-op Faucet self-transfers, waiting each to mine.
func (c *ChainHandle) AdvanceBlocks(n int) {
	c.e.t.Helper()
	for range n {
		tx := c.Info.PrepareTx("Faucet", "Faucet", c.Info.TransferGas, common.Big1, nil)
		c.Send(tx)
	}
}

// advanceBlock mines one block via a no-op Faucet self-transfer without
// failing the test, so polling loops keep their own error reporting.
func (c *ChainHandle) advanceBlock(ctx context.Context) error {
	tx := c.Info.PrepareTx("Faucet", "Faucet", c.Info.TransferGas, common.Big1, nil)
	if err := c.Client.SendTransaction(ctx, tx); err != nil {
		return err
	}
	_, err := ensureTxSucceeded(ctx, c.Client, tx)
	return err
}

// TransferBalance sends amount from->to and waits for success.
func (c *ChainHandle) TransferBalance(from, to string, amount *big.Int) (*types.Transaction, *types.Receipt) {
	c.e.t.Helper()
	tx := c.Info.PrepareTx(from, to, c.Info.TransferGas, amount, nil)
	return tx, c.Send(tx)
}

// SendWaitTestTransactions submits all txs, then waits for each.
//
// Deprecated: Use SendAll.
func (c *ChainHandle) SendWaitTestTransactions(txs []*types.Transaction) []*types.Receipt {
	c.e.t.Helper()
	return c.SendAll(txs)
}

// L2Handle is the live L2 client. Internals reaches the node's geth objects
// for a test that needs them.
type L2Handle struct {
	ChainHandle

	// HTTP / WS clients populated when the stack exposes those endpoints.
	// Nil if endpoints aren't configured.
	HTTPClient *ethclient.Client
	WSClient   *ethclient.Client

	// Scenarios reach stack and execNode only through Internals, so a geth-specific read is searchable.
	stack     *node.Node
	execNode  *gethexec.ExecutionNode
	consensus *arbnode.Node

	addressFilter gofakes3.Backend

	// boot is nil on the external follower.
	boot *nodeBoot
	// externalCfg holds the external follower's config. That node doesn't have a `boot` to read
	// it from.
	externalCfg *NodeConfig

	stopMu sync.Mutex
	// stop is nil while the node isn't running.
	stop func()
	// unstarted is true for a StartsLater follower until its Start.
	unstarted bool

	parentOfL3 bool
}

// Stop shuts the node down and leaves its data directory and the parent chain in
// place. Stop does nothing on a stopped node. A goroutine still using the node's
// clients gets errors that fail the scenario. A Stop still running after two
// minutes, or at Ctx's deadline (30 seconds past it in an env.Cleanup), fails the
// scenario and leaks the node.
func (h *L2Handle) Stop() {
	h.e.t.Helper()
	h.stopMu.Lock()
	defer h.stopMu.Unlock()
	stop := h.stop
	if stop == nil {
		return
	}
	// guarded drops a Stop called after env.wait, because its failure could reach a finished test.
	h.e.guarded(func() {})
	// Clearing stop first keeps teardown off a node whose Stop hung.
	h.stop = nil
	// Restart must not boot over a data directory a hung or panicked stop may
	// still hold.
	if !h.e.boundedStop(fmt.Sprintf("%s.Stop in %q", h.name, h.e.Spec.Name), stop) {
		h.e.guarded(h.e.t.FailNow)
	}
}

// stopNode is Stop without its bound, for callers that bound the stop themselves.
func (h *L2Handle) stopNode() {
	h.stopMu.Lock()
	defer h.stopMu.Unlock()
	if h.stop != nil {
		h.stop()
		h.stop = nil
	}
}

func (h *L2Handle) stopped() bool {
	h.stopMu.Lock()
	defer h.stopMu.Unlock()
	return h.stop == nil
}

// HTTPEndpoint returns this node's HTTP RPC URL. It fails the scenario in a test
// without WithRPCEndpoints, and on the external follower, whose execution client
// serves its RPC.
func (h *L2Handle) HTTPEndpoint() string {
	h.e.t.Helper()
	h.e.True(h.e.Spec.ExposeRPC, "%s HTTP endpoint requested; register the test with systest.WithRPCEndpoints()", h.name)
	h.e.NotNil(h.boot, "%s runs on an external execution client, whose HTTP endpoint the harness doesn't expose", h.name)
	return h.stack.HTTPEndpoint()
}

// Internals returns the node's in-process objects. Calling it on an external execution
// client fails the scenario, because that client has no in-process execution node.
func (h *L2Handle) Internals() NodeInternals {
	h.e.t.Helper()
	return NodeInternals{Stack: h.stack, Exec: h.gethExec()}
}

// NodeInternals holds the geth-specific objects behind an L2 node.
type NodeInternals struct {
	Stack *node.Node
	Exec  *gethexec.ExecutionNode
}

// gethExec returns the node's in-process execution node. Calling it on an external execution
// client fails the scenario, because that client has no in-process execution node.
func (h *L2Handle) gethExec() *gethexec.ExecutionNode {
	h.e.t.Helper()
	h.e.NotNil(h.boot, "%s runs on an external execution client, not the in-process geth client", h.name)
	return h.execNode
}

// Consensus returns the node's in-process consensus node, for what no method covers. Unlike
// Internals, Consensus works on every execution client.
func (h *L2Handle) Consensus() *arbnode.Node {
	return h.consensus
}

// FeedURL returns the URL of this node's sequencer feed. It fails the scenario
// when the node's feed output is off.
func (h *L2Handle) FeedURL() string {
	h.e.t.Helper()
	h.e.NotNil(h.consensus.BroadcastServer, "%s feed URL requested, but its feed output is off", h.name)
	return fmt.Sprintf("ws://%s/feed", h.consensus.BroadcastServer.ListenerAddr())
}

// Config returns a copy of the configuration that this node runs with, whose `Stack`
// shares its slices with the node's. `Exec` is nil on an external execution client.
func (h *L2Handle) Config() NodeConfig {
	src := h.externalCfg
	if h.boot != nil {
		src = &NodeConfig{Node: h.boot.nodeCfg, Exec: h.boot.execCfg, Stack: h.boot.stackCfg, Rollup: h.boot.addresses}
	}
	// gob can't encode node.Config's p2p nodes, so the stack config's copy is shallow.
	stack := *src.Stack
	c := NodeConfig{Node: cloneConfig(src.Node), Stack: &stack, Rollup: cloneRollup(src.Rollup)}
	if src.Exec != nil {
		c.Exec = cloneConfig(src.Exec)
	}
	return c
}

// ParentChainFaults returns the injector for this node's parent-chain faults. It
// fails the scenario unless the node declared ParentChainFaults.
func (h *L2Handle) ParentChainFaults() *ParentChainFaultInjector {
	h.e.t.Helper()
	h.e.True(h.boot != nil && h.boot.faults != nil, "%s didn't declare ParentChainFaults", h.name)
	return h.boot.faults
}

// arbSysVersionOffset is what ArbSys adds to the ArbOS version it reports.
const arbSysVersionOffset = 55

// ArbOSVersion reads the chain's current ArbOS version through ArbSys, which every
// execution client serves. env.InitialArbOSVersion is the version the chain started on.
func (h *L2Handle) ArbOSVersion() uint64 {
	h.e.t.Helper()
	version, err := Bind(h, precompilesgen.NewArbSys, types.ArbSysAddress).ArbOSVersion(h.CallOpts())
	h.e.Require(err, "%s ArbOSVersion", h.name)
	return version.Uint64() - arbSysVersionOffset
}

// L1Handle is the live parent-chain client for tests that drive L1 directly
// (delayed inbox, deposits, reorgs).
type L1Handle struct {
	ChainHandle

	miner *externall1.MiningClient
	// rollup is the deployed rollup, where every L2 node's NodeConfig.Rollup starts.
	rollup *chaininfo.RollupAddresses

	httpURL string
}

// HTTPEndpoint returns the parent chain's HTTP RPC URL. It fails the scenario
// unless the test registered with WithL1(OverHTTP()).
func (h *L1Handle) HTTPEndpoint() string {
	h.e.t.Helper()
	h.e.True(h.httpURL != "", "L1 HTTP endpoint requested; register the test with systest.WithL1(systest.OverHTTP())")
	return h.httpURL
}

// l1DelayBlocks is how many parent-chain blocks to mine so a delayed-inbox
// message clears its delay and gets sequenced.
const l1DelayBlocks = 30

// DelayedInbox binds the deployed Inbox contract on this chain.
func (h *L1Handle) DelayedInbox() *bridgegen.Inbox {
	h.e.t.Helper()
	inbox, err := bridgegen.NewInbox(h.Info.GetAddress("Inbox"), h.Client)
	h.e.Require(err, "NewInbox")
	return inbox
}

// SequencerInbox binds the deployed SequencerInbox contract on this chain.
func (h *L1Handle) SequencerInbox() *bridgegen.SequencerInbox {
	h.e.t.Helper()
	seqInbox, err := bridgegen.NewSequencerInbox(h.Info.GetAddress("SequencerInbox"), h.Client)
	h.e.Require(err, "NewSequencerInbox")
	return seqInbox
}

// WaitForDelayBlocks commits enough empty blocks to release pending
// delayed-inbox messages.
func (h *L1Handle) WaitForDelayBlocks() {
	h.e.t.Helper()
	h.AdvanceBlocks(l1DelayBlocks)
}
