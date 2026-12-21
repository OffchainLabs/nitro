// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package assertions

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/pkg/errors"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/bold/api"
	"github.com/offchainlabs/nitro/bold/protocol"
	"github.com/offchainlabs/nitro/bold/protocol/sol"
	"github.com/offchainlabs/nitro/bold/retry"
	"github.com/offchainlabs/nitro/bold/state"
	"github.com/offchainlabs/nitro/util/containers"
)

func (m *Manager) syncAssertions(ctx context.Context) {
	latestConfirmed, err := retry.UntilSucceeds(ctx, func() (protocol.Assertion, error) {
		return m.chain.LatestConfirmed(ctx, m.chain.GetCallOptsWithDesiredRpcHeadBlockNumber(&bind.CallOpts{Context: ctx}))
	})
	if err != nil {
		log.Error("Could not get latest confirmed assertion", "err", err)
		return
	}
	latestConfirmedInfo, err := retry.UntilSucceeds(ctx, func() (*protocol.AssertionCreatedInfo, error) {
		return m.chain.ReadAssertionCreationInfo(ctx, latestConfirmed.Id())
	})
	if err != nil {
		log.Error("Could not get latest confirmed assertion", "err", err)
		return
	}

	m.assertionChainData.Lock()
	m.assertionChainData.latestAgreedAssertion = latestConfirmed.Id()
	m.assertionChainData.canonicalAssertions[latestConfirmed.Id()] = latestConfirmedInfo
	if !m.disablePosting {
		close(m.startPostingSignal)
	}
	m.assertionChainData.Unlock()

	fromBlock, err := m.chain.GetAssertionCreationParentBlock(ctx, latestConfirmed.Id().Hash)
	if err != nil {
		return
	}
	toBlock, err := retry.UntilSucceeds(ctx, func() (uint64, error) {
		return m.chain.DesiredHeaderU64(ctx)
	})
	if err != nil {
		log.Error("Could not get header by number", "err", err)
		return
	}
	if fromBlock != toBlock {
		for startBlock := fromBlock; startBlock <= toBlock; startBlock = startBlock + m.maxGetLogBlocks {
			endBlock := startBlock + m.maxGetLogBlocks
			if endBlock > toBlock {
				endBlock = toBlock
			}
			_, err = retry.UntilSucceeds(ctx, func() (bool, error) {
				innerErr := m.processAllAssertionsInRange(ctx, startBlock, endBlock)
				if innerErr != nil {
					log.Error("Could not process assertions in range", "err", innerErr)
					return false, innerErr
				}
				return true, nil
			})
			if err != nil {
				log.Error("Could not check for assertion added event", "err", err)
				return
			}
		}
		fromBlock = toBlock
	}

	ticker := time.NewTicker(m.times.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			toBlock, err := m.chain.DesiredHeaderU64(ctx)
			if err != nil {
				log.Error("Could not get header by number", "err", err)
				continue
			}
			if fromBlock == toBlock {
				continue
			}
			for startBlock := fromBlock; startBlock <= toBlock; startBlock = startBlock + m.maxGetLogBlocks {
				endBlock := startBlock + m.maxGetLogBlocks
				if endBlock > toBlock {
					endBlock = toBlock
				}
				_, err = retry.UntilSucceeds(ctx, func() (bool, error) {
					innerErr := m.processAllAssertionsInRange(ctx, startBlock, endBlock)
					if innerErr != nil {
						log.Error("Could not process assertions in range", "err", innerErr)
						return false, innerErr
					}
					return true, nil
				})
				if err != nil {
					log.Error("Could not check for assertion added event", "err", err)
					return
				}
			}
			fromBlock = toBlock
		case <-ctx.Done():
			return
		}
	}
}

type assertionAndParentCreationInfo struct {
	assertion *protocol.AssertionCreatedInfo
	parent    *protocol.AssertionCreatedInfo
}

// This function will scan for all assertion creation events to determine which
// ones are canonical and which ones must be challenged.
func (m *Manager) processAllAssertionsInRange(ctx context.Context, fromBlock, toBlock uint64) error {
	assertions, err := m.assertionsCreatedInRange(ctx, fromBlock, toBlock)
	if err != nil {
		return err
	}

	// Save all observed assertions to the database.
	go func() {
		for _, fullInfo := range assertions {
			if _, err := retry.UntilSucceeds(ctx, func() (bool, error) {
				if err := m.saveAssertionToDB(ctx, fullInfo.assertion); err != nil {
					log.Error("Could not save assertion to DB", "err", err)
					return false, err
				}
				return true, nil
			}); err != nil {
				log.Error("Could not save assertion to DB", "err", err)
			}
		}
	}()

	m.assertionChainData.Lock()
	defer m.assertionChainData.Unlock()

	// Determine the canonical branch of all assertions.
	if _, err := retry.UntilSucceeds(ctx, func() (bool, error) {
		if innerErr := m.findCanonicalAssertionBranch(ctx, assertions); innerErr != nil {
			log.Error("Could not find canonical assertion branch", "err", innerErr)
			return false, innerErr
		}
		return true, nil
	}); err != nil {
		return err
	}

	// Now that we derived the canonical chain, we perform a pass over all assertions
	// to figure out which ones are invalid and therefore should be challenged.
	if _, err := retry.UntilSucceeds(ctx, func() (bool, error) {
		if innerErr := m.respondToAnyInvalidAssertions(ctx, assertions, m); innerErr != nil {
			log.Error("Could not find canonical assertion branch", "err", innerErr)
			return false, innerErr
		}
		return true, nil
	}); err != nil {
		return err
	}
	return nil
}

// assertionsCreatedInRange returns the assertions created in the block range,
// each with its parent's creation info. It filters the rollup's logs on the
// AssertionCreated topic of every contract generation, then reads each
// assertion's creation info from the chain by the hash the log carries.
// Genesis and zero-hash logs are skipped.
func (m *Manager) assertionsCreatedInRange(ctx context.Context, fromBlock, toBlock uint64) ([]assertionAndParentCreationInfo, error) {
	// The two empty positions match any value of the event's two indexed
	// arguments. A log with fewer than three topics does not match. The
	// generated binding's filter has the same rule.
	logs, err := m.backend.FilterLogs(ctx, ethereum.FilterQuery{
		FromBlock: new(big.Int).SetUint64(fromBlock),
		ToBlock:   new(big.Int).SetUint64(toBlock),
		Addresses: []common.Address{m.rollupAddr},
		Topics:    [][]common.Hash{sol.AssertionCreatedTopics(), {}, {}},
	})
	if err != nil {
		return nil, err
	}
	assertions := make([]assertionAndParentCreationInfo, 0)
	assertionsByHash := make(map[protocol.AssertionHash]*protocol.AssertionCreatedInfo)
	for _, ethLog := range logs {
		created, err := sol.DecodeAssertionCreated(ethLog)
		if err != nil {
			return nil, errors.Wrapf(err, "could not decode assertion creation log in block %d", ethLog.BlockNumber)
		}
		assertionOpt, err := retry.UntilSucceeds(ctx, func() (containers.Option[*protocol.AssertionCreatedInfo], error) {
			item, innerErr := m.extractAssertionFromEvent(ctx, created)
			if innerErr != nil {
				log.Error("Could not extract assertion from event", "err", innerErr)
				return containers.None[*protocol.AssertionCreatedInfo](), innerErr
			}
			return item, nil
		})
		if err != nil {
			return nil, err
		}
		if assertionOpt.IsSome() {
			creationInfo := assertionOpt.Unwrap()
			assertionsByHash[creationInfo.AssertionHash] = creationInfo
			fullInfo := assertionAndParentCreationInfo{
				assertion: creationInfo,
				parent:    assertionsByHash[creationInfo.ParentAssertionHash],
			}
			if fullInfo.parent == nil {
				parentInfo, err := retry.UntilSucceeds(ctx, func() (*protocol.AssertionCreatedInfo, error) {
					return m.chain.ReadAssertionCreationInfo(ctx, creationInfo.ParentAssertionHash)
				})
				if err != nil {
					return nil, errors.Wrapf(err, "could not read assertion creation info for %#x (parent of %#x)", creationInfo.ParentAssertionHash, creationInfo.AssertionHash)
				}
				assertionsByHash[creationInfo.ParentAssertionHash] = parentInfo
				fullInfo.parent = parentInfo
			}
			assertions = append(assertions, fullInfo)
		}
	}
	return assertions, nil
}

// Extracts a valid assertion creation from a decoded AssertionCreated event.
// Returns none if the assertion is genesis or if the hash is the zero hash.
func (m *Manager) extractAssertionFromEvent(
	ctx context.Context,
	event *protocol.AssertionCreatedInfo,
) (containers.Option[*protocol.AssertionCreatedInfo], error) {
	none := containers.None[*protocol.AssertionCreatedInfo]()
	if event.AssertionHash.Hash == (common.Hash{}) {
		log.Warn("Encountered an assertion with a zero hash",
			"creationEvent", fmt.Sprintf("%+v", event),
		)
		return none, nil
	}
	assertionHash := event.AssertionHash
	creationInfo, err := m.chain.ReadAssertionCreationInfo(ctx, assertionHash)
	if err != nil {
		return none, errors.Wrapf(err, "could not read assertion creation info for %#x", assertionHash.Hash)
	}
	if creationInfo.ParentAssertionHash.Hash == (common.Hash{}) {
		return none, nil
	}
	return containers.Some(creationInfo), nil
}

// Finds all canonical assertions from an ordered list by creation time.
// Starts by setting a cursor to the latest confirmed assertion, then finds all assertions parent == cursor.
// We then check which one we agree with.
// From there, checks all assertions that have that assertion as parent, etc.
// This function must hold the lock on m.assertionChainData.
func (m *Manager) findCanonicalAssertionBranch(
	ctx context.Context,
	assertions []assertionAndParentCreationInfo,
) error {
	latestAgreedWithAssertion := m.assertionChainData.latestAgreedAssertion
	cursor := latestAgreedWithAssertion

	for _, fullInfo := range assertions {
		assertion := fullInfo.assertion
		if assertion.ParentAssertionHash == cursor {
			agreedWithAssertion, err := retry.UntilSucceeds(ctx, func() (bool, error) {
				expectedState, err := m.ExecutionStateAfterParent(ctx, fullInfo.parent)
				switch {
				case errors.Is(err, state.ErrChainCatchingUp):
					// Otherwise, we return the error that we are still catching up to the
					// execution state claimed by the assertion, and this function will be retried
					// by the caller if wrapped in a retryable call.
					chainCatchingUpCounter.Inc(1)
					log.Info("Chain still syncing "+
						"will reattempt processing when caught up", "err", err)
					// If the chain is catching up, we wait for a bit and try again.
					time.Sleep(m.times.avgBlockTime / 10)
					return false, state.ErrChainCatchingUp
				case err != nil:
					return false, err
				}
				return expectedState.Equals(protocol.GoExecutionStateFromSolidity(assertion.AfterState)), nil
			}, func(rc *retry.RetryConfig) {
				rc.LevelWarningError = "could not check if we have result at count"
				rc.LevelInfoError = state.ErrChainCatchingUp.Error()
			})
			if err != nil {
				return errors.New("could not check for assertion agreements")
			}
			if agreedWithAssertion {
				cursor = assertion.AssertionHash
				m.assertionChainData.latestAgreedAssertion = cursor
				m.assertionChainData.canonicalAssertions[cursor] = assertion
				m.sendToConfirmationQueue(cursor, "findCanonicalAssertionBranch")
			}
		}
	}
	return nil
}

type rivalPosterArgs struct {
	canonicalParent  *protocol.AssertionCreatedInfo
	invalidAssertion *protocol.AssertionCreatedInfo
}

type rivalPoster interface {
	maybePostRivalAssertionAndChallenge(
		ctx context.Context,
		args rivalPosterArgs,
	) (*protocol.AssertionCreatedInfo, error)
}

// Finds all canonical assertions from a list. Starts by setting a cursor to the
// latest confirmed assertion, then finds all assertions parent == cursor.
// We then check which one we agree with.
// From there, checks all assertions that have that assertion as parent, etc.
// This function must hold the lock on m.assertionChainData.
func (m *Manager) respondToAnyInvalidAssertions(
	ctx context.Context,
	assertions []assertionAndParentCreationInfo,
	rivalPoster rivalPoster,
) error {
	for _, fullInfo := range assertions {
		assertion := fullInfo.assertion
		canonicalParent, hasCanonicalParent := m.assertionChainData.canonicalAssertions[assertion.ParentAssertionHash]
		_, isCanonical := m.assertionChainData.canonicalAssertions[assertion.AssertionHash]
		// If an assertion has a canonical parent but is not canonical itself,
		// then we should challenge the assertion if we are configured to do so,
		// or raise an alarm if we are only a watchtower validator.
		if hasCanonicalParent && !isCanonical {
			postedRival, err := retry.UntilSucceeds(ctx, func() (*protocol.AssertionCreatedInfo, error) {
				posted, innerErr := rivalPoster.maybePostRivalAssertionAndChallenge(ctx, rivalPosterArgs{
					canonicalParent:  canonicalParent,
					invalidAssertion: assertion,
				})
				if innerErr != nil {
					innerErr = errors.Wrapf(innerErr, "validator=%s could not post rival assertion and/or challenge", m.validatorName)
					return nil, innerErr
				}
				return posted, nil
			})
			if err != nil {
				return err
			}
			if postedRival != nil {
				postedAssertionHash := postedRival.AssertionHash
				if _, ok := m.assertionChainData.canonicalAssertions[postedAssertionHash]; !ok {
					m.assertionChainData.canonicalAssertions[postedAssertionHash] = postedRival
					m.submittedAssertions.Insert(postedAssertionHash)
					m.submittedRivalsCount++
					m.sendToConfirmationQueue(postedAssertionHash, "respondToAnyInvalidAssertions")

				}
			}
		}
	}
	return nil
}

// Attempts to post a rival assertion to a given assertion and then attempts to
// open a challenge on that fork in the chain if configured to do so.
func (m *Manager) maybePostRivalAssertionAndChallenge(
	ctx context.Context,
	args rivalPosterArgs,
) (*protocol.AssertionCreatedInfo, error) {
	if !args.invalidAssertion.InboxMaxCount.IsUint64() {
		return nil, errors.New("inbox max count not a uint64")
	}
	if args.canonicalParent.AssertionHash != args.invalidAssertion.ParentAssertionHash {
		return nil, errors.New("invalid assertion does not have correct canonical parent")
	}
	batchCount := args.invalidAssertion.InboxMaxCount.Uint64()
	logFields := []any{
		"validatorName", m.validatorName,
		"canonicalParentHash", args.invalidAssertion.ParentAssertionHash,
		"detectedAssertionHash", args.invalidAssertion.AssertionHash,
		"batchCount", batchCount,
	}
	if !m.mode.SupportsPostingRivals() {
		log.Warn("Detected invalid assertion, but not configured to post a rival stake", logFields...)
		evilAssertionCounter.Inc(1)
		return nil, nil
	}

	log.Warn("Disagreed with an observed assertion onchain", logFields...)
	evilAssertionCounter.Inc(1)

	// Post what we believe is the correct rival assertion that follows the ancestor we agree with.
	correctRivalAssertion, err := m.maybePostRivalAssertion(ctx, args.canonicalParent)
	if err != nil {
		return nil, err
	}
	if correctRivalAssertion.IsNone() {
		log.Warn(fmt.Sprintf("Expected to post a rival assertion to %#x, but did not post anything", args.invalidAssertion.AssertionHash))
		return nil, nil
	}
	assertionHash := correctRivalAssertion.Unwrap().AssertionHash
	postedRival, err := m.chain.ReadAssertionCreationInfo(ctx, assertionHash)
	if err != nil {
		return nil, errors.Wrapf(err, "could not read assertion creation info for %#x", assertionHash.Hash)
	}
	if !m.mode.SupportsPostingChallenges() {
		log.Warn("Posted rival assertion and stake, but not configured to initiate a challenge", logFields...)
		return postedRival, nil
	}

	if args.canonicalParent.ChallengeManager != m.chain.SpecChallengeManager().Address() {
		log.Warn("Posted rival assertion, but could not challenge as challenge manager address did not match, "+
			"start a new server with the right challenge manager address",
			"correctAssertion", postedRival.AssertionHash,
			"evilAssertion", args.invalidAssertion.AssertionHash,
			"expectedChallengeManagerAddress", args.canonicalParent.ChallengeManager,
			"configuredChallengeManagerAddress", m.chain.SpecChallengeManager().Address(),
		)
		return nil, nil
	}

	if postedRival.AssertionHash == args.invalidAssertion.AssertionHash {
		selfChallengeBailoutCounter.Inc(1)
		log.Warn(
			"Computed correct rival has the same hash as the detected invalid assertion; "+
				"skipping challenge to avoid challenging a canonical assertion",
			"assertionHash", postedRival.AssertionHash,
			"parentAssertionHash", args.canonicalParent.AssertionHash,
			"validatorName", m.validatorName,
		)
		return postedRival, nil
	}

	if m.rivalHandler == nil {
		return nil, errors.New("rival handler not set")
	}
	err = m.rivalHandler.HandleCorrectRival(ctx, postedRival.AssertionHash)
	if err != nil {
		return nil, err
	}
	return postedRival, nil
}

// Attempt to post a rival assertion based on the last agreed with ancestor
// of a given assertion.
//
// If this parent assertion already has a rival we agree with that arleady exists
// then this function will return that assertion.
func (m *Manager) maybePostRivalAssertion(
	ctx context.Context,
	canonicalParent *protocol.AssertionCreatedInfo,
) (containers.Option[*protocol.AssertionCreatedInfo], error) {
	none := containers.None[*protocol.AssertionCreatedInfo]()
	// Post what we believe is the correct assertion that follows the ancestor we agree with.
	staked, err := m.chain.IsStaked(ctx)
	if err != nil {
		return none, err
	}
	// If the validator is already staked, we post an assertion and move existing stake to it.
	var assertionOpt containers.Option[protocol.Assertion]
	var postErr error
	if staked {
		assertionOpt, postErr = m.PostAssertionBasedOnParent(
			ctx, canonicalParent, m.chain.StakeOnNewAssertion,
		)
	} else {
		// Otherwise, we post a new assertion and place a new stake on it.
		assertionOpt, postErr = m.PostAssertionBasedOnParent(
			ctx, canonicalParent, m.chain.NewStakeOnNewAssertion,
		)
	}
	if postErr != nil {
		if !errors.Is(postErr, sol.ErrAlreadyExists) {
			return none, postErr
		}
		// ErrAlreadyExists means the correct rival assertion already exists onchain.
		// Treat this as success and fall through to return it.
		if assertionOpt.IsSome() {
			log.Info("Rival assertion already exists onchain",
				"assertionHash", assertionOpt.Unwrap().Id(),
				"validatorName", m.validatorName,
			)
		}
	}
	if assertionOpt.IsSome() {
		creationInfo, err := m.chain.ReadAssertionCreationInfo(ctx, assertionOpt.Unwrap().Id())
		if err != nil {
			return none, err
		}
		log.Info("Posted rival assertion to another that we disagreed with",
			"parentAssertionHash", canonicalParent.AssertionHash,
			"correctRivalAssertionHash", creationInfo.AssertionHash,
			"transactionHash", creationInfo.TransactionHash,
			"name", m.validatorName,
			"postedAssertionState", fmt.Sprintf("%+v", creationInfo.AfterState),
		)
		go func() {
			if _, err2 := retry.UntilSucceeds(ctx, func() (bool, error) {
				innerErr := m.saveAssertionToDB(ctx, creationInfo)
				if innerErr != nil {
					log.Error("Could not save assertion to DB", "err", innerErr)
					return false, innerErr
				}
				return false, nil
			}); err2 != nil {
				log.Error("Could not save assertion to DB", "err", err2)
			}
		}()
		return containers.Some(creationInfo), nil
	}
	return none, nil
}

func (m *Manager) saveAssertionToDB(ctx context.Context, creationInfo *protocol.AssertionCreatedInfo) error {
	if m.apiDB.IsNone() {
		return nil
	}
	beforeState := protocol.GoExecutionStateFromSolidity(creationInfo.BeforeState)
	afterState := protocol.GoExecutionStateFromSolidity(creationInfo.AfterState)
	assertionHash := creationInfo.AssertionHash
	// Because the BoLD database is for exploratory purposes, we don't care about using a reorg-safe
	// RPC block number for reading data here. Latest block number will suffice to ensure we capture
	// all assertions for data analysis if needed.
	opts := &bind.CallOpts{Context: ctx}
	assertion, err := m.chain.GetAssertion(ctx, opts, assertionHash)
	if err != nil {
		return err
	}
	status, err := assertion.Status(ctx, opts)
	if err != nil {
		return err
	}
	isFirstChild, err := assertion.IsFirstChild(ctx, opts)
	if err != nil {
		return err
	}
	firstChildBlock, err := assertion.FirstChildCreationBlock(ctx, opts)
	if err != nil {
		return err
	}
	secondChildBlock, err := assertion.SecondChildCreationBlock(ctx, opts)
	if err != nil {
		return err
	}
	return m.apiDB.Unwrap().InsertAssertion(&api.JsonAssertion{
		Hash:                     assertionHash.Hash,
		ConfirmPeriodBlocks:      creationInfo.ConfirmPeriodBlocks,
		RequiredStake:            creationInfo.RequiredStake.String(),
		ParentAssertionHash:      creationInfo.ParentAssertionHash.Hash,
		InboxMaxCount:            creationInfo.InboxMaxCount.String(),
		AfterInboxBatchAcc:       creationInfo.AfterInboxBatchAcc,
		WasmModuleRoot:           creationInfo.WasmModuleRoot,
		ChallengeManager:         creationInfo.ChallengeManager,
		CreationBlock:            creationInfo.CreationParentBlock,
		TransactionHash:          creationInfo.TransactionHash,
		BeforeStateBlockHash:     beforeState.GlobalState.BlockHash,
		BeforeStateSendRoot:      beforeState.GlobalState.SendRoot,
		BeforeStateBatch:         beforeState.GlobalState.Batch,
		BeforeStatePosInBatch:    beforeState.GlobalState.PosInBatch,
		BeforeStateMachineStatus: beforeState.MachineStatus,
		AfterStateBlockHash:      afterState.GlobalState.BlockHash,
		AfterStateSendRoot:       afterState.GlobalState.SendRoot,
		AfterStateBatch:          afterState.GlobalState.Batch,
		AfterStatePosInBatch:     afterState.GlobalState.PosInBatch,
		AfterStateMachineStatus:  afterState.MachineStatus,
		FirstChildBlock:          &firstChildBlock,
		SecondChildBlock:         &secondChildBlock,
		IsFirstChild:             isFirstChild,
		Status:                   status.String(),
	})
}

// Send assertion to confirmation queue
func (m *Manager) sendToConfirmationQueue(assertionHash protocol.AssertionHash, addedBy string) {
	m.confirmQueueMutex.Lock()
	defer m.confirmQueueMutex.Unlock()

	// Check if assertion is already in confirmation queue
	if m.confirming.Has(assertionHash) {
		log.Debug("Assertion already in confirmation queue", "assertionHash", assertionHash, "addedBy", addedBy)
		return // Already in confirmation queue, skip
	}
	log.Info("Sending assertion to confirmation queue", "assertionHash", assertionHash, "addedBy", addedBy)
	// Mark as confirming
	m.confirming.Insert(assertionHash)

	// Send to confirmation queue
	select {
	case m.observedCanonicalAssertions <- assertionHash:
	default:
		m.confirming.Delete(assertionHash)
		log.Warn("Failed to send assertion to confirmation queue: channel full", "assertionHash", assertionHash, "addedBy", addedBy)
	}
}
