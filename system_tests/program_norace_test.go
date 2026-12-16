// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
// race detection makes things slow and miss timeouts
//go:build !race

package arbtest

import (
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/colors"
)

func blockIsEmpty(block *types.Block) bool {
	for _, tx := range block.Transactions() {
		if tx.Type() != types.ArbitrumInternalTxType {
			return false
		}
	}
	return true
}

func nonEmptyBlockHeight(t *testing.T, builder *NodeBuilder) uint64 {
	latestBlock, err := builder.L2.Client.BlockByNumber(builder.ctx, nil)
	Require(t, err)
	for blockIsEmpty(latestBlock) {
		prior := arbmath.BigSubByUint(latestBlock.Number(), 1)
		latestBlock, err = builder.L2.Client.BlockByNumber(builder.ctx, prior)
		Require(t, err)
	}
	return latestBlock.NumberU64()
}

// used in program test
func validateBlocks(
	t *testing.T, start uint64, jit bool, builder *NodeBuilder,
) {
	t.Helper()
	if jit || start == 0 {
		start = 1
	}

	blockHeight := nonEmptyBlockHeight(t, builder)
	blocks := []uint64{}
	for i := start; i <= blockHeight; i++ {
		blocks = append(blocks, i)
	}
	validateBlockRange(t, blocks, jit, builder)
}

// used in program test
func validateBlockRange(
	t *testing.T, blocks []uint64, jit bool,
	builder *NodeBuilder,
) {
	ctx := builder.ctx

	// validate everything
	if jit {
		blockHeight := nonEmptyBlockHeight(t, builder)
		blocks = []uint64{}
		for i := uint64(1); i <= blockHeight; i++ {
			blocks = append(blocks, i)
		}
	}

	waitForSequencer(t, builder, arbmath.MaxInt(blocks...))

	success := true
	wasmModuleRoot := currentRootModule(t)
	for _, block := range blocks {
		// no classic data, so block numbers are message indicies
		inboxPos := arbutil.MessageIndex(block)

		now := time.Now()
		correct, _, err := builder.L2.ConsensusNode.StatelessBlockValidator.ValidateResult(
			ctx, inboxPos, false, wasmModuleRoot,
		)
		Require(t, err, "block", block)
		passed := formatTime(time.Since(now))
		if correct {
			colors.PrintMint("yay!! we validated block ", block, " in ", passed)
		} else {
			colors.PrintRed("failed to validate block ", block, " in ", passed)
		}
		success = success && correct
	}
	if !success {
		Fatal(t)
	}
}
