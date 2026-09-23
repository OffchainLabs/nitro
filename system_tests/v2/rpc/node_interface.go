// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package rpc

import (
	"encoding/hex"
	"math/big"
	"math/rand"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/solgen/go/node_interfacegen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/merkletree"
)

var nodeInterfaceTests = []systest.Scenario{
	systest.Test(testRunL2BlockRangeForL1, systest.WithL1()),
	systest.Test(testRunOutboxProofs),
}

// blockRangeTransfers is how many L2 transfers to send before querying the
// block ranges, enough to spread L2 blocks over several L1 blocks.
const blockRangeTransfers = 200

func testRunL2BlockRangeForL1(env *systest.Env) {
	recipient := util.RemapL1Address(env.L1.Info.GetAddress("User"))
	for range blockRangeTransfers {
		tx := env.L2.Info.PrepareTxTo("Owner", &recipient, env.L2.Info.TransferGas, big.NewInt(1e18), nil)
		env.L2.SendTx(tx)
		env.L2.EnsureTxSucceeded(tx)
	}

	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err, "NewNodeInterface")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	latestL2, err := env.L2.Client.BlockNumber(env.Ctx)
	env.Require(err, "BlockNumber")

	l1BlockNums := map[uint64]*[2]uint64{}
	for l2BlockNum := uint64(0); l2BlockNum <= latestL2; l2BlockNum++ {
		l1BlockNum, err := nodeInterface.BlockL1Num(callOpts, l2BlockNum)
		env.Require(err, "BlockL1Num for L2 block %d", l2BlockNum)
		if _, ok := l1BlockNums[l1BlockNum]; !ok {
			l1BlockNums[l1BlockNum] = &[2]uint64{l2BlockNum, l2BlockNum}
		}
		l1BlockNums[l1BlockNum][1] = l2BlockNum
	}

	for l1BlockNum, expected := range l1BlockNums {
		rng, err := nodeInterface.L2BlockRangeForL1(callOpts, l1BlockNum)
		env.Require(err, "L2BlockRangeForL1 for L1 block %d", l1BlockNum)
		if rng.FirstBlock == expected[0] && rng.LastBlock == expected[1] {
			continue
		}
		// The chain keeps producing L2 blocks after latestL2 was read, which
		// extends the newest L1 block's range past what was recorded.
		lastBlockL1Num, err := nodeInterface.BlockL1Num(callOpts, rng.LastBlock)
		env.Require(err, "BlockL1Num for L2 block %d", rng.LastBlock)
		env.True(lastBlockL1Num == l1BlockNum && rng.LastBlock >= expected[1] && rng.FirstBlock == expected[0],
			"L2BlockRangeForL1(%d) = (%d %d) want (%d %d)", l1BlockNum, rng.FirstBlock, rng.LastBlock, expected[0], expected[1])
	}

	_, err = nodeInterface.L2BlockRangeForL1(callOpts, 1e5)
	env.True(err != nil, "L2BlockRangeForL1 didn't fail for an L1 block the chain never saw")
}

func testRunOutboxProofs(env *systest.Env) {
	arbSysAbi, err := precompilesgen.ArbSysMetaData.GetAbi()
	env.Require(err, "ArbSys abi")
	withdrawTopic := arbSysAbi.Events["L2ToL1Tx"].ID
	merkleTopic := arbSysAbi.Events["SendMerkleUpdate"].ID

	auth := env.L2.TransactOpts("Owner")
	callOpts := &bind.CallOpts{Context: env.Ctx}

	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, env.L2.Client)
	env.Require(err, "NewArbSys")
	nodeInterface, err := node_interfacegen.NewNodeInterface(types.NodeInterfaceAddress, env.L2.Client)
	env.Require(err, "NewNodeInterface")

	txnCount := int64(1 + rand.Intn(16))

	// represents a send we should be able to prove exists
	type proofPair struct {
		hash common.Hash
		leaf uint64
	}

	// represents a historical root we'll prove against
	type proofRoot struct {
		root common.Hash
		size uint64
	}

	provables := make([]proofPair, 0)
	roots := make([]proofRoot, 0)

	for i := int64(0); i < txnCount; i++ {
		auth.Value = big.NewInt(i * 1000000000)
		tx, err := arbSys.WithdrawEth(&auth, common.Address{})
		env.Require(err, "WithdrawEth")
		receipt := env.L2.EnsureTxSucceeded(tx)

		env.NotEmpty(receipt.Logs, "WithdrawEth emitted no logs")
		for _, log := range receipt.Logs {
			if log.Topics[0] != withdrawTopic {
				continue
			}
			parsedLog, err := arbSys.ParseL2ToL1Tx(*log)
			env.Require(err, "ParseL2ToL1Tx")
			provables = append(provables, proofPair{
				hash: common.BigToHash(parsedLog.Hash),
				leaf: parsedLog.Position.Uint64(),
			})
		}

		merkleState, err := arbSys.SendMerkleTreeState(callOpts)
		env.Require(err, "SendMerkleTreeState")
		roots = append(roots, proofRoot{
			root: merkleState.Root,          // we assume the user knows the root and size
			size: merkleState.Size.Uint64(), //
		})
	}

	env.Logf("Proving against %d historical roots among the %d ever", len(roots), txnCount)

	for _, root := range roots {
		rootHash := root.root
		treeSize := root.size

		balanced := treeSize == arbmath.NextPowerOf2(treeSize)/2
		// #nosec G115
		treeLevels := int(arbmath.Log2ceil(treeSize)) // the # of levels in the tree
		proofLevels := treeLevels - 1                 // the # of levels where a hash is needed (all but root)
		walkLevels := treeLevels                      // the # of levels we need to consider when building walks
		if balanced {
			walkLevels -= 1 // skip the root
		}

		env.Logf("Tree has %d leaves and %d levels, root %s, balanced %t",
			treeSize, treeLevels, hex.EncodeToString(rootHash[:]), balanced)

		// using only the root and position, we'll prove the send hash exists for each leaf
		for _, provable := range provables {
			if provable.leaf >= treeSize {
				continue
			}

			env.Logf("Proving leaf %d of %d", provable.leaf, treeSize)

			// find which nodes we'll want in our proof up to a partial
			query := make([]common.Hash, 0)             // the nodes we'll query for
			nodes := make([]merkletree.LevelAndLeaf, 0) // the nodes needed (might not be found from query)
			which := uint64(1)                          // which bit to flip & set
			place := provable.leaf                      // where we are in the tree
			for level := 0; level < walkLevels; level++ {
				sibling := place ^ which

				position := merkletree.LevelAndLeaf{
					// #nosec G115
					Level: uint64(level),
					Leaf:  sibling,
				}

				if sibling < treeSize {
					// the sibling must not be newer than the root
					query = append(query, common.BigToHash(position.ToBigInt()))
				}
				nodes = append(nodes, position)
				place |= which // set the bit so that we approach from the right
				which <<= 1    // advance to the next bit
			}

			// find all the partials
			partials := make(map[merkletree.LevelAndLeaf]common.Hash)
			if !balanced {
				power := uint64(1) << proofLevels
				total := uint64(0)
				for level := proofLevels; level >= 0; level-- {

					if (power & treeSize) > 0 { // the partials map to the binary representation of the tree size

						total += power    // The actual leaf for a given partial is the sum of the powers of 2
						leaf := total - 1 // preceding it. We subtract 1 since we count from 0

						partial := merkletree.LevelAndLeaf{
							// #nosec G115
							Level: uint64(level),
							Leaf:  leaf,
						}

						query = append(query, common.BigToHash(partial.ToBigInt()))
						partials[partial] = common.Hash{}
					}
					power >>= 1
				}
			}

			// in one lookup, query the node for all the data we need to construct a proof
			var logs []types.Log
			if len(query) > 0 {
				logs, err = env.L2.Client.FilterLogs(env.Ctx, ethereum.FilterQuery{
					Addresses: []common.Address{
						types.ArbSysAddress,
					},
					Topics: [][]common.Hash{
						{merkleTopic, withdrawTopic},
						nil,
						nil,
						query,
					},
				})
				env.Require(err, "FilterLogs")
			}

			env.Logf("Queried for %d positions, found %d logs and %d partials", len(query), len(logs), len(partials))

			known := make(map[merkletree.LevelAndLeaf]common.Hash) // all values in the tree we know
			partialsByLevel := make(map[uint64]common.Hash)        // maps for each level the partial it may have
			var minPartialPlace *merkletree.LevelAndLeaf           // the lowest-level partial

			for _, log := range logs {

				hash := log.Topics[2]
				position := log.Topics[3]

				level := new(big.Int).SetBytes(position[:8]).Uint64()
				leaf := new(big.Int).SetBytes(position[8:]).Uint64()

				if level == 0 {
					hash = crypto.Keccak256Hash(hash.Bytes())
				}

				place := merkletree.LevelAndLeaf{
					Level: level,
					Leaf:  leaf,
				}

				known[place] = hash

				if zero, ok := partials[place]; ok {
					env.True(zero == (common.Hash{}), "got 2 partials for level %d: %v and %v", level, zero, hash)
					partials[place] = hash
					partialsByLevel[level] = hash
					if minPartialPlace == nil || level < minPartialPlace.Level {
						minPartialPlace = &place
					}
				}
			}

			env.Logf("%d values are known", len(known))

			if !balanced {
				// This tree isn't balanced, so we'll need to use the partials to recover the missing info.
				// To do this, we'll walk the boundary of what's known, computing hashes along the way

				zero := common.Hash{}

				step := *minPartialPlace
				step.Leaf += 1 << step.Level // we start on the min partial's zero-hash sibling
				known[step] = zero

				// #nosec G115
				for step.Level < uint64(treeLevels) {

					curr, ok := known[step]
					env.True(ok, "we should know the current node's value at %v", step)

					left := curr
					right := curr

					if _, ok := partialsByLevel[step.Level]; ok {
						// a partial on the frontier can only appear on the left
						// moving leftward for a level l skips 2^l leaves
						step.Leaf -= 1 << step.Level
						partial, ok := known[step]
						env.True(ok, "there should be a partial at %v", step)
						left = partial
					} else {
						// getting to the next partial means covering its mirror subtree, so we look right
						// moving rightward for a level l skips 2^l leaves
						step.Leaf += 1 << step.Level
						known[step] = zero
						right = zero
					}

					// move to the parent
					step.Level += 1
					step.Leaf |= 1 << (step.Level - 1)
					known[step] = crypto.Keccak256Hash(left.Bytes(), right.Bytes())
				}

				if known[step] != rootHash {
					// a correct walk of the frontier should end with resolving the root
					env.Logf("Walking up the tree didn't re-create the root: %v vs %v", known[step], rootHash)
				}
			}

			hashes := make([]common.Hash, len(nodes))
			for i, place := range nodes {
				hash, ok := known[place]
				env.True(ok, "missing data for the node at position %v", place)
				hashes[i] = hash
			}

			proof := merkletree.MerkleProof{
				RootHash:  rootHash,
				LeafHash:  crypto.Keccak256Hash(provable.hash.Bytes()),
				LeafIndex: provable.leaf,
				Proof:     hashes,
			}
			env.True(proof.IsCorrect(), "proof of leaf %d is wrong", provable.leaf)

			// Check NodeInterface.sol produces equivalent proofs
			outboxProof, err := nodeInterface.ConstructOutboxProof(callOpts, treeSize, provable.leaf)
			env.Require(err, "ConstructOutboxProof")

			env.Equal(rootHash, common.Hash(outboxProof.Root), "NodeInterface root differs")
			env.Len(outboxProof.Proof, len(hashes), "NodeInterface proof is the wrong size")
			for i, correct := range hashes {
				env.Equal(correct, common.Hash(outboxProof.Proof[i]), "NodeInterface proof differs at %d", i)
			}
			env.Equal(provable.hash, common.Hash(outboxProof.Send), "NodeInterface send differs")
		}
	}
}
