// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package gethexec

import (
	"errors"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/txpool"
	"github.com/ethereum/go-ethereum/core/types"
)

var testPendingSender = common.HexToAddress("0x1234")

func makePendingTx(nonce uint64, tipCap, feeCap int64) *types.Transaction {
	return types.NewTx(&types.DynamicFeeTx{
		Nonce:     nonce,
		GasTipCap: big.NewInt(tipCap),
		GasFeeCap: big.NewInt(feeCap),
		Gas:       21000,
	})
}

func mustAdmit(t *testing.T, set *pendingTxs, sender common.Address, tx *types.Transaction, strategy orderingStrategy) func() {
	t.Helper()
	release, err := set.admit(sender, tx, strategy)
	if err != nil {
		t.Fatalf("admit(%s) = %v, want nil", tx.Hash(), err)
	}
	return release
}

func TestPendingTxsRejectsSameHash(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	tx := makePendingTx(0, 1, 100)
	mustAdmit(t, set, testPendingSender, tx, orderingStrategyFIFO)
	for _, strategy := range []orderingStrategy{orderingStrategyUninitialized, orderingStrategyFIFO, orderingStrategyPGA} {
		if _, err := set.admit(testPendingSender, tx, strategy); !errors.Is(err, txpool.ErrAlreadyKnown) {
			t.Errorf("admit(same hash, %s) = %v, want ErrAlreadyKnown", strategy, err)
		}
		if _, err := set.admit(testPendingSender, makePendingTx(0, 1, 100), strategy); !errors.Is(err, txpool.ErrAlreadyKnown) {
			t.Errorf("admit(same hash, new object, %s) = %v, want ErrAlreadyKnown", strategy, err)
		}
	}
	if set.len() != 1 {
		t.Errorf("len() = %d, want 1", set.len())
	}
}

func TestPendingTxsRejectsSameNonceOutsidePGA(t *testing.T) {
	for _, strategy := range []orderingStrategy{orderingStrategyUninitialized, orderingStrategyFIFO} {
		set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
		mustAdmit(t, set, testPendingSender, makePendingTx(0, 1, 100), strategy)
		if _, err := set.admit(testPendingSender, makePendingTx(0, 1000, 100000), strategy); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
			t.Errorf("admit(second, %s) = %v, want ErrReplaceUnderpriced", strategy, err)
		}
	}
}

func TestPendingTxsRejectsUnderpricedReplacement(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	mustAdmit(t, set, testPendingSender, makePendingTx(0, 10, 100), orderingStrategyPGA)
	if _, err := set.admit(testPendingSender, makePendingTx(0, 10, 109), orderingStrategyPGA); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
		t.Errorf("admit(second) = %v, want ErrReplaceUnderpriced", err)
	}
}

func TestPendingTxsReplacesWithFeeBump(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	releaseFirst := mustAdmit(t, set, testPendingSender, makePendingTx(0, 10, 100), orderingStrategyPGA)
	second := makePendingTx(0, 11, 110)
	releaseSecond := mustAdmit(t, set, testPendingSender, second, orderingStrategyPGA)
	if set.len() != 1 {
		t.Fatalf("len() after replacement = %d, want 1", set.len())
	}

	releaseFirst()
	if set.len() != 1 {
		t.Fatalf("len() after releasing the replaced tx = %d, want 1", set.len())
	}
	if _, err := set.admit(testPendingSender, second, orderingStrategyPGA); !errors.Is(err, txpool.ErrAlreadyKnown) {
		t.Errorf("admit(second again) = %v, want ErrAlreadyKnown", err)
	}
	releaseSecond()
	if set.len() != 0 {
		t.Errorf("len() after releasing the replacement = %d, want 0", set.len())
	}
}

func TestPendingTxsReplacementReleasedBeforeReplaced(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	first := makePendingTx(0, 10, 100)
	releaseFirst := mustAdmit(t, set, testPendingSender, first, orderingStrategyPGA)
	second := makePendingTx(0, 11, 110)
	releaseSecond := mustAdmit(t, set, testPendingSender, second, orderingStrategyPGA)

	releaseSecond()
	if set.len() != 1 {
		t.Fatalf("len() after releasing the replacement = %d, want 1", set.len())
	}
	if _, err := set.admit(testPendingSender, first, orderingStrategyPGA); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
		t.Errorf("admit(first again) = %v, want ErrReplaceUnderpriced", err)
	}
	if _, err := set.admit(testPendingSender, makePendingTx(0, 10, 100), orderingStrategyFIFO); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
		t.Errorf("admit(third, FIFO) = %v, want ErrReplaceUnderpriced", err)
	}
	if _, err := set.admit(testPendingSender, second, orderingStrategyPGA); !errors.Is(err, txpool.ErrAlreadyKnown) {
		t.Errorf("admit(second again) = %v, want ErrAlreadyKnown", err)
	}
	releaseThird := mustAdmit(t, set, testPendingSender, makePendingTx(0, 13, 121), orderingStrategyPGA)

	releaseFirst()
	if set.len() != 1 {
		t.Fatalf("len() after releasing the replaced tx = %d, want 1", set.len())
	}
	releaseThird()
	if set.len() != 0 {
		t.Errorf("len() after releasing every holder = %d, want 0", set.len())
	}
}

func TestPendingTxsReleaseFreesNonce(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	release := mustAdmit(t, set, testPendingSender, makePendingTx(0, 1, 100), orderingStrategyFIFO)
	release()
	mustAdmit(t, set, testPendingSender, makePendingTx(0, 1, 100), orderingStrategyFIFO)
}

func TestPendingTxsKeysBySenderAndNonce(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	tx := makePendingTx(0, 1, 100)
	mustAdmit(t, set, testPendingSender, tx, orderingStrategyFIFO)
	mustAdmit(t, set, testPendingSender, makePendingTx(1, 1, 100), orderingStrategyFIFO)
	mustAdmit(t, set, common.HexToAddress("0x5678"), tx, orderingStrategyFIFO)
	if set.len() != 3 {
		t.Errorf("len() = %d, want 3", set.len())
	}
}

func TestPendingTxsAdmitEntryReportsTakenSlot(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	first := makePendingTx(0, 1, 100)
	releaseFirst := mustAdmit(t, set, testPendingSender, first, orderingStrategyFIFO)
	key := addressAndNonce{testPendingSender, 0}
	release, latest, _, _, err := set.admitEntry(key, makePendingTx(0, 2, 200), latestHashes{}, orderingStrategyFIFO)
	if release != nil || latest != first || err != nil { // lint:allow-pointer-comparison
		t.Fatalf("admitEntry(taken) = (release %v, latest %v, err %v), want (nil, first, nil)", release != nil, latest, err)
	}
	releaseFirst()
	if set.len() != 0 {
		t.Errorf("len() after releasing the only holder = %d, want 0", set.len())
	}
}

func TestPendingTxsAdmitEntryInsertsFreedSlot(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	key := addressAndNonce{testPendingSender, 0}
	freed, tx := makePendingTx(0, 1, 100), makePendingTx(0, 2, 200)
	hashes := latestHashes{latest: freed, latestHash: freed.Hash(), txHash: tx.Hash()}
	release, latest, count, countChanged, err := set.admitEntry(key, tx, hashes, orderingStrategyFIFO)
	if release == nil || latest != nil || count != 1 || !countChanged || err != nil {
		t.Fatalf("admitEntry(freed) = (release %v, latest %v, count %d, countChanged %v, err %v), want (non-nil, nil, 1, true, nil)", release != nil, latest, count, countChanged, err)
	}
	release()
	if set.len() != 0 {
		t.Errorf("len() after release = %d, want 0", set.len())
	}
}

func TestPendingTxsAdmitEntryRetriesChangedSlot(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	first := makePendingTx(0, 1, 100)
	mustAdmit(t, set, testPendingSender, first, orderingStrategyFIFO)()
	third := makePendingTx(0, 3, 300)
	releaseThird := mustAdmit(t, set, testPendingSender, third, orderingStrategyFIFO)
	key := addressAndNonce{testPendingSender, 0}
	tx := makePendingTx(0, 2, 200)
	hashes := latestHashes{latest: first, latestHash: first.Hash(), txHash: tx.Hash()}
	release, latest, _, _, err := set.admitEntry(key, tx, hashes, orderingStrategyFIFO)
	if release != nil || latest != third || err != nil { // lint:allow-pointer-comparison
		t.Fatalf("admitEntry(changed) = (release %v, latest %v, err %v), want (nil, third, nil)", release != nil, latest, err)
	}
	releaseThird()
	if set.len() != 0 {
		t.Errorf("len() after releasing the only holder = %d, want 0", set.len())
	}
}

func TestPendingTxsAdmitEntryRetriesReplacedSlot(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	first := makePendingTx(0, 10, 100)
	releaseFirst := mustAdmit(t, set, testPendingSender, first, orderingStrategyPGA)
	second := makePendingTx(0, 11, 110)
	releaseSecond := mustAdmit(t, set, testPendingSender, second, orderingStrategyPGA)
	key := addressAndNonce{testPendingSender, 0}
	bumpedOverFirst := makePendingTx(0, 11, 111)
	hashes := latestHashes{latest: first, latestHash: first.Hash(), txHash: bumpedOverFirst.Hash()}
	release, latest, _, _, err := set.admitEntry(key, bumpedOverFirst, hashes, orderingStrategyPGA)
	if release != nil || latest != second || err != nil { // lint:allow-pointer-comparison
		t.Fatalf("admitEntry(stale latest) = (release %v, latest %v, err %v), want (nil, second, nil)", release != nil, latest, err)
	}
	hashes = latestHashes{latest: second, latestHash: second.Hash(), txHash: bumpedOverFirst.Hash()}
	if _, _, _, _, err := set.admitEntry(key, bumpedOverFirst, hashes, orderingStrategyPGA); !errors.Is(err, txpool.ErrReplaceUnderpriced) {
		t.Errorf("admitEntry(current latest) = %v, want ErrReplaceUnderpriced", err)
	}
	releaseFirst()
	releaseSecond()
	if set.len() != 0 {
		t.Errorf("len() after releasing every holder = %d, want 0", set.len())
	}
}

func TestPendingTxsAdmitConcurrentSameNonce(t *testing.T) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := range 500 {
				tip := int64(10 * (1 + (worker*500+i)%5))
				release, err := set.admit(testPendingSender, makePendingTx(0, tip, tip*10), orderingStrategyPGA)
				if (release == nil) == (err == nil) {
					t.Errorf("admit() = (release %v, err %v), want exactly one of them", release != nil, err)
					return
				}
				if release != nil {
					release()
				}
			}
		})
	}
	wg.Wait()
	if set.len() != 0 {
		t.Errorf("len() after every release = %d, want 0", set.len())
	}
}

func TestIsFeeBumped(t *testing.T) {
	type fees struct{ tip, feeCap int64 }
	tests := []struct {
		name        string
		old         fees
		replacement fees
		want        bool
	}{
		{"identical", fees{10, 100}, fees{10, 100}, false},
		{"only tip bumped", fees{10, 100}, fees{11, 100}, false},
		{"only fee cap bumped", fees{10, 100}, fees{10, 110}, false},
		{"both bumped below threshold", fees{10, 100}, fees{11, 109}, false},
		{"tip below threshold", fees{100, 100}, fees{105, 200}, false},
		{"fee cap below threshold", fees{100, 100}, fees{200, 105}, false},
		{"both bumped at threshold", fees{10, 100}, fees{11, 110}, true},
		{"both bumped above threshold", fees{10, 100}, fees{20, 200}, true},
		{"lower fees", fees{10, 100}, fees{5, 50}, false},
		{"zero tip bumped to one wei", fees{0, 100}, fees{1, 110}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := makePendingTx(0, tt.old.tip, tt.old.feeCap)
			replacement := makePendingTx(0, tt.replacement.tip, tt.replacement.feeCap)
			if got := isFeeBumped(old, replacement, 10); got != tt.want {
				t.Errorf("isFeeBumped() = %v, want %v", got, tt.want)
			}
		})
	}
}

func BenchmarkPendingTxsAdmitResubmitLargeTx(b *testing.B) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	data := make([]byte, 36*1024)
	makeLargeTx := func() *types.Transaction {
		return types.NewTx(&types.DynamicFeeTx{
			Nonce:     0,
			GasTipCap: big.NewInt(1),
			GasFeeCap: big.NewInt(100),
			Gas:       21000,
			Data:      data,
		})
	}
	if _, err := set.admit(testPendingSender, makeLargeTx(), orderingStrategyFIFO); err != nil {
		b.Fatalf("admit(first) = %v, want nil", err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := set.admit(testPendingSender, makeLargeTx(), orderingStrategyFIFO); !errors.Is(err, txpool.ErrAlreadyKnown) {
				b.Errorf("admit(resubmit) = %v, want ErrAlreadyKnown", err)
			}
		}
	})
}

func BenchmarkPendingTxsAdmitFreshLargeTx(b *testing.B) {
	set := newPendingTxs(DefaultPGAConfig.MinPriorityFeePercentBumpToReplace)
	data := make([]byte, 94*1024)
	var nonce atomic.Uint64
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			tx := types.NewTx(&types.DynamicFeeTx{
				Nonce:     nonce.Add(1),
				GasTipCap: big.NewInt(1),
				GasFeeCap: big.NewInt(100),
				Gas:       21000,
				Data:      data,
			})
			release, err := set.admit(testPendingSender, tx, orderingStrategyFIFO)
			if err != nil {
				b.Errorf("admit(fresh) = %v, want nil", err)
				continue
			}
			release()
		}
	})
}
