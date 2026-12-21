// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"bytes"
	"context"
	"fmt"
	"math/big"

	"github.com/google/go-cmp/cmp"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	// debug_trace* finds a named tracer only if its package is imported.
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/util/arbmath"
)

type PrestateAccount struct {
	Balance *hexutil.Big                `json:"balance,omitempty"`
	Code    hexutil.Bytes               `json:"code,omitempty"`
	Nonce   *uint64                     `json:"nonce,omitempty"`
	Storage map[common.Hash]common.Hash `json:"storage,omitempty"`
}

type PrestateTrace struct {
	Post map[common.Address]*PrestateAccount `json:"post"`
	Pre  map[common.Address]*PrestateAccount `json:"pre"`
}

type blockTraceResult struct {
	Result PrestateTrace `json:"result"`
	TxHash common.Hash   `json:"txHash"`
	Error  string        `json:"error"`
}

type accountDump struct {
	Balance       *big.Int
	Nonce         uint64
	Code          []byte
	HashedStorage map[common.Hash]common.Hash
}

type stateDump map[common.Hash]*accountDump

var bigIntComparer = cmp.Comparer(func(x, y *big.Int) bool { return x.Cmp(y) == 0 })

var prestateDiffConfig = map[string]any{
	"tracer":       "prestateTracer",
	"tracerConfig": map[string]any{"diffMode": true},
}

func TracePrestateDiff(ctx context.Context, client rpc.ClientInterface, txHash common.Hash) (PrestateTrace, error) {
	var result PrestateTrace
	err := client.CallContext(ctx, &result, "debug_traceTransaction", txHash, prestateDiffConfig)
	return result, err
}

// CheckPrestateTracer returns an error unless applying each block's prestateTracer
// diffs to the state after block 1 reproduces the state after every later block.
func CheckPrestateTracer(ctx context.Context, bc *core.BlockChain, client rpc.ClientInterface) error {
	head := bc.CurrentBlock().Number.Uint64()
	running, err := dumpState(bc, 1)
	if err != nil {
		return err
	}
	for block := uint64(2); block <= head; block++ {
		var traces []blockTraceResult
		// #nosec G115
		if err := client.CallContext(ctx, &traces, "debug_traceBlockByNumber", rpc.BlockNumber(block), prestateDiffConfig); err != nil {
			return fmt.Errorf("trace block %d: %w", block, err)
		}
		for i, trace := range traces {
			if err := applyPrestateTrace(running, i, trace); err != nil {
				return fmt.Errorf("block %d: %w", block, err)
			}
		}
		expected, err := dumpState(bc, block)
		if err != nil {
			return err
		}
		if diff := cmp.Diff(expected, running, bigIntComparer); diff != "" {
			return fmt.Errorf("state mismatch at block %d:\n%s", block, diff)
		}
	}
	return nil
}

// applyPrestateTrace checks the i-th transaction's trace against running and
// then applies its post state to running.
func applyPrestateTrace(running stateDump, i int, trace blockTraceResult) error {
	if trace.Error != "" {
		return fmt.Errorf("tracer returned error for tx %s: %s", trace.TxHash, trace.Error)
	}
	for addr, contents := range trace.Result.Pre {
		hashedAddr := crypto.Keccak256Hash(addr.Bytes())
		runningAccount := running[hashedAddr]
		if runningAccount == nil {
			return fmt.Errorf("account %s not found in previous state", addr)
		}
		if contents.Balance == nil {
			return fmt.Errorf("balance of account %s was nil in prestate tracer", addr)
		}
		if !arbmath.BigEquals(contents.Balance.ToInt(), runningAccount.Balance) {
			return fmt.Errorf("balance of account %s was %v but tracer shows %v", addr, runningAccount.Balance, contents.Balance.ToInt())
		}
		// That just means zero nonce has been serialized to nil
		if contents.Nonce == nil && runningAccount.Nonce != 0 {
			return fmt.Errorf("nonce of account %s was nil in prestate tracer", addr)
		}
		if contents.Nonce != nil && *contents.Nonce != runningAccount.Nonce {
			return fmt.Errorf("nonce of account %s was %d but tracer shows %d", addr, runningAccount.Nonce, *contents.Nonce)
		}
		if !bytes.Equal(contents.Code, runningAccount.Code) {
			return fmt.Errorf("code of account %s was incorrect in prestate tracer", addr)
		}
		accountPostTrace, accountInPost := trace.Result.Post[addr]
		for key, val := range contents.Storage {
			hashedKey := crypto.Keccak256Hash(key.Bytes())
			previousVal := runningAccount.HashedStorage[hashedKey]
			if i > 2 && val != previousVal {
				return fmt.Errorf("account %s storage key %s was %s but tracer shows %s", addr, key, previousVal, val)
			}
			if accountInPost {
				if _, storageInPost := accountPostTrace.Storage[key]; !storageInPost {
					// This slot was deleted
					delete(runningAccount.HashedStorage, hashedKey)
				}
			}
		}
		if !accountInPost {
			// This account was deleted
			delete(running, hashedAddr)
		}
	}

	for addr, contents := range trace.Result.Post {
		hashedAddr := crypto.Keccak256Hash(addr.Bytes())
		runningAccount, hadAccount := running[hashedAddr]
		preTrace, inPre := trace.Result.Pre[addr]
		if !hadAccount {
			runningAccount = &accountDump{HashedStorage: make(map[common.Hash]common.Hash)}
			running[hashedAddr] = runningAccount
		} else if !inPre {
			return fmt.Errorf("account %s was not in tracer prestate but was in state", addr)
		}
		if contents.Balance != nil {
			runningAccount.Balance = contents.Balance.ToInt()
		} else {
			runningAccount.Balance = new(big.Int)
		}
		if contents.Nonce != nil {
			runningAccount.Nonce = *contents.Nonce
		}
		if len(contents.Code) != 0 {
			runningAccount.Code = contents.Code
		}
		for key, val := range contents.Storage {
			hashedKey := crypto.Keccak256Hash(key.Bytes())
			if inPre {
				if _, hadPreStorage := preTrace.Storage[key]; !hadPreStorage && runningAccount.HashedStorage[hashedKey] != (common.Hash{}) {
					return fmt.Errorf("account %s storage key %s was in state but not in prestate tracer", addr, key)
				}
			}
			runningAccount.HashedStorage[hashedKey] = val
		}
	}
	return nil
}

// This uses the trie iterator to dump the state at a given block number.
// Ideally we'd use debug_dumpBlock, but it has a limit of 256 accounts,
// and we don't support configuring preimage storage which is necessary for it.
func dumpState(bc *core.BlockChain, blockNumber uint64) (stateDump, error) {
	block := bc.GetBlockByNumber(blockNumber)
	if block == nil {
		return nil, fmt.Errorf("block %d not found", blockNumber)
	}
	sdb, err := bc.StateAt(block.Root(), block.Number(), block.Time())
	if err != nil {
		return nil, err
	}
	tr, err := trie.New(trie.TrieID(block.Root()), sdb.Database().TrieDB())
	if err != nil {
		return nil, err
	}
	trieIt, err := tr.NodeIterator(nil)
	if err != nil {
		return nil, err
	}
	it := trie.NewIterator(trieIt)
	dump := make(stateDump)
	for it.Next() {
		var data types.StateAccount
		if err := rlp.DecodeBytes(it.Value, &data); err != nil {
			return nil, err
		}
		acct := &accountDump{
			Balance:       data.Balance.ToBig(),
			Nonce:         data.Nonce,
			HashedStorage: make(map[common.Hash]common.Hash),
		}
		addrHash := common.BytesToHash(it.Key)
		dump[addrHash] = acct
		if len(data.CodeHash) > 0 {
			codeHash := common.BytesToHash(data.CodeHash)
			if codeHash != types.EmptyCodeHash {
				acct.Code = sdb.Reader().Code(common.Address{}, codeHash)
			}
		}
		if data.Root == types.EmptyRootHash {
			continue
		}
		storageTrie, err := trie.NewStateTrie(trie.StorageTrieID(block.Root(), addrHash, data.Root), sdb.Database().TrieDB())
		if err != nil {
			return nil, err
		}
		storageNodes, err := storageTrie.NodeIterator(nil)
		if err != nil {
			return nil, err
		}
		storageIt := trie.NewIterator(storageNodes)
		for storageIt.Next() {
			_, value, _, err := rlp.Split(storageIt.Value)
			if err != nil {
				return nil, err
			}
			acct.HashedStorage[common.BytesToHash(storageIt.Key)] = common.BytesToHash(value)
		}
		if storageIt.Err != nil {
			return nil, fmt.Errorf("storage of account %s at block %d: %w", addrHash, blockNumber, storageIt.Err)
		}
	}
	if it.Err != nil {
		return nil, fmt.Errorf("accounts at block %d: %w", blockNumber, it.Err)
	}
	return dump, nil
}
