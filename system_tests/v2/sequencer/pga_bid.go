// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/containers"
)

const notIncluded = -1

type pgaBid struct {
	sender  string
	tip     uint64 // tip is the effective tip at the basefee the tx was signed against, in wei per gas.
	label   string
	wantPos int // wantPos is the expected position among the burst's txs in block order, or notIncluded.
	tx      *types.Transaction

	seqResult error
	receipt   *types.Receipt
}

type pgaBidOptions struct {
	label    string
	tipCap   *big.Int
	feeCap   *big.Int
	gasPrice *big.Int
	nonce    containers.Option[uint64]
	dataLen  int  // dataLen bytes of zero calldata pad the tx.
	checkTip bool // checkTip verifies the fee fields yield the bid's effective tip; off for invalid-by-design bids.
}

type pgaBidOption func(*pgaBidOptions)

func withLabel(label string) pgaBidOption {
	return func(o *pgaBidOptions) { o.label = label }
}

func withTipCap(tipCap *big.Int) pgaBidOption {
	return func(o *pgaBidOptions) { o.tipCap = tipCap }
}

func withFeeCap(feeCap *big.Int) pgaBidOption {
	return func(o *pgaBidOptions) { o.feeCap = feeCap }
}

// withGasPrice makes the bid a legacy (type 0) tx.
func withGasPrice(gasPrice *big.Int) pgaBidOption {
	return func(o *pgaBidOptions) { o.gasPrice = gasPrice }
}

func withNonce(nonce uint64) pgaBidOption {
	return func(o *pgaBidOptions) { o.nonce = containers.Some(nonce) }
}

func withDataLen(dataLen int) pgaBidOption {
	return func(o *pgaBidOptions) { o.dataLen = dataLen }
}

func withTipCheck(check bool) pgaBidOption {
	return func(o *pgaBidOptions) { o.checkTip = check }
}

func newPGABid(env *systest.Env, sender string, tip uint64, wantPos int, opts ...pgaBidOption) *pgaBid {
	options := pgaBidOptions{checkTip: true}
	for _, opt := range opts {
		opt(&options)
	}
	if !env.L2.Info.HasAccount(sender) {
		env.L2.Info.GenerateAccount(sender)
		env.L2.TransferBalance("Faucet", sender, big.NewInt(params.Ether))
	}
	if options.label == "" {
		options.label = fmt.Sprintf("%s tip %d", sender, tip)
	}
	bid := &pgaBid{sender: sender, tip: tip, label: options.label, wantPos: wantPos}
	bid.tx = signBidTx(env, sender, tip, options)
	return bid
}

func signBidTx(env *systest.Env, sender string, tip uint64, options pgaBidOptions) *types.Transaction {
	info := env.L2.Info.GetInfoWithPrivKey(sender)
	var nonce uint64
	if options.nonce.IsSome() {
		nonce = options.nonce.Unwrap()
	} else {
		nonce = info.Nonce.Add(1) - 1
	}
	baseFee := currentBaseFee(env)
	var tx *types.Transaction
	if options.gasPrice != nil {
		env.True(options.tipCap == nil && options.feeCap == nil, "a legacy bid takes no tip cap or fee cap")
		tx = env.L2.Info.SignTxAs(sender, &types.LegacyTx{
			To:       &info.Address,
			Gas:      env.L2.Info.TransferGas,
			GasPrice: options.gasPrice,
			Value:    common.Big1,
			Nonce:    nonce,
			Data:     make([]byte, options.dataLen),
		})
	} else {
		tipCap := options.tipCap
		if tipCap == nil {
			tipCap = new(big.Int).SetUint64(tip)
		}
		feeCap := options.feeCap
		if feeCap == nil {
			feeCap = generousFeeCap(baseFee, tip)
		}
		tx = env.L2.Info.SignTxAs(sender, &types.DynamicFeeTx{
			To:        &info.Address,
			Gas:       env.L2.Info.TransferGas,
			GasTipCap: tipCap,
			GasFeeCap: feeCap,
			Value:     common.Big1,
			Nonce:     nonce,
			Data:      make([]byte, options.dataLen),
		})
	}
	if options.checkTip {
		effectiveTip, err := tx.EffectiveGasTip(baseFee)
		env.Require(err, "effective tip of %s", options.label)
		env.EqualBig(new(big.Int).SetUint64(tip), effectiveTip, "%s bid fee fields disagree with tip", options.label)
	}
	return tx
}

// The exact-size bid is a snapshot.
const (
	exactSizeTip     = 1000
	exactSizeDataLen = 1885
)

var exactSizeFeeCap = big.NewInt(10 * params.GWei)

// newExactSizePGABid builds a bid whose signed tx size is exactly smallBlockDataBudget,
// pinning the strict > in the sequencer's size checks.
func newExactSizePGABid(env *systest.Env, wantPos int) *pgaBid {
	bid := newPGABid(env, "Exact", exactSizeTip, wantPos,
		withTipCap(big.NewInt(exactSizeTip)),
		withFeeCap(exactSizeFeeCap),
		withDataLen(exactSizeDataLen))
	env.Equal(smallBlockDataBudget, txSize(bid.tx),
		"the exact-size tx bytes changed; adjust exactSizeDataLen by the difference")
	return bid
}

// txSize mirrors the sequencer's queueItem.txSize computation.
func txSize(tx *types.Transaction) int {
	return int(tx.Size()) // #nosec G115
}

// generousFeeCap keeps the effective tip equal to the tip cap despite basefee drift.
func generousFeeCap(baseFee *big.Int, tip uint64) *big.Int {
	return new(big.Int).Add(new(big.Int).Mul(baseFee, big.NewInt(4)), new(big.Int).SetUint64(tip))
}

func enqueueAndSequence(env *systest.Env, bids []*pgaBid, whileParked ...func()) {
	sequencer := env.L2.Internals().Exec.Sequencer
	sequencer.Pause()
	// Submissions block until sequenced, so the burst needs concurrent senders.
	var wg sync.WaitGroup
	defer func() {
		sequencer.Activate()
		wg.Wait() // Workers return once env.Ctx dies, so Wait cannot hang
		env.Require(env.Ctx.Err(), "burst interrupted")
	}()
	enqueueParked(env, bids, &wg)
	for _, step := range whileParked {
		step()
	}
}

func rejectWhileParked(env *systest.Env, bid *pgaBid) {
	env.True(!env.L2.Internals().Exec.Sequencer.IsActive(), "sequencer still active")
	bid.seqResult = env.L2.Client.SendTransaction(env.Ctx, bid.tx)
	env.NotNil(bid.seqResult, "bid %s was admitted by the paused sequencer", bid.label)
}

// Admission only learns the strategy from a block creation attempt, and the attempt that
// includes SetCollectTips still ran under FIFO, so one more block is needed.
func requirePGAAdmission(env *systest.Env) {
	env.L2.TransferBalance("Faucet", "Faucet", common.Big1)
	env.Equal("PGA", env.L2.Internals().Exec.Sequencer.OrderingStrategyForTesting(), "tx admission is not running under PGA")
}

// enqueueParked submits the bids to the paused sequencer, whose queue must start empty. The
// submissions run on the wait group; the caller waits on it after resuming the sequencer.
func enqueueParked(env *systest.Env, bids []*pgaBid, wg *sync.WaitGroup) {
	sequencer := env.L2.Internals().Exec.Sequencer
	env.Zero(sequencer.QueuedTxCount(), "sequencer queue is not empty")
	env.True(!sequencer.IsActive(), "sequencer still active")
	for i, bid := range bids {
		done := make(chan struct{})
		wg.Go(func() {
			defer close(done)
			bid.seqResult = env.L2.Client.SendTransaction(env.Ctx, bid.tx)
		})
		isDone := func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		}
		// Wait for each tx to reach the queue before sending the next, pinning the queue order.
		env.WaitFor(fmt.Sprintf("%d txs in the sequencer queue", i+1), func() bool {
			return isDone() || sequencer.QueuedTxCount() >= i+1
		})
		if isDone() {
			env.True(false, "bid %s left the paused sequencer with result %v instead of staying in the queue", bid.label, bid.seqResult)
		}
	}
}

func requireIncluded(env *systest.Env, bids []*pgaBid) {
	for _, bid := range bids {
		env.Require(bid.seqResult, "bid %s", bid.label)
		bid.receipt = env.L2.Succeeds(bid.tx, nil)
	}
}

func requireSameBlock(env *systest.Env, bids []*pgaBid) *big.Int {
	block := bids[0].receipt.BlockNumber
	for _, bid := range bids[1:] {
		env.EqualBig(block, bid.receipt.BlockNumber, "burst split across blocks: %s", describeInclusions(bids))
	}
	return block
}

func requireBlockOrder(env *systest.Env, bids []*pgaBid) {
	wantOrder := make([]int, len(bids))
	for i := range wantOrder {
		wantOrder[i] = notIncluded
	}
	for i, bid := range bids {
		env.True(bid.wantPos >= 0 && bid.wantPos < len(bids), "bid %s expects position %d out of %d", bid.label, bid.wantPos, len(bids))
		if other := wantOrder[bid.wantPos]; other != notIncluded {
			env.True(false, "bids %s and %s both expect position %d", bids[other].label, bid.label, bid.wantPos)
		}
		wantOrder[bid.wantPos] = i
	}
	env.Equal(wantOrder, inclusionOrder(bids), "block order: %s", describeInclusions(bids))
}

func requireNoReceipt(env *systest.Env, bid *pgaBid) {
	env.Equal(notIncluded, bid.wantPos, "bid %s is expected in a block", bid.label)
	env.NotNil(bid.seqResult, "bid %s was sequenced, so it may still get a receipt", bid.label)
	env.L2.RequireNoReceipt(bid.tx)
}

func requirePaidTips(env *systest.Env, bids []*pgaBid, baseFee *big.Int) {
	for _, bid := range bids {
		requirePaidTip(env, bid.receipt, baseFee, bid.tip)
	}
}

func requirePaidTip(env *systest.Env, receipt *types.Receipt, baseFee *big.Int, tip uint64) {
	want := new(big.Int).Add(baseFee, new(big.Int).SetUint64(tip))
	env.EqualBig(want, receipt.EffectiveGasPrice, "effective gas price for tip %d", tip)
}

func inclusionOrder(bids []*pgaBid) []int {
	order := make([]int, len(bids))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		ra, rb := bids[order[a]].receipt, bids[order[b]].receipt
		if cmp := ra.BlockNumber.Cmp(rb.BlockNumber); cmp != 0 {
			return cmp < 0
		}
		return ra.TransactionIndex < rb.TransactionIndex
	})
	return order
}

func describeInclusions(bids []*pgaBid) string {
	var out []string
	for _, i := range inclusionOrder(bids) {
		out = append(out, fmt.Sprintf("[block %v tx %d %s]", bids[i].receipt.BlockNumber, bids[i].receipt.TransactionIndex, bids[i].label))
	}
	return strings.Join(out, " ")
}
