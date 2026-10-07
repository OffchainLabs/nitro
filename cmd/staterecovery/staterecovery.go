// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package staterecovery

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/triedb"
	"github.com/ethereum/go-ethereum/triedb/hashdb"
)

func RecreateMissingStates(ctx context.Context, executionDB ethdb.Database, bc *core.BlockChain, cacheConfig *core.BlockChainConfig, startBlock uint64) error {
	start := time.Now()
	currentHeader := bc.CurrentBlock()
	if currentHeader == nil {
		return fmt.Errorf("current header is nil")
	}
	target := currentHeader.Number.Uint64()
	current := startBlock
	genesis := bc.Config().ArbitrumChainParams.GenesisBlockNum
	if current < genesis+1 {
		current = genesis + 1
		log.Warn("recreate-missing-states-from before genesis+1, starting from genesis+1", "configured", startBlock, "override", current)
	}
	previousBlock := bc.GetBlockByNumber(current - 1)
	if previousBlock == nil {
		return fmt.Errorf("start block parent is missing, parent block number: %d", current-1)
	}

	if cacheConfig.StateScheme == rawdb.PathScheme {
		return fmt.Errorf("recreating missing states, which is supposed to only run in archive mode, is not supported with path scheme")
	}

	hashConfig := *hashdb.Defaults
	hashConfig.CleanCacheSize = cacheConfig.TrieCleanLimit * 1024 * 1024
	trieConfig := &triedb.Config{
		Preimages: false,
		HashDB:    &hashConfig,
	}

	database := state.NewDatabase(triedb.NewDatabase(executionDB, trieConfig), nil)
	defer database.TrieDB().Close()
	previousState, err := state.New(previousBlock.Root(), database)
	if err != nil {
		return fmt.Errorf("state of start block parent is missing: %w", err)
	}
	// we don't need to reference states with `trie.Database.Reference` here, because:
	// * either the state nodes will be read from disk and then cached in cleans cache
	// * or they will be recreated, saved to disk and then also cached in cleans cache
	logged := time.Unix(0, 0)
	recreated := 0
	for {
		currentBlock := bc.GetBlockByNumber(current)
		if currentBlock == nil {
			break
		}
		if time.Since(logged) > 1*time.Minute {
			// #nosec G115
			log.Info("Recreating missing states", "block", current, "target", target, "remaining", int64(target)-int64(current), "elapsed", time.Since(start), "recreated", recreated)
			logged = time.Now()
		}
		currentState, err := state.New(currentBlock.Root(), database)
		if err != nil {
			_, err := bc.Processor().Process(ctx, currentBlock, previousState, nil, nil, vm.Config{}, nil)
			if err != nil {
				return fmt.Errorf("processing block %d failed: %w", current, err)
			}
			arbosVersion := types.DeserializeHeaderExtraInformation(currentBlock.Header()).ArbOSFormatVersion
			rules := bc.Config().Rules(currentBlock.Number(), currentBlock.Difficulty().Sign() == 0, currentBlock.Time(), arbosVersion)
			root, err := previousState.Commit(rules, current)
			if err != nil {
				return fmt.Errorf("StateDB commit failed, number %d root %v: %w", current, currentBlock.Root(), err)
			}
			if root.Cmp(currentBlock.Root()) != 0 {
				return fmt.Errorf("reached different state root after processing block %d, have %v, want %v", current, root, currentBlock.Root())
			}
			// commit to disk
			err = database.TrieDB().Commit(root, false)
			if err != nil {
				return fmt.Errorf("TrieDB commit failed, number %d root %v: %w", current, root, err)
			}
			currentState, err = state.New(currentBlock.Root(), database)
			if err != nil {
				return fmt.Errorf("state reset after block %d failed: %w", current, err)
			}
			recreated++
		}
		current++
		previousState = currentState
	}
	log.Info("Finished recreating missing states", "elapsed", time.Since(start), "recreated", recreated)
	return nil
}
