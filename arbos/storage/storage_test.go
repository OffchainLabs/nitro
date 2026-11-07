// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package storage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"
	"math/rand"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbos/burn"
	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/util/arbmath"
)

func requirePanic(t *testing.T, testCase interface{}, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("panic expected but function exited successfully for test case", testCase)
		}
	}()
	f()
}

func TestStorageBackedBigInt(t *testing.T) {
	sto := NewMemoryBacked(burn.NewSystemBurner(nil, false))
	sbbi := sto.OpenStorageBackedBigInt(0)
	rawSlot := sto.NewSlot(0)

	twoToThe255 := new(big.Int).Lsh(big.NewInt(1), 255)
	maxUint256 := new(big.Int).Sub(twoToThe255, big.NewInt(1))
	minUint256 := new(big.Int).Neg(twoToThe255)
	for _, in := range []*big.Int{
		big.NewInt(0),
		big.NewInt(1),
		big.NewInt(33),
		big.NewInt(31591083),
		big.NewInt(-1),
		big.NewInt(-33),
		big.NewInt(-31591083),
		maxUint256,
		minUint256,
	} {
		err := sbbi.SetChecked(in)
		if err != nil {
			t.Fatal(err)
		}
		rawVal, err := rawSlot.Get()
		if err != nil {
			t.Fatal(err)
		}
		// Verify that our encoding matches geth's signed complement impl
		expectedRawVal := common.BigToHash(arbmath.U256(in))
		if rawVal != expectedRawVal {
			t.Fatal("for input", in, "expected raw value", expectedRawVal, "but got", rawVal)
		}
		gotInverse := math.S256(rawVal.Big())
		if !arbmath.BigEquals(gotInverse, in) {
			t.Fatal("for input", in, "expected raw value", rawVal, "to convert back into input but got", gotInverse)
		}
		out, err := sbbi.Get()
		if err != nil {
			t.Fatal(err)
		}
		if in.Cmp(out) != 0 {
			t.Fatal(in, out, common.BytesToHash(out.Bytes()))
		}

		if in.BitLen() < 200 {
			err = sbbi.Set_preVersion7(in)
			if err != nil {
				t.Fatal(err)
			}
			out, err = sbbi.Get()
			if err != nil {
				t.Fatal(err)
			}
			if new(big.Int).Abs(in).Cmp(out) != 0 {
				t.Fatal(in, out, common.BytesToHash(out.Bytes()))
			}
		}
	}
	for _, in := range []*big.Int{
		new(big.Int).Add(maxUint256, big.NewInt(1)),
		new(big.Int).Sub(minUint256, big.NewInt(1)),
		new(big.Int).Mul(maxUint256, big.NewInt(2)),
		new(big.Int).Mul(minUint256, big.NewInt(2)),
		new(big.Int).Exp(maxUint256, big.NewInt(1025), nil),
		new(big.Int).Exp(minUint256, big.NewInt(1025), nil),
	} {
		requirePanic(t, in, func() {
			_ = sbbi.SetChecked(in)
		})
	}
}

func TestOpenCachedSubStorage(t *testing.T) {
	s := NewMemoryBacked(burn.NewSystemBurner(nil, false))
	var subSpaceIDs [][]byte
	for i := 0; i < 20; i++ {
		subSpaceIDs = append(subSpaceIDs, []byte{byte(rand.Intn(0xff))}) // #nosec G115
	}
	var expectedKeys [][]byte
	for _, subSpaceID := range subSpaceIDs {
		expectedKeys = append(expectedKeys, crypto.Keccak256(s.storageKey, subSpaceID))
	}
	n := len(subSpaceIDs) * 50
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		j := i % len(subSpaceIDs)
		subSpaceID, expectedKey := subSpaceIDs[j], expectedKeys[j]
		wg.Add(1)
		go func(subSpaceID []byte, expectedKey []byte) {
			defer wg.Done()
			<-start
			ss := s.OpenCachedSubStorage(subSpaceID)
			if !bytes.Equal(ss.storageKey, expectedKey) {
				errs <- fmt.Errorf("unexpected storage key, want: %v, have: %v", expectedKey, ss.storageKey)
			}
		}(subSpaceID, expectedKey)
	}
	close(start)
	wg.Wait()
	select {
	case err := <-errs:
		t.Fatal(err)
	default:
	}
}

func TestMapAddressCache(t *testing.T) {
	s := NewMemoryBacked(burn.NewSystemBurner(nil, false))
	var keys []common.Hash
	for i := 0; i < 20; i++ {
		keys = append(keys, common.BytesToHash([]byte{byte(rand.Intn(0xff))})) // #nosec G115
	}
	var expectedMapped []common.Hash
	for _, key := range keys {
		expectedMapped = append(expectedMapped, s.mapAddress(key))
	}
	n := len(keys) * 50
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		j := i % len(keys)
		key, expected := keys[j], expectedMapped[j]
		wg.Add(1)
		go func(key common.Hash, expected common.Hash) {
			defer wg.Done()
			<-start
			mapped := s.mapAddress(key)
			if !bytes.Equal(mapped.Bytes(), expected.Bytes()) {
				errs <- fmt.Errorf("unexpected storage key, want: %v, have: %v", expected, mapped)
			}
		}(key, expected)
	}
	close(start)
	wg.Wait()
	if len(errs) > 0 {
		t.Fatal(<-errs)
	}
}

func TestHashCache(t *testing.T) {
	cache := newHashCache(4)
	first := cache.keccak([]byte{7})
	if !bytes.Equal(first, crypto.Keccak256([]byte{7})) {
		t.Fatalf("cached hash %x differs from keccak", first)
	}
	if second := cache.keccak([]byte{7}); &second[0] != &first[0] {
		t.Fatal("second lookup did not return the cached slice")
	}
	for i := range 10 {
		key := []byte{byte(i), 1} // #nosec G115
		if got := cache.keccak(key); !bytes.Equal(got, crypto.Keccak256(key)) {
			t.Fatalf("key %x: got %x", key, got)
		}
	}
	if got := len(*cache.entries.Load()); got != 4 {
		t.Fatalf("full cache holds %d entries, want 4", got)
	}
	if again := cache.keccak([]byte{7}); &again[0] != &first[0] {
		t.Fatal("full cache dropped an entry")
	}
}

func TestHashCacheConcurrentFill(t *testing.T) {
	cache := newHashCache(16)
	const goroutines = 8
	start := make(chan struct{})
	errs := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := range 500 {
				shared := []byte{byte(i % 8)}                 // #nosec G115
				own := []byte{byte(g), byte(i), byte(i >> 8)} // #nosec G115
				for _, key := range [][]byte{shared, own} {
					if got := cache.keccak(key); !bytes.Equal(got, crypto.Keccak256(key)) {
						errs <- fmt.Errorf("key %x: got %x", key, got)
						return
					}
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	if err, ok := <-errs; ok {
		t.Fatal(err)
	}
	if got := len(*cache.entries.Load()); got != 16 {
		t.Fatalf("cache holds %d entries, want 16", got)
	}
}

func TestSubStorageCachesOnlyStaticKeys(t *testing.T) {
	root := NewMemoryBacked(burn.NewSystemBurner(nil, false))
	root.hashCache = newHashCache(storageKeyCacheSize)
	ticketID := common.HexToHash("0x2a").Bytes()
	cases := []struct {
		name   string
		parent *Storage
		id     []byte
		static bool
	}{
		{"one byte id", root, []byte{1}, true},
		{"empty id", root, nil, true},
		{"two byte id", root, []byte{1, 2}, false},
		{"vector index", root, binary.BigEndian.AppendUint64(nil, 5), false},
		{"ticket id", root, ticketID, false},
		{"address id", root, common.HexToAddress("0x01").Bytes(), false},
		{"child of ticket", root.OpenSubStorage(ticketID), []byte{1}, false},
		{"child of uncached static", root.WithoutCache(), []byte{1}, true},
	}
	constructors := map[string]func(*Storage, []byte) *Storage{
		"OpenCachedSubStorage": (*Storage).OpenCachedSubStorage,
		"OpenSubStorage":       (*Storage).OpenSubStorage,
	}
	for _, c := range cases {
		wantInCache := c.static && c.parent.hashCache != nil
		for constructor, open := range constructors {
			root.hashCache = newHashCache(storageKeyCacheSize)
			child := open(c.parent, c.id)
			if !bytes.Equal(child.storageKey, crypto.Keccak256(c.parent.storageKey, c.id)) {
				t.Fatalf("%s via %s: wrong storage key", c.name, constructor)
			}
			wantsCache := c.static && constructor == "OpenCachedSubStorage"
			if usesCache := child.hashCache != nil; usesCache != wantsCache {
				t.Fatalf("%s via %s: uses hash cache = %v, want %v", c.name, constructor, usesCache, wantsCache)
			}
			entries := *root.hashCache.entries.Load()
			cachedKey, inCache := entries[string(c.parent.storageKey)+string(c.id)]
			if inCache != wantInCache || (inCache && &cachedKey[0] != &child.storageKey[0]) {
				t.Fatalf("%s via %s: storage key taken from the hash cache = %v, want %v", c.name, constructor, inCache, wantInCache)
			}
			if !wantInCache && len(entries) != 0 {
				t.Fatalf("%s via %s: storage key was added to the hash cache", c.name, constructor)
			}
		}
	}
}

func TestMapAddressCachesOnlyLowPages(t *testing.T) {
	s := NewMemoryBacked(burn.NewSystemBurner(nil, false))
	s.hashCache = newHashCache(storageKeyCacheSize)
	uncached := s.WithoutCache()
	cacheSize := func() int { return len(*s.hashCache.entries.Load()) }
	check := func(key common.Hash) {
		if got, want := s.GetStorageSlot(key), uncached.GetStorageSlot(key); got != want {
			t.Fatalf("key %v maps to %v, want %v", key, got, want)
		}
	}
	for _, offset := range []uint64{0, 255, 256, 600, 1023} {
		check(util.UintToHash(offset))
	}
	if got := cacheSize(); got != staticPageCount {
		t.Fatalf("cache holds %d pages, want %d", got, staticPageCount)
	}
	for _, key := range []common.Hash{
		util.UintToHash(1024),
		util.UintToHash(1 << 40),
		common.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000000"),
		crypto.Keccak256Hash([]byte("transaction")),
	} {
		check(key)
	}
	if got := cacheSize(); got != staticPageCount {
		t.Fatalf("cache holds %d pages after high pages, want %d", got, staticPageCount)
	}
}

func TestHashCacheLongKeys(t *testing.T) {
	cache := newHashCache(storageKeyCacheSize)
	first := bytes.Repeat([]byte{1}, stackKeyLength+24)
	second := bytes.Clone(first)
	second[stackKeyLength+8] = 2
	firstHash, secondHash := cache.keccak(first), cache.keccak(second)
	if !bytes.Equal(firstHash, crypto.Keccak256(first)) || !bytes.Equal(secondHash, crypto.Keccak256(second)) {
		t.Fatal("long key hashed incorrectly")
	}
}

func TestHashCacheHitDoesNotAllocate(t *testing.T) {
	root := NewMemoryBacked(burn.NewSystemBurner(nil, false))
	root.hashCache = newHashCache(storageKeyCacheSize)
	id := []byte{1}
	slot := util.UintToHash(3)
	for name, lookup := range map[string]func(){
		"root slot":  func() { root.GetStorageSlot(slot) },
		"child slot": func() { root.OpenCachedSubStorage(id).GetStorageSlot(slot) },
	} {
		lookup()
		if allocs := testing.AllocsPerRun(100, lookup); allocs != 0 {
			t.Fatalf("%s: cache hit made %v allocations, want 0", name, allocs)
		}
	}
}
