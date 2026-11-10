// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math/big"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// newEnv seeds the runtime Env for a node build.
func newEnv(t testing.TB, ctx context.Context, spec Spec) *Env {
	ctx, cancel := context.WithCancel(ctx)
	return &Env{t: t, Ctx: ctx, cancel: cancel, Spec: spec, afterNodes: newPreBuildT(t, spec.Name)}
}

// Env is the runtime handle passed to a Scenario. A failed assertion ends only
// the goroutine that made it. The scenario's other goroutines stop when they see
// Ctx canceled.
type Env struct {
	t testing.TB
	// Ctx is canceled at the scenario's time limit, and at the first failure other than an
	// assertion in a WithCheck function.
	Ctx context.Context
	// cancel aborts Ctx on the first recorded failure so sibling goroutines and WaitFor stop.
	cancel context.CancelFunc
	// L2 is the sequencer handle. Always populated. L2.Info starts with Owner and
	// Faucet, both funded at genesis. Owner is a chain owner unless the test uses
	// WithoutChainOwner.
	L2 *L2Handle
	// L2Followers are the follower handles. Empty unless TopologyMultiNode.
	// Without a parent chain, each follower syncs from the sequencer's feed.
	L2Followers []*L2Handle
	// L1 is the parent chain handle. Nil without a parent chain. L1.Info
	// has funded Faucet, RollupOwner, Sequencer, Validator, and User accounts,
	// plus Validator2 and on for further staking nodes and Safe owners.
	L1 *L1Handle
	// L3 is the L3 sequencer, whose parent chain is L2. Nil unless WithL3. L3.Info
	// starts with Owner and Faucet, and Owner is not a chain owner.
	L3 *L2Handle
	// L3Followers are the WithL3Follower handles.
	L3Followers []*L2Handle
	// Spec holds the settings this run uses. Its ArbOSVersion and DBEngine are None
	// unless the test, a flag, a matrix cell, or a MaxArbOS below the default sets them,
	// and None means the default.
	//
	// Deprecated: Use InitialArbOSVersion, StateScheme, or ValidatorKind, which report defaults too.
	Spec Spec

	goWG sync.WaitGroup
	// running counts in-flight goroutines from env.Go and env.Group alike,
	// reported on a Wait timeout.
	running atomic.Int64
	// asyncMu guards writes to T, the groups slice, and cleanups. dead flips
	// true after Wait returns; later writes are dropped so a leaked goroutine
	// can't hit a finished subtest, which panics the test binary.
	asyncMu sync.Mutex
	dead    bool
	// abandoned flips true when the runner stops waiting for teardown, just
	// before T finishes, so a later node fatal is logged rather than reported.
	abandoned bool
	// stopLeaked flips true when a scenario's Stop or a build rollback outlives
	// its bound or panics.
	stopLeaked bool
	// stage is the teardown stage running now, whose end bounds a Stop called in it.
	stage atomic.Int32
	// groups records every Group handed out, so teardown can report one whose
	// Wait was never called rather than swallowing its error.
	groups []*Group
	// preBuilt maps each WithPreBuild handle to what its start returned.
	preBuilt map[any]any
	// logs is nil unless the test uses WithLogCapture.
	logs *logCapture
	// coordinator is nil unless the test uses `WithSeqCoordinator`.
	coordinator *coordinatorSpec
	// coordinatorDir holds the coordinator members' IPC sockets.
	coordinatorDir string

	// checking makes a failed assertion leave Ctx live, so the checks after it still run.
	checking bool

	cleanups    []func()
	cleanupsRan bool
	// While building, Cleanup registers fn on afterNodes, which runs it after the nodes stop.
	building   bool
	afterNodes *preBuildT
}

func (e *Env) setChecking(c bool) {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	e.checking = c
}

func (e *Env) isBuilding() bool {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	return e.building
}

func (e *Env) setBuilding(b bool) {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	e.building = b
}

func (e *Env) Require(err error, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.NoError(e.t, err, msgAndArgs...) })
}

func (e *Env) Equal(expected, actual any, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Equal(e.t, expected, actual, msgAndArgs...) })
}

func (e *Env) True(value bool, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.True(e.t, value, msgAndArgs...) })
}

// EqualBig fails the scenario unless both are non-nil and numerically equal.
func (e *Env) EqualBig(expected, actual *big.Int, msgAndArgs ...any) {
	e.t.Helper()
	if expected == nil || actual == nil || expected.Cmp(actual) != 0 {
		e.guarded(func() {
			require.Fail(e.t, fmt.Sprintf("Not equal: expected %s, actual %s", expected, actual), msgAndArgs...)
		})
	}
}

func (e *Env) Len(object any, length int, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Len(e.t, object, length, msgAndArgs...) })
}

func (e *Env) Zero(i any, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Zero(e.t, i, msgAndArgs...) })
}

func (e *Env) Empty(object any, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Empty(e.t, object, msgAndArgs...) })
}

func (e *Env) NotEmpty(object any, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.NotEmpty(e.t, object, msgAndArgs...) })
}

func (e *Env) NotNil(object any, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.NotNil(e.t, object, msgAndArgs...) })
}

func (e *Env) ErrorContains(err error, contains string, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.ErrorContains(e.t, err, contains, msgAndArgs...) })
}

func (e *Env) False(value bool, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.False(e.t, value, msgAndArgs...) })
}

func (e *Env) Nil(object any, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Nil(e.t, object, msgAndArgs...) })
}

func (e *Env) Error(err error, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Error(e.t, err, msgAndArgs...) })
}

func (e *Env) ErrorIs(err, target error, msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.ErrorIs(e.t, err, target, msgAndArgs...) })
}

// Fail fails the scenario unconditionally.
func (e *Env) Fail(msgAndArgs ...any) {
	e.t.Helper()
	e.guarded(func() { require.Fail(e.t, "scenario failed", msgAndArgs...) })
}

// RevertedWith fails the scenario unless `err` is a revert with `reason`. Pass an empty `reason`
// for revert data that the node can't decode, such as a custom error from a deployed contract.
func (e *Env) RevertedWith(err error, reason string, msgAndArgs ...any) {
	e.t.Helper()
	want := vm.ErrExecutionReverted.Error()
	if reason != "" {
		want += ": " + reason
	}
	e.guarded(func() { require.EqualError(e.t, err, want, msgAndArgs...) })
}

// Logf logs to the test log.
func (e *Env) Logf(format string, args ...any) {
	e.t.Helper()
	e.guarded(func() { e.t.Logf(format, args...) })
}

// WaitFor checks fn on a backoff and on each receive from wake, such as a
// changefeed.Feed subscription, until fn returns true. Use it only when no
// dedicated wait such as WaitForBatchCount fits. A condition that needs new
// parent-chain blocks takes WaitForL1State.
func (e *Env) WaitFor(desc string, fn func() bool, wake ...<-chan struct{}) {
	e.t.Helper()
	e.Require(e.await(waitSpec{
		desc:    desc,
		signals: wake,
		check:   func() (bool, string, error) { return fn(), "", nil },
		hintL1:  true,
	}))
}

// Never fails the scenario if cond turns true within d, checking it as WaitFor does
// and once more at d. It also fails if Ctx ends first, because the check then didn't
// run for d.
func (e *Env) Never(desc string, d time.Duration, cond func() bool) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.Ctx, d)
	defer cancel()
	err := defaultBackoff.until(ctx, func() (bool, error) { return cond(), nil })
	e.Require(e.Ctx.Err(), "checking that %s never happens", desc)
	// The backoff's last poll can come up to 2s before d.
	if err == nil || cond() {
		e.Fail("%s happened within %v", desc, d)
	}
}

// WaitForWallClock blocks until the wall clock passes t. A scenario uses it,
// not a timer, for a component that reads the wall clock where no control
// reaches. Fails the test at once if t is past Ctx's deadline.
func (e *Env) WaitForWallClock(t time.Time) {
	e.t.Helper()
	if deadline, ok := e.Ctx.Deadline(); ok && t.After(deadline) {
		e.Fail("the wall clock can't pass %v before the scenario deadline %v", t, deadline)
	}
	// The timer runs on the monotonic clock, so a wall-clock step can fire it early.
	for wait := time.Until(t); wait > 0; wait = time.Until(t) {
		timer := time.NewTimer(wait) //nolint:forbidigo // waiting on the wall clock is the point
		select {
		case <-timer.C:
		case <-e.Ctx.Done():
			timer.Stop()
			e.Require(e.Ctx.Err(), "waiting for the wall clock to pass %v", t)
		}
	}
}

// TempDir returns a directory removed when the scenario's test ends, after node teardown.
func (e *Env) TempDir() string {
	e.t.Helper()
	var dir string
	e.guarded(func() { dir = e.t.TempDir() })
	return dir
}

// l1BlocksPerPoll is how many parent-chain blocks WaitForL1State mines per
// iteration. The devnet L1 mines on demand. A confirmation period elapses only
// as fast as the wait mines through it.
const l1BlocksPerPoll = 5

// WaitForL1State polls fn until it reports true, mining parent-chain blocks
// each iteration so the condition can be reached at all. It re-checks on each
// new parent-chain head. Fails the test at Ctx's end, or if the scenario has no
// parent chain.
func (e *Env) WaitForL1State(desc string, fn func() bool) {
	e.t.Helper()
	e.requireL1()
	// A condition that already holds needs no head subscription.
	if fn() {
		return
	}
	heads, unsubscribe := e.L1.subscribeHeads(e.Ctx)
	defer unsubscribe()
	e.Require(e.await(waitSpec{
		desc:    desc,
		signals: []<-chan struct{}{heads},
		check:   func() (bool, string, error) { return fn(), "", nil },
		drive:   func(ctx context.Context) error { return e.L1.commitEmptyBlocks(ctx, l1BlocksPerPoll) },
	}))
}

// Follower returns the first follower handle.
func (e *Env) Follower() *L2Handle {
	e.t.Helper()
	e.requireFollower()
	return e.L2Followers[0]
}

// Followers returns all follower handles.
func (e *Env) Followers() []*L2Handle {
	e.t.Helper()
	e.requireFollower()
	return e.L2Followers
}

// InitialArbOSVersion returns the ArbOS version the chain started on, defaults included.
func (e *Env) InitialArbOSVersion() uint64 {
	e.t.Helper()
	e.requireL2()
	return e.L2.boot.chainCfg.ArbitrumChainParams.InitialArbOSVersion
}

// StateScheme returns the state scheme the sequencer runs on, defaults included.
func (e *Env) StateScheme() StateScheme {
	e.t.Helper()
	e.requireL2()
	return StateScheme(e.L2.boot.execCfg.Caching.StateScheme)
}

// ValidatorKind returns the kind of valnode the run's validating nodes use. It
// fails the scenario when no node validates.
func (e *Env) ValidatorKind() ValidatorKind {
	e.t.Helper()
	e.True(e.Spec.validator.IsSome(), "ValidatorKind called on a run where no node validates; give a node systest.Validates() or systest.ValidatesOnRequest()")
	return e.Spec.validator.Unwrap()
}

// ChainConfig returns a copy of the L2 chain config the run built.
func (e *Env) ChainConfig() *params.ChainConfig {
	e.t.Helper()
	e.requireL2()
	return cloneConfig(e.L2.boot.chainCfg)
}

// WaitForFollowersSync blocks until each L2 follower catches up to `env.L2` and each L3
// follower to `env.L3`. Calling it in a test without an L2 or L3 follower fails the scenario.
func (e *Env) WaitForFollowersSync() {
	e.t.Helper()
	e.True(len(e.L2Followers)+len(e.L3Followers) > 0,
		"WaitForFollowersSync called on a scenario without followers; register one with systest.WithFollower() or systest.WithL3Follower()")
	e.Require(e.waitFollowersReach(false))
}

// requireFollower fails the scenario if it has no follower node.
func (e *Env) requireFollower() {
	e.t.Helper()
	msg := "follower helper called on a scenario without followers; register it with systest.WithFollower()"
	if e.isBuilding() && e.Spec.Topology == TopologyMultiNode {
		msg = "follower isn't built yet. " + hookScope
	}
	e.NotEmpty(e.L2Followers, msg)
}

// waitFollowersSynced is the check after the scenario. It waits for a ParentChainOnly follower only
// up to the last posted batch, because a scenario can leave messages unposted.
func (e *Env) waitFollowersSynced() error {
	return e.waitFollowersReach(true)
}

// waitFollowersReach blocks until every follower executes its sequencer's reachable message count
// and agrees with it on the header there, mining parent-chain blocks while behind so batches post.
func (e *Env) waitFollowersReach(parentChainOnlyToPosted bool) error {
	if err := e.requireRunning(); err != nil {
		return err
	}
	// Syncing an L3 follower sends L2 transactions, so the L2 followers sync last.
	if err := e.waitSynced(e.L3, e.L3Followers, parentChainOnlyToPosted); err != nil {
		return err
	}
	return e.waitSynced(e.L2, e.L2Followers, parentChainOnlyToPosted)
}

func (e *Env) waitSynced(seq *L2Handle, followers []*L2Handle, parentChainOnlyToPosted bool) error {
	if len(followers) == 0 {
		return nil
	}
	seqTarget, err := seq.consensus.TxStreamer.GetMessageCount()
	if err != nil {
		return err
	}
	seqTarget, err = reachableTarget(seq, seqTarget)
	if err != nil {
		return err
	}
	postedTarget := sync.OnceValues(func() (arbutil.MessageIndex, error) { return e.postedTarget(seqTarget) })
	for _, f := range followers {
		target := seqTarget
		if f.parentChainOnly && parentChainOnlyToPosted {
			if target, err = postedTarget(); err != nil {
				return err
			}
		}
		// Subscribe before the first read, so a change in between wakes the
		// wait rather than being missed.
		heads, unsubscribeHeads := f.subscribeHeads(e.Ctx)
		ingested, unsubscribeIngested := f.consensus.TxStreamer.SubscribeMessageCount()
		behind := false
		// An external follower reads its head over RPC, so a failed read is
		// reported at the deadline rather than failing the wait.
		var readErr error
		// A failed read repeats the last good reading, so it isn't counted as
		// progress and the failure still shows where the follower stopped.
		var reading string
		err := e.await(waitSpec{
			node:    f.name,
			desc:    fmt.Sprintf("to execute %d sequencer messages", target),
			signals: []<-chan struct{}{heads, ingested},
			check: func() (bool, string, error) {
				behind = false
				var ingestedCount, processed arbutil.MessageIndex
				ingestedCount, processed, readErr = readFollowerCounts(e.Ctx, f)
				if readErr != nil {
					return false, reading, nil //nolint:nilerr // reported at the deadline
				}
				if processed >= target {
					return true, "", nil
				}
				// While messages are missing, only ingestion counts as progress,
				// so execution catching up doesn't hold off the drive.
				behind = ingestedCount < target
				if behind {
					reading = fmt.Sprintf("ingested %d", ingestedCount)
				} else {
					reading = fmt.Sprintf("ingested %d, processed %d", ingestedCount, processed)
				}
				return false, reading, nil
			},
			drive: func(ctx context.Context) error {
				// Execution catches up on its own once the follower holds the messages.
				if !behind {
					return nil
				}
				if e.L1 == nil {
					// The follower syncs from the sequencer's feed, which needs no nudge.
					return nil
				}
				// The follower syncs from its parent chain's inbox, and the test's
				// parent chains make blocks only on demand.
				return f.advanceParent(ctx)
			},
		})
		unsubscribeIngested()
		unsubscribeHeads()
		if err != nil && readErr != nil {
			return fmt.Errorf("%w (last read error: %w)", err, readErr)
		}
		if err != nil {
			return err
		}
		if err := e.checkHeaderAtTarget(seq, f, target); err != nil {
			return err
		}
	}
	return nil
}

func readFollowerCounts(ctx context.Context, f *L2Handle) (ingested, processed arbutil.MessageIndex, err error) {
	ingested, err = f.consensus.TxStreamer.GetMessageCount()
	if err != nil {
		return 0, 0, err
	}
	processed, err = f.consensus.TxStreamer.GetProcessedMessageCount(ctx)
	return ingested, processed, err
}

// checkHeaderAtTarget returns an error unless the follower's header at the
// target height has the sequencer's hash. Equal counts show the same height,
// not the same state.
func (e *Env) checkHeaderAtTarget(seq, f *L2Handle, target arbutil.MessageIndex) error {
	if target == 0 {
		return nil
	}
	lastMsgIdx := target - 1
	blockNum := new(big.Int).SetUint64(seq.gethExec().ExecEngine.MessageIndexToBlockNumber(lastMsgIdx))
	seqHeader, err := seq.Client.HeaderByNumber(e.Ctx, blockNum)
	if err != nil {
		return fmt.Errorf("sequencer header at block %v: %w", blockNum, err)
	}
	followerHeader, err := f.Client.HeaderByNumber(e.Ctx, blockNum)
	if err != nil {
		return fmt.Errorf("%s: header at block %v: %w", f.name, blockNum, err)
	}
	if seqHeader.Hash() != followerHeader.Hash() {
		return fmt.Errorf("%s: block %v hash %v, sequencer has %v", f.name, blockNum, followerHeader.Hash(), seqHeader.Hash())
	}
	return nil
}

// postedTarget is the message count of the parent chain's last batch, once the sequencer reads it,
// capped at `seqTarget` so a batch posted after the sequencer's count was read can't raise it.
func (e *Env) postedTarget(seqTarget arbutil.MessageIndex) (arbutil.MessageIndex, error) {
	count, err := e.L1.SequencerInbox().BatchCount(&bind.CallOpts{Context: e.Ctx})
	if err != nil || count.Sign() == 0 {
		return 0, err
	}
	batches := count.Uint64()
	if err := e.L2.waitForBatchCount(batches); err != nil {
		return 0, err
	}
	posted, err := e.L2.consensus.InboxTracker.GetBatchMessageCount(batches - 1)
	if err != nil {
		return 0, err
	}
	return min(seqTarget, posted), nil
}

// reachableTarget drops trailing batch-posting reports, which the poster leaves
// unbatched by default. The wait polls for got >= target, so a low target only
// ever finishes early, while one the poster never reaches hangs.
func reachableTarget(seq *L2Handle, target arbutil.MessageIndex) (arbutil.MessageIndex, error) {
	for target > 0 {
		msg, err := seq.consensus.TxStreamer.GetMessage(target - 1)
		if err != nil {
			return 0, err
		}
		if msg.Message.Header.Kind != arbostypes.L1MessageType_BatchPostingReport {
			break
		}
		target--
	}
	return target, nil
}

// PostSignedTxToDelayedInbox posts a signed L2 tx into the L1 delayed inbox and
// returns the L1 receipt, not the L2 one. It leaves the message queued, so a
// scenario that needs several released together posts each one and then
// advances L1 itself.
func (e *Env) PostSignedTxToDelayedInbox(delayedTx *types.Transaction) *types.Receipt {
	e.t.Helper()
	e.requireL1()
	opts := e.L1.Info.GetDefaultTransactOpts("User", e.Ctx)
	txbytes, err := delayedTx.MarshalBinary()
	e.Require(err, "MarshalBinary")
	wrapped := append([]byte{arbos.L2MessageKind_SignedTx}, txbytes...)
	return e.L1.Succeeds(e.L1.DelayedInbox().SendL2Message(&opts, wrapped))
}

// SendSignedTxViaL1 posts a signed L2 tx through the L1 delayed inbox, advances
// L1 past the delay, and waits for it to land on L2. Returns the L2 receipt.
func (e *Env) SendSignedTxViaL1(delayedTx *types.Transaction) *types.Receipt {
	e.t.Helper()
	e.PostSignedTxToDelayedInbox(delayedTx)
	e.L1.WaitForDelayBlocks()
	return e.L2.Succeeds(delayedTx, nil)
}

// SendSignedTxBatchViaL1 posts a batch of signed L2 txs through the delayed
// inbox in one L1 message, advances L1, and waits for each on L2.
func (e *Env) SendSignedTxBatchViaL1(txes types.Transactions) types.Receipts {
	e.t.Helper()
	e.requireL1()
	opts := e.L1.Info.GetDefaultTransactOpts("User", e.Ctx)
	e.L1.Succeeds(e.L1.DelayedInbox().SendL2Message(&opts, e.l2MessageBatchData(txes)))
	e.L1.WaitForDelayBlocks()
	receipts := make(types.Receipts, 0, len(txes))
	for _, tx := range txes {
		receipts = append(receipts, e.L2.Succeeds(tx, nil))
	}
	return receipts
}

// LookupL2Tx finds the single L2 submission tx generated by the L1 transaction
// behind l1Receipt (deposit / retryable / contract tx). Fails if not exactly one.
func (e *Env) LookupL2Tx(l1Receipt *types.Receipt) *types.Transaction {
	e.t.Helper()
	e.requireL1()
	bridge, err := arbnode.NewDelayedBridge(e.L1.Client, e.L1.Info.GetAddress("Bridge"), 0)
	e.Require(err, "NewDelayedBridge")
	messages, err := bridge.LookupMessagesInRange(e.Ctx, l1Receipt.BlockNumber, l1Receipt.BlockNumber, nil)
	e.Require(err, "LookupMessagesInRange")
	e.NotEmpty(messages, "LookupL2Tx: no message for submission")
	msgTypes := map[uint8]bool{
		arbostypes.L1MessageType_SubmitRetryable: true,
		arbostypes.L1MessageType_EthDeposit:      true,
		arbostypes.L1MessageType_L2Message:       true,
	}
	txTypes := map[uint8]bool{
		types.ArbitrumSubmitRetryableTxType: true,
		types.ArbitrumDepositTxType:         true,
		types.ArbitrumContractTxType:        true,
	}
	var submissionTxs []*types.Transaction
	chainID := e.L2.ChainID()
	for _, message := range messages {
		if !msgTypes[message.Message.Header.Kind] {
			continue
		}
		txs, _, err := arbos.ParseL2Transactions(message.Message, chainID, params.MaxDebugArbosVersionSupported)
		e.Require(err, "ParseL2Transactions")
		for _, tx := range txs {
			if txTypes[tx.Type()] {
				submissionTxs = append(submissionTxs, tx)
			}
		}
	}
	e.Len(submissionTxs, 1, "LookupL2Tx: expected exactly 1 submission tx")
	return submissionTxs[0]
}

const hookScope = "A node's Config and WithNodeConfig hooks run before it starts and see only the nodes built before it: env.L1, env.L2, each follower in WithFollower order, then env.L3 and its followers."

// requireL2 fails the scenario when `env.L2` isn't built yet. Calling it from the sequencer's
// own hooks always fails, because they run before `env.L2` is set.
func (e *Env) requireL2() {
	e.t.Helper()
	// `e.NotNil` isn't used because it would stop the goroutine on a dead env even when it
	// passes.
	if e.L2 == nil {
		e.Fail("env.L2 isn't built yet. " + hookScope)
	}
}

// requireL1 fails the scenario with a clear message if it lacks a parent chain.
func (e *Env) requireL1() {
	e.t.Helper()
	e.NotNil(e.L1, "L1 helper called on a non-L1 scenario; register it with systest.WithL1()")
}

func (e *Env) l2MessageBatchData(txes types.Transactions) []byte {
	e.t.Helper()
	l2Message := []byte{arbos.L2MessageKind_Batch}
	sizeBuf := make([]byte, 8)
	for _, tx := range txes {
		txBytes, err := tx.MarshalBinary()
		e.Require(err, "MarshalBinary")
		binary.BigEndian.PutUint64(sizeBuf, uint64(len(txBytes))+1)
		l2Message = append(l2Message, sizeBuf...)
		l2Message = append(l2Message, arbos.L2MessageKind_SignedTx)
		l2Message = append(l2Message, txBytes...)
	}
	return l2Message
}

// Go spawns fn in a goroutine. Errors and panics surface via t.Errorf and cancel env.Ctx;
// context.Canceled / DeadlineExceeded are ignored once env.Ctx is done. A FailNow
// in fn, such as a failing env.L2.Info helper, also cancels env.Ctx. Joined
// by the runner via wait() after env.Ctx is cancelled, so fn must observe ctx to exit.
//
// Use env.Group instead when the scenario waits for the work before asserting.
func (e *Env) Go(fn func() error) {
	e.running.Add(1)
	e.goWG.Go(func() {
		defer e.running.Add(-1)
		clean := false
		defer func() {
			if r := recover(); r != nil {
				e.guarded(func() { e.t.Errorf("env.Go panic: %v\n%s", r, debug.Stack()) })
			}
			if !clean && e.cancel != nil {
				e.cancel()
			}
		}()
		err := fn()
		// Suppress ctx errors only when our own ctx is done (teardown/timeout); a
		// wrapped deadline from an unrelated call mid-test is a real failure.
		if err == nil || suppressedAtShutdown(e.Ctx, err) {
			clean = true
			return
		}
		e.guarded(func() { e.t.Errorf("env.Go: %v", err) })
	})
}

// envWaitTimeout bounds how long env.wait() will block.
var envWaitTimeout = 30 * time.Second

// wait joins Go goroutines, aborting on ctx cancel or envWaitTimeout; reports an
// error if any are still in flight, then marks the env dead to silence late writes.
func (e *Env) wait(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		e.goWG.Wait()
		close(done)
	}()
	var failure string
	select {
	case <-done:
	case <-ctx.Done():
		if n := e.running.Load(); n > 0 {
			failure = fmt.Sprintf("env.Wait aborted (%v): %d scenario goroutine(s) still running; their pending failures are now suppressed", context.Cause(ctx), n)
		}
	case <-time.After(envWaitTimeout): //nolint:forbidigo // bounds a join on goroutines that may ignore ctx
		failure = fmt.Sprintf("env.Wait timed out after %v: %d scenario goroutine(s) still running; their pending failures are now suppressed — raise envWaitTimeout and rerun to surface the real error", envWaitTimeout, e.running.Load())
	}

	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	if failure != "" {
		e.t.Errorf("%s", failure)
	}
	e.reportUnreportedGroupErrors()
	e.dead = true
}

// Group errors live inside the group until something reports them. Callers hold asyncMu.
func (e *Env) reportUnreportedGroupErrors() {
	for i, g := range e.groups {
		err, waited := g.unreportedError()
		if err == nil || suppressedAtShutdown(e.Ctx, err) {
			continue
		}
		if waited {
			e.t.Errorf("env.Group %d: %v (recorded after Wait returned)", i, err)
			continue
		}
		e.t.Errorf("env.Group %d: %v (Wait was never called)", i, err)
	}
}

// guarded runs fn under the dead guard: once wait has marked the env dead, fn
// is dropped and the calling goroutine stopped instead of hitting a finished subtest.
func (e *Env) guarded(fn func()) {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	if e.dead {
		if e.Spec.Name != "" {
			log.Printf("systest: %q: dropped a test write after teardown (leaked goroutine)", e.Spec.Name)
		}
		runtime.Goexit()
	}
	if e.checking {
		fn()
		return
	}
	e.cancelIfAborted(fn)
}

// cancelIfAborted runs fn and cancels Ctx if fn panics or calls Goexit.
func (e *Env) cancelIfAborted(fn func()) {
	completed := false
	defer func() {
		if !completed && e.cancel != nil {
			e.cancel()
		}
	}()
	fn()
	completed = true
}

// reportFatal fails the scenario on a node fatal and cancels Ctx. It ignores
// dead, because node teardown runs after wait marks the env dead.
func (e *Env) reportFatal(err error) {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	if e.abandoned {
		log.Printf("systest: %q: fatal error from consensus node after its teardown was abandoned: %v", e.Spec.Name, err)
		return
	}
	e.t.Errorf("fatal error from consensus node: %v", testhelpers.WithStaleMachineHint(err))
	e.cancel()
}

func (e *Env) abandon() {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	e.abandoned = true
}

func (e *Env) leakedStop() bool {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	return e.stopLeaked
}

// boundedStop reports whether stop returned without panicking within teardownTimeout,
// cut short to end with the teardown stage it runs in.
// Without a scenario time limit, stop runs unbounded, as teardown does.
func (e *Env) boundedStop(what string, stop func()) bool {
	e.t.Helper()
	deadline, ok := e.Ctx.Deadline()
	if !ok {
		stop()
		return true
	}
	returned := false
	within := stopWithin(guardedTB{e.t, e}, what, teardownBound(deadline, e.stage.Load()), func() {
		stop()
		returned = true
	}, "its nodes are leaked")
	if within && returned {
		return true
	}
	if !within {
		teardownAbandoned.Store(true)
	}
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	e.stopLeaked = true
	return false
}

// guardedTB fails through guarded, because a stop can outlast the test that
// started it once teardown gives up on the scenario.
type guardedTB struct {
	testing.TB
	e *Env
}

func (g guardedTB) Errorf(format string, args ...any) {
	g.TB.Helper()
	g.e.guarded(func() { g.TB.Errorf(format, args...) })
}

// suppressedAtShutdown reports whether err is a ctx error to swallow because
// ctx itself is already done.
func suppressedAtShutdown(ctx context.Context, err error) bool {
	return ctx != nil && ctx.Err() != nil &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// Cleanup registers fn to run at teardown, last registered first, whether the
// scenario passed or failed.
//
// A cleanup registered while the nodes build, from a follower's config mutator,
// runs after the nodes stop, because a node may still use what fn stops. The
// Env's assertions and Ctx no longer work by then.
//
// A cleanup registered once the nodes are up runs after the scenario and its
// post-hooks return, before teardown cancels Ctx and stops the nodes. Ctx is live
// then unless a failure or the time limit canceled it. The paragraphs below apply
// to this kind only.
//
// Goroutines from Go and an unwaited Group are still running during cleanup.
// A goroutine that uses what fn closes has to tolerate the close, because Go
// reports any error that isn't a context error.
//
// A cleanup that fails an assertion or panics fails the scenario and cancels
// Ctx. The remaining cleanups and node teardown still run. Any scenario
// goroutine or cleanup may call Cleanup. Once the cleanups have run, Cleanup
// runs fn at once in the calling goroutine.
//
// A cleanup still running 30 seconds past Ctx's deadline fails the
// scenario and leaks its nodes. The older cleanups run only if that one returns.
func (e *Env) Cleanup(fn func()) {
	e.asyncMu.Lock()
	if e.building {
		e.asyncMu.Unlock()
		e.afterNodes.Cleanup(fn)
		return
	}
	if !e.cleanupsRan {
		e.cleanups = append(e.cleanups, fn)
		e.asyncMu.Unlock()
		return
	}
	e.asyncMu.Unlock()
	// Unlike a dead write in guarded, fn isn't dropped, because dropping it
	// would leak whatever it releases.
	fn()
}

// runCleanups runs the registered cleanups newest first, including any they
// register. Deferring the rest before each call keeps a Goexit from skipping them.
func (e *Env) runCleanups() {
	fn, ok := e.popCleanup()
	if !ok {
		return
	}
	defer e.runCleanups()
	defer e.recoverCleanup()
	e.cancelIfAborted(fn)
}

// recoverCleanup fails the test on a cleanup's panic. Once the env is dead it
// logs the panic instead, because an abandoned cleanup can outlive its test.
func (e *Env) recoverCleanup() {
	r := recover()
	if r == nil {
		return
	}
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	if e.dead {
		log.Printf("systest: %q: env.Cleanup panicked after its teardown was abandoned: %v\n%s", e.Spec.Name, r, debug.Stack())
		return
	}
	e.t.Errorf("env.Cleanup for %q panicked: %v\n%s", e.Spec.Name, r, debug.Stack())
}

func (e *Env) popCleanup() (func(), bool) {
	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	n := len(e.cleanups)
	if n == 0 {
		e.cleanupsRan = true
		return nil, false
	}
	fn := e.cleanups[n-1]
	e.cleanups = e.cleanups[:n-1]
	return fn, true
}

// Group returns a set of goroutines the scenario waits on, for the "start N
// workers, then assert on their combined result" shape.
//
// A Group is single use. Go registers workers, Wait joins them once.
func (e *Env) Group() *Group {
	if e.Ctx == nil {
		// Substituting Background here would leave Wait unbounded, quietly
		// breaking the one guarantee it makes.
		panic("systest: env.Group requires env.Ctx, which bounds Wait")
	}
	eg, ctx := errgroup.WithContext(e.Ctx)
	g := &Group{e: e, eg: eg, ctx: ctx, parent: e.Ctx}

	e.asyncMu.Lock()
	defer e.asyncMu.Unlock()
	if e.dead {
		// Same guard as guarded(), inlined because we already hold asyncMu.
		// Registering now would append past reportUnreportedGroupErrors and let Go
		// call Add on a goWG whose Wait has already returned.
		log.Printf("systest: %q: dropped an env.Group created after teardown (leaked goroutine)", e.Spec.Name)
		runtime.Goexit()
	}
	e.groups = append(e.groups, g)
	return g
}

// Group is a set of scenario goroutines joined by Wait. The first worker error
// cancels the group's context so the rest stop instead of running to
// completion, and Wait fails the scenario with that error.
type Group struct {
	e  *Env
	eg *errgroup.Group
	// ctx is the workers' context, canceled on the first error. parent is what
	// it derives from, which is what bounds Wait: ctx would abort Wait as soon
	// as a worker failed, before its siblings had been joined.
	ctx    context.Context
	parent context.Context
	// inFlight counts this group's unfinished workers, named when Wait aborts.
	inFlight atomic.Int64

	// mu covers all three together. waited has to be checked and acted on
	// atomically: a plain load would let a Go racing Wait reach eg.Go after
	// eg.Wait started, turning a clear panic into errgroup's "WaitGroup
	// misuse", which takes down the whole worker binary.
	mu       sync.Mutex
	waited   bool
	reported bool
	firstErr error
}

// Go starts fn as a worker in the group. Returning an error cancels ctx for the
// other workers, and Wait reports the first error received. A FailNow in fn
// cancels env.Ctx and leaves Wait nothing to report, because the test has
// already failed.
//
// Cancellation only reaches calls fn threads ctx through. The env.L2 and env.L1
// helpers are bound to env.Ctx, not to this ctx, so a worker built from them
// will not stop early. Pass ctx to the client calls that should observe the
// group, as in env.L2.Client.SendTransaction(ctx, tx).
func (g *Group) Go(fn func(context.Context) error) {
	// Held across eg.Go so Wait cannot start joining between the check and the
	// spawn. Workers block briefly in record() if they finish that fast.
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.waited {
		panic("systest: env.Group.Go called after Wait")
	}
	g.e.running.Add(1)
	g.inFlight.Add(1)
	g.e.goWG.Add(1)
	g.eg.Go(func() (err error) {
		// LIFO: recover runs first so a panic becomes the returned error, and
		// record lands before goWG.Done releases teardown's join.
		defer g.e.goWG.Done()
		defer g.e.running.Add(-1)
		defer g.inFlight.Add(-1)
		returned := false
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
			} else if !returned && g.e.cancel != nil {
				g.e.cancel()
			}
			g.record(err)
		}()
		err = fn(g.ctx)
		returned = true
		return err
	})
}

// Wait joins the group's workers and fails the scenario on the first error.
// It is bounded by env.Ctx, because errgroup.Wait alone would block forever on
// a worker that ignores its context and the runner only checks the deadline
// once the scenario returns.
func (g *Group) Wait() {
	g.e.t.Helper()
	g.mu.Lock()
	g.waited = true
	g.mu.Unlock()

	joined := make(chan error, 1)
	go func() { joined <- g.eg.Wait() }()

	var err error
	select {
	case err = <-joined:
	case <-g.parent.Done():
		// A canceled ctx is not itself a failure: workers observe it and
		// exit, and their errors are the ones worth reporting. Only a worker
		// that ignores ctx gets called out, after the same grace period
		// teardown allows for exactly that case.
		select {
		case err = <-joined:
		case <-time.After(envWaitTimeout): //nolint:forbidigo // grace period for workers that ignore ctx
			g.e.guarded(func() {
				g.e.t.Errorf("env.Group.Wait aborted (%v): %d worker(s) ignored ctx and are still running",
					context.Cause(g.parent), g.inFlight.Load())
			})
			// joined will never deliver, so fall through on what was captured.
			err = g.firstError()
		}
	}
	if err == nil || suppressedAtShutdown(g.parent, err) {
		return
	}
	// Before Require, which Goexits the scenario on failure.
	g.markReported()
	g.e.Require(err, "env.Group")
}

func (g *Group) record(err error) {
	if err == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.firstErr == nil {
		g.firstErr = err
	}
}

func (g *Group) firstError() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.firstErr
}

func (g *Group) markReported() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reported = true
}

func (g *Group) unreportedError() (err error, waited bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reported {
		return nil, g.waited
	}
	return g.firstErr, g.waited
}
