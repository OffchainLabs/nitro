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
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"

	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
)

// stubEthAPI backs an in-proc eth namespace so handle methods run against a
// scripted chain: sent txs mine instantly into one block each.
type stubEthAPI struct {
	mu       sync.Mutex
	head     uint64
	nonce    hexutil.Uint64
	sends    int
	refuse   error
	receipts map[common.Hash]*types.Receipt
}

func (s *stubEthAPI) mint(hash common.Hash, status uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.head++
	s.receipts[hash] = &types.Receipt{
		Type:              types.DynamicFeeTxType,
		Status:            status,
		CumulativeGasUsed: 21000,
		GasUsed:           21000,
		TxHash:            hash,
		BlockHash:         common.BigToHash(new(big.Int).SetUint64(s.head)),
		BlockNumber:       new(big.Int).SetUint64(s.head),
		Logs:              []*types.Log{},
	}
}

func (s *stubEthAPI) GetTransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.receipts[hash], nil
}

func (s *stubEthAPI) GetBlockByNumber(ctx context.Context, num rpc.BlockNumber, full bool) (*types.Header, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &types.Header{
		Number:     new(big.Int).SetUint64(s.head),
		Difficulty: big.NewInt(0),
	}, nil
}

func (s *stubEthAPI) SendRawTransaction(ctx context.Context, input hexutil.Bytes) error {
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(input); err != nil {
		return err
	}
	s.mu.Lock()
	s.sends++
	refuse := s.refuse
	s.mu.Unlock()
	if refuse != nil {
		return refuse
	}
	s.mint(tx.Hash(), types.ReceiptStatusSuccessful)
	return nil
}

func (s *stubEthAPI) BlockNumber() hexutil.Uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return hexutil.Uint64(s.head)
}

func (s *stubEthAPI) GetTransactionCount(ctx context.Context, addr common.Address, blk rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	return s.nonce, nil
}

func newStubHandle(t *testing.T, api *stubEthAPI) *ChainHandle {
	t.Helper()
	api.receipts = map[common.Hash]*types.Receipt{}
	srv := rpc.NewServer()
	if err := srv.RegisterName("eth", api); err != nil {
		t.Fatalf("RegisterName: %v", err)
	}
	t.Cleanup(srv.Stop)
	client := ethclient.NewClient(rpc.DialInProc(srv))
	t.Cleanup(client.Close)
	return &ChainHandle{
		Client: client,
		Info:   arbtest.NewArbTestInfo(t, big.NewInt(412346)),
		e:      newEnv(t, t.Context(), Spec{}),
		name:   "stub",
	}
}

func TestHandleHeaderByNumber(t *testing.T) {
	api := &stubEthAPI{head: 7}
	h := newStubHandle(t, api)
	if got := h.HeaderByNumber(nil).Number.Uint64(); got != 7 {
		t.Fatalf("head = %d, want 7", got)
	}
}

func TestHandlePendingNonceAt(t *testing.T) {
	api := &stubEthAPI{nonce: 42}
	h := newStubHandle(t, api)
	if got := h.PendingNonceAt(common.Address{}); got != 42 {
		t.Fatalf("nonce = %d, want 42", got)
	}
}

func TestHandleWaitForTx(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	tx := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
	api.mint(tx.Hash(), types.ReceiptStatusSuccessful)
	receipt, err := h.WaitForTx(tx, time.Second)
	if err != nil {
		t.Fatalf("WaitForTx: %v", err)
	}
	if receipt.TxHash != tx.Hash() {
		t.Fatalf("receipt hash = %s, want %s", receipt.TxHash, tx.Hash())
	}

	missing := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
	if _, err := h.WaitForTx(missing, 50*time.Millisecond); err == nil {
		t.Fatal("want timeout error for a tx that never mines")
	}
}

func TestHandleWaitForReceipt(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	tx := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
	api.mint(tx.Hash(), types.ReceiptStatusFailed)
	if got := h.WaitForReceipt(tx.Hash()).TxHash; got != tx.Hash() {
		t.Fatalf("receipt hash = %s, want %s", got, tx.Hash())
	}
}

func TestHandleEnsureTxFailed(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	tx := h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
	api.mint(tx.Hash(), types.ReceiptStatusFailed)
	if got := h.EnsureTxFailed(tx).Status; got != types.ReceiptStatusFailed {
		t.Fatalf("status = %d, want failed", got)
	}
}

func TestHandleAdvanceBlocks(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	h.AdvanceBlocks(3)
	if api.sends != 3 || api.head != 3 {
		t.Fatalf("sends = %d, head = %d, want 3, 3", api.sends, api.head)
	}
}

func TestHandleSendWaitTestTransactions(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	txs := []*types.Transaction{
		h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil),
		h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil),
	}
	receipts := h.SendWaitTestTransactions(txs)
	if len(receipts) != 2 || api.sends != 2 {
		t.Fatalf("receipts = %d, sends = %d, want 2, 2", len(receipts), api.sends)
	}
	for i, r := range receipts {
		if r.TxHash != txs[i].Hash() {
			t.Fatalf("receipt %d hash = %s, want %s", i, r.TxHash, txs[i].Hash())
		}
	}
}

func TestL2HandleStopRunsOnce(t *testing.T) {
	var calls int
	h := &L2Handle{ChainHandle: ChainHandle{e: &Env{t: t, Ctx: context.Background()}}, stop: func() { calls++ }}
	h.Stop()
	h.Stop()
	if calls != 1 {
		t.Fatalf("stop ran %d times, want 1", calls)
	}
}

func TestL2HandleStopAfterTeardownIsDropped(t *testing.T) {
	tb := &recordingT{}
	e := &Env{t: tb, Ctx: context.Background()}
	e.wait(context.Background())
	var calls int
	h := &L2Handle{ChainHandle: ChainHandle{e: e}, stop: func() { calls++ }}

	reached := false
	runIsolated(func() {
		h.Stop()
		reached = true
	})

	if reached || calls != 0 {
		t.Fatalf("Stop after teardown returned = %v and stopped %d time(s), want neither", reached, calls)
	}
	if tb.errCount() != 0 {
		t.Fatalf("dropping a post-teardown Stop must not report, got %v", tb.errors)
	}
}

func TestL2HandleStopAfterTeardownOnAStoppedNodeReturns(t *testing.T) {
	e := &Env{t: &recordingT{}, Ctx: context.Background()}
	e.wait(context.Background())
	h := &L2Handle{ChainHandle: ChainHandle{e: e}}

	reached := false
	runIsolated(func() {
		h.Stop()
		reached = true
	})

	if !reached {
		t.Fatal("Stop on a stopped node must return after teardown, so a late cleanup runs to its end")
	}
}

func TestRestartRejectsInMemoryDatabases(t *testing.T) {
	h := &L2Handle{
		ChainHandle: ChainHandle{e: &Env{}, name: "l2"},
		boot:        &nodeBoot{stackCfg: &node.Config{DBEngine: env.MemoryDB}},
	}
	if err := h.restartable(); err == nil || !strings.Contains(err.Error(), "in-memory") {
		t.Fatalf("restartable = %v, want the in-memory error", err)
	}
}

// failuresOf runs fn with h on a recording env and returns the failures fn reported.
func failuresOf(h *ChainHandle, fn func()) []string {
	tb := &recordingT{}
	saved := h.e
	h.e = newEnv(tb, context.Background(), Spec{})
	defer func() { h.e = saved }()
	runIsolated(fn)
	return tb.errors
}

func faucetNonce(h *ChainHandle) uint64 {
	return h.Info.GetInfoWithPrivKey("Faucet").Nonce.Load()
}

func transferTx(h *ChainHandle) *types.Transaction {
	return h.Info.PrepareTx("Faucet", "Faucet", h.Info.TransferGas, common.Big1, nil)
}

func TestHandleBlockNumber(t *testing.T) {
	h := newStubHandle(t, &stubEthAPI{head: 9})
	if got := h.BlockNumber(); got != 9 {
		t.Fatalf("block number = %d, want 9", got)
	}
}

func TestHandleCallOptsUseScenarioContext(t *testing.T) {
	h := newStubHandle(t, &stubEthAPI{})
	if got := h.CallOpts().Context; got != h.e.Ctx {
		t.Fatalf("call opts context = %v, want the scenario's", got)
	}
}

func TestHandleSend(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	tx := transferTx(h)
	if got := h.Send(tx).TxHash; got != tx.Hash() || api.sends != 1 {
		t.Fatalf("receipt hash = %s, sends = %d, want %s, 1", got, api.sends, tx.Hash())
	}
}

func TestHandleSendFailsOnRefusal(t *testing.T) {
	api := &stubEthAPI{refuse: errors.New("nonce too low")}
	h := newStubHandle(t, api)
	tx := transferTx(h)
	if errs := failuresOf(h, func() { h.Send(tx) }); len(errs) != 1 || !strings.Contains(errs[0], "nonce too low") {
		t.Fatalf("failures = %q, want the refusal", errs)
	}
}

func TestHandleSendAll(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	txs := []*types.Transaction{
		transferTx(h),
		transferTx(h),
	}
	receipts := h.SendAll(txs)
	if len(receipts) != 2 || api.sends != 2 {
		t.Fatalf("receipts = %d, sends = %d, want 2, 2", len(receipts), api.sends)
	}
	for i, r := range receipts {
		if r.TxHash != txs[i].Hash() {
			t.Fatalf("receipt %d hash = %s, want %s", i, r.TxHash, txs[i].Hash())
		}
	}
}

func TestHandleTrySendRollsBackNonceOnRefusal(t *testing.T) {
	api := &stubEthAPI{refuse: core.ErrInsufficientFunds}
	h := newStubHandle(t, api)
	tx := transferTx(h)
	if err := h.TrySend(tx); err == nil || !strings.Contains(err.Error(), core.ErrInsufficientFunds.Error()) {
		t.Fatalf("TrySend = %v, want the refusal", err)
	}
	if got := faucetNonce(h); got != tx.Nonce() {
		t.Fatalf("next nonce = %d, want %d", got, tx.Nonce())
	}
}

func TestHandleTrySendKeepsLaterNonce(t *testing.T) {
	api := &stubEthAPI{refuse: core.ErrInsufficientFunds}
	h := newStubHandle(t, api)
	tx := transferTx(h)
	transferTx(h)
	if err := h.TrySend(tx); err == nil {
		t.Fatal("TrySend succeeded, want the refusal")
	}
	if got := faucetNonce(h); got != tx.Nonce()+2 {
		t.Fatalf("next nonce = %d, want %d", got, tx.Nonce()+2)
	}
}

func TestHandleTrySendKeepsNonceStillInUse(t *testing.T) {
	for _, answer := range []error{
		context.DeadlineExceeded,
		txpool.ErrAlreadyKnown,
		fmt.Errorf("%w: next nonce 3, tx nonce 1", core.ErrNonceTooLow),
		txpool.ErrReplaceUnderpriced,
	} {
		h := newStubHandle(t, &stubEthAPI{refuse: answer})
		tx := transferTx(h)
		if err := h.TrySend(tx); err == nil {
			t.Fatalf("TrySend succeeded, want %q", answer)
		}
		if got := faucetNonce(h); got != tx.Nonce()+1 {
			t.Fatalf("after %q, next nonce = %d, want %d", answer, got, tx.Nonce()+1)
		}
	}
}

func TestHandleTrySendKeepsNonceWhenContextEnds(t *testing.T) {
	h := newStubHandle(t, &stubEthAPI{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.e = newEnv(t, ctx, Spec{})
	tx := transferTx(h)
	if err := h.TrySend(tx); !errors.Is(err, context.Canceled) {
		t.Fatalf("TrySend = %v, want context.Canceled", err)
	}
	if got := faucetNonce(h); got != tx.Nonce()+1 {
		t.Fatalf("next nonce = %d, want %d", got, tx.Nonce()+1)
	}
}

func TestHandleSucceeds(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	tx := transferTx(h)
	api.mint(tx.Hash(), types.ReceiptStatusSuccessful)
	if got := h.Succeeds(tx, nil).TxHash; got != tx.Hash() {
		t.Fatalf("receipt hash = %s, want %s", got, tx.Hash())
	}

	reverted := transferTx(h)
	api.mint(reverted.Hash(), types.ReceiptStatusFailed)
	for name, fn := range map[string]func(){
		"send error": func() { h.Succeeds(tx, errors.New("send failed")) },
		"nil tx":     func() { h.Succeeds(nil, nil) },
		"reverted":   func() { h.Succeeds(reverted, nil) },
	} {
		if errs := failuresOf(h, fn); len(errs) != 1 {
			t.Fatalf("%s: failures = %q, want 1", name, errs)
		}
	}
}

func TestHandleReverts(t *testing.T) {
	api := &stubEthAPI{}
	h := newStubHandle(t, api)
	tx := transferTx(h)
	api.mint(tx.Hash(), types.ReceiptStatusFailed)
	if got := h.Reverts(tx, nil).Status; got != types.ReceiptStatusFailed {
		t.Fatalf("status = %d, want failed", got)
	}

	succeeded := transferTx(h)
	api.mint(succeeded.Hash(), types.ReceiptStatusSuccessful)
	for name, fn := range map[string]func(){
		"send error": func() { h.Reverts(tx, errors.New("send failed")) },
		"nil tx":     func() { h.Reverts(nil, nil) },
		"succeeded":  func() { h.Reverts(succeeded, nil) },
	} {
		if errs := failuresOf(h, fn); len(errs) != 1 {
			t.Fatalf("%s: failures = %q, want 1", name, errs)
		}
	}
}

func TestBind(t *testing.T) {
	h := newStubHandle(t, &stubEthAPI{})
	addr := common.HexToAddress("0x64")
	var gotAddr common.Address
	var gotBackend bind.ContractBackend
	contract := Bind(h, func(a common.Address, b bind.ContractBackend) (*int, error) {
		gotAddr, gotBackend = a, b
		return new(int), nil
	}, addr)
	if contract == nil || gotAddr != addr || gotBackend != bind.ContractBackend(h.Client) {
		t.Fatalf("Bind = %v with address %v and backend %v, want a contract at %v on the handle's client", contract, gotAddr, gotBackend, addr)
	}

	errs := failuresOf(h, func() {
		Bind(h, func(common.Address, bind.ContractBackend) (*int, error) { return nil, errors.New("no ABI") }, addr)
	})
	if len(errs) != 1 || !strings.Contains(errs[0], "no ABI") {
		t.Fatalf("failures = %q, want the constructor's error", errs)
	}
}

func TestRestartRejectsTheL2UnderAnL3(t *testing.T) {
	h := &L2Handle{
		ChainHandle: ChainHandle{e: &Env{}, name: "l2"},
		boot:        &nodeBoot{stackCfg: &node.Config{}},
		parentOfL3:  true,
	}
	if err := h.restartable(); err == nil || !strings.Contains(err.Error(), "WithL3") {
		t.Fatalf("restartable = %v, want the WithL3 error", err)
	}
}
