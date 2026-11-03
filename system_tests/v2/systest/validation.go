// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/pubsub"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/staker"
	"github.com/offchainlabs/nitro/util/redisutil"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
	testflag "github.com/offchainlabs/nitro/util/testhelpers/flag"
	"github.com/offchainlabs/nitro/validator/inputs"
	"github.com/offchainlabs/nitro/validator/server_api"
	"github.com/offchainlabs/nitro/validator/server_arb"
	"github.com/offchainlabs/nitro/validator/server_common"
	"github.com/offchainlabs/nitro/validator/valnode"
	valnoderedis "github.com/offchainlabs/nitro/validator/valnode/redis"
)

// configureValidation points a node at the shared valnode. It runs before the config hooks,
// which can point the node at another valnode.
func configureValidation(c *NodeConfig, valnodeURL string, chainTipRecorder, blockValidator bool) error {
	if valnodeURL == "" {
		return fmt.Errorf("systest: validation requires a valnode URL")
	}
	if len(c.Node.BlockValidator.ValidationServerConfigs) == 0 {
		return fmt.Errorf("systest: validation requires a ValidationServerConfigs entry")
	}
	if chainTipRecorder {
		c.Exec.RecordingDatabase.Mode = gethexec.BlockRecorderModeChainTip
	} else {
		c.Exec.Caching.StateScheme = string(StateSchemeHash)
		c.Exec.Caching.Archive = true
	}
	c.Node.BlockValidator.Enable = blockValidator
	c.Node.BlockValidator.ValidationServerConfigs[0].URL = valnodeURL
	return nil
}

// ValidatorKind picks the spawner behind a valnode's validation API. A valnode
// serves one kind only, because UseJit picks which spawner backs that API.
type ValidatorKind string

const (
	ValidatorJIT        ValidatorKind = "jit"
	ValidatorArbitrator ValidatorKind = "arbitrator"
)

// Valid reports whether k is a known validator kind.
func (k ValidatorKind) Valid() bool {
	switch k {
	case ValidatorJIT, ValidatorArbitrator:
		return true
	}
	return false
}

// validatorPool owns the worker binary's shared valnodes, one per kind.
type validatorPool struct {
	mu    sync.Mutex
	start func(context.Context, ValidatorKind) (*valnodeHandle, error)
	nodes map[ValidatorKind]*valnodeHandle
}

type valnodeHandle struct {
	stack   *node.Node
	valNode *valnode.ValidationNode
	wsURL   string
	cancel  context.CancelFunc
}

var validators = &validatorPool{start: startSharedValnode, nodes: map[ValidatorKind]*valnodeHandle{}}

// endpoint returns the WS URL of kind's shared valnode, which starts on first use.
func (p *validatorPool) endpoint(kind ValidatorKind) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h := p.nodes[kind]; h != nil {
		return h.wsURL, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	h, err := p.start(ctx, kind)
	if err != nil {
		cancel()
		return "", err
	}
	h.cancel = cancel
	p.nodes[kind] = h
	return h.wsURL, nil
}

func (p *validatorPool) shutdown() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for kind, h := range p.nodes {
		h.stop()
		h.cancel()
		delete(p.nodes, kind)
	}
}

// machinesAvailable reports whether any wasm machine is on disk.
func machinesAvailable() (bool, error) {
	locator, err := server_common.NewMachineLocator("")
	if err != nil {
		return false, fmt.Errorf("locating wasm machines: %w", err)
	}
	return len(locator.ModuleRoots()) > 0, nil
}

func mustValnodeURL(t *testing.T, kind ValidatorKind, missingMsg string) string {
	t.Helper()
	ok, err := machinesAvailable()
	if err != nil {
		t.Fatalf("systest: machinesAvailable: %v", err)
	}
	if !ok {
		t.Fatalf("systest: %s; run `make build-replay-env`", missingMsg)
	}
	url, err := validators.endpoint(kind)
	if err != nil {
		t.Fatalf("systest: start %s valnode: %v", kind, err)
	}
	return url
}

// Valnode is a validation node a test starts for itself with StartValnode.
type Valnode struct {
	// URL is the valnode's WebSocket endpoint, which a Config hook puts in
	// BlockValidator.ValidationServerConfigs.
	URL string
}

// StartValnode starts a valnode with cfg for one run and stops it after the
// nodes stop. Call it from a PreBuild's start. With Redis streams on, it creates
// the streams that a client on redis.TestValidationClientConfig leaves uncreated.
// With no module roots in cfg, the valnode serves the root the rollup deploys on.
// opts configure the valnode's arbitrator spawner, as server_arb.WithWrapper does.
func StartValnode(s *PreBuildEnv, cfg valnode.Config, opts ...server_arb.SpawnerOption) *Valnode {
	t := s.T
	t.Helper()
	streams := &cfg.Arbitrator.RedisValidationServerConfig
	if streams.Enabled() {
		if len(streams.ModuleRoots) == 0 {
			root := moduleRootFor(t, s.Spec)
			if root == (common.Hash{}) {
				t.Fatalf("systest: StartValnode: no wasm module root found under target/machines; run `make build-replay-env`")
			}
			streams.ModuleRoots = []string{root.Hex()}
		}
		if err := createValidationStreams(s.Ctx, streams); err != nil {
			t.Fatalf("systest: StartValnode: %v", err)
		}
	}
	h, err := startValnode(t.Context(), &cfg, opts...)
	if err != nil {
		t.Fatalf("systest: StartValnode: %v", err)
	}
	t.Cleanup(h.stop)
	return &Valnode{URL: h.wsURL}
}

func createValidationStreams(ctx context.Context, cfg *valnoderedis.ValidationServerConfig) error {
	client, err := redisutil.RedisClientFromURL(cfg.RedisURL)
	if err != nil {
		return err
	}
	defer client.Close()
	for _, root := range cfg.ModuleRoots {
		mr := common.HexToHash(root)
		for _, stream := range []string{server_api.RedisStreamForRoot(cfg.StreamPrefix, mr), server_api.RedisBoldStreamForRoot(cfg.StreamPrefix, mr)} {
			if err := pubsub.CreateStream(ctx, stream, client); err != nil {
				return fmt.Errorf("creating stream %s: %w", stream, err)
			}
		}
	}
	return nil
}

func startSharedValnode(ctx context.Context, kind ValidatorKind) (*valnodeHandle, error) {
	conf := valnode.TestValidationConfig
	conf.UseJit = kind == ValidatorJIT
	return startValnode(ctx, &conf)
}

// startValnode brings up a standalone validation node.
func startValnode(ctx context.Context, conf *valnode.Config, opts ...server_arb.SpawnerOption) (*valnodeHandle, error) {
	stackConf := node.DefaultConfig
	stackConf.HTTPPort = 0
	stackConf.HTTPHost = ""
	stackConf.AuthPort = 0
	stackConf.DataDir = ""
	stackConf.WSHost = "127.0.0.1"
	stackConf.WSPort = 0
	stackConf.WSModules = []string{server_api.Namespace}
	stackConf.P2P.NoDiscovery = true
	stackConf.P2P.ListenAddr = ""
	stackConf.DBEngine = env.GetTestDatabaseEngine()
	valnode.EnsureValidationExposedViaAuthRPC(&stackConf)

	stack, err := node.New(&stackConf)
	if err != nil {
		return nil, fmt.Errorf("valnode node.New: %w", err)
	}
	valNode, err := valnode.CreateValidationNode(func() *valnode.Config { return conf }, stack, nil, opts...)
	if err != nil {
		closeStack("valnode", stack)
		return nil, fmt.Errorf("CreateValidationNode: %w", err)
	}
	if err := stack.Start(); err != nil {
		closeStack("valnode", stack)
		return nil, fmt.Errorf("valnode stack.Start: %w", err)
	}
	if err := valNode.Start(ctx); err != nil {
		closeStack("valnode", stack)
		return nil, fmt.Errorf("valnode start: %w", err)
	}
	return &valnodeHandle{stack: stack, valNode: valNode, wsURL: stack.WSEndpoint()}, nil
}

func (h *valnodeHandle) stop() {
	h.valNode.Stop() // join spawner goroutines before closing the stack
	closeStack("valnode", h.stack)
}

// validateToHead is the first post-hook of every validating test: it waits for every
// block validator in the topology to validate every message the scenario produced, then
// checks each validating node's block recorder.
func validateToHead(e *Env) error {
	if err := e.requireRunning(); err != nil {
		return err
	}
	var validating []*L2Handle
	var bvs []*staker.BlockValidator
	for _, h := range append([]*L2Handle{e.L2}, e.L2Followers...) {
		if h != nil && h.consensus != nil && h.consensus.BlockValidator != nil {
			validating = append(validating, h)
			bvs = append(bvs, h.consensus.BlockValidator)
		}
	}
	if len(bvs) == 0 {
		return fmt.Errorf("validation requested but block validator not configured")
	}
	kind := e.Spec.validator.Unwrap()
	for _, bv := range bvs {
		for _, s := range bv.ExecutionSpawners() {
			// A cranelift JIT spawner names itself "jit-cranelift".
			if !strings.HasPrefix(s.Name(), string(kind)) {
				return fmt.Errorf("validation used the %q spawner, want %s", s.Name(), kind)
			}
		}
	}
	pos, err := waitValidated(e, bvs)
	if err != nil {
		return err
	}
	if e.Spec.ChainTipRecorder {
		for _, h := range validating {
			recorder, ok := h.execNode.Recorder.(*gethexec.ChainTipBlockRecorder)
			if !ok {
				return fmt.Errorf("validation used %T, want the chain-tip block recorder", h.execNode.Recorder)
			}
			if recorder.ServedTipRecordings() == 0 {
				return fmt.Errorf("the chain-tip block recorder served no recordings")
			}
		}
		return nil
	}
	for _, h := range validating {
		if err := checkLegacyRecorderRefs(e, h, pos); err != nil {
			return err
		}
	}
	return nil
}

// Beyond the blocks still awaiting validation, the legacy recorder keeps state for its
// newest header, its last valid header, and the candidate to replace it.
const legacyRecorderKeptRefs = 3

// checkLegacyRecorderRefs trims h's legacy block recorder, then fails when its references
// exceed legacyRecorderKeptRefs plus what preparing the blocks after pos holds.
func checkLegacyRecorderRefs(e *Env, h *L2Handle, pos arbutil.MessageIndex) error {
	recorder, ok := h.execNode.Recorder.(*gethexec.BlockRecorder)
	if !ok {
		return fmt.Errorf("validation used %T, want the legacy block recorder", h.execNode.Recorder)
	}
	recorder.TrimAllPrepared()
	refs := recorder.RecordingDBReferenceCount()
	head, err := h.Client.BlockNumber(e.Ctx)
	if err != nil {
		return fmt.Errorf("%s head: %w", h.name, err)
	}
	limit := uint64(legacyRecorderKeptRefs)
	if head > uint64(pos) {
		// Preparing a range also holds the block before it, which here is pos.
		limit += head - uint64(pos) + 1
	}
	if refs < 0 || uint64(refs) > limit {
		return fmt.Errorf("%s's legacy block recorder holds %d recording database references, want at most %d", h.name, refs, limit)
	}
	return nil
}

// WaitForValidation waits until this node's block validator has validated every
// message the scenario has produced so far. It fails on a node without Validates.
func (h *L2Handle) WaitForValidation() {
	h.e.t.Helper()
	bv := h.consensus.BlockValidator
	h.e.NotNil(bv, "%s runs no block validator; give it systest.Validates()", h.name)
	_, err := waitValidated(h.e, []*staker.BlockValidator{bv})
	h.e.Require(err)
}

// ValidateMessage fails the scenario unless the message at pos validates on this node's
// valnode. It needs Validates or ValidatesOnRequest.
func (h *L2Handle) ValidateMessage(pos arbutil.MessageIndex) {
	h.e.t.Helper()
	sbv := h.statelessValidator(pos)
	valid, end, err := sbv.ValidateResult(h.e.Ctx, pos, false, sbv.GetLatestWasmModuleRoot())
	h.e.Require(err, "validating message %d on %s", pos, h.name)
	h.e.True(valid, "message %d failed validation on %s, ending at %v", pos, h.name, end)
}

// ValidationInputsAt returns what a validator reads to validate the message at pos. It
// needs Validates or ValidatesOnRequest.
func (h *L2Handle) ValidationInputsAt(pos arbutil.MessageIndex, targets ...rawdb.WasmTarget) server_api.InputJSON {
	h.e.t.Helper()
	inputJSON, err := h.statelessValidator(pos).ValidationInputsAt(h.e.Ctx, pos, targets...)
	h.e.Require(err, "validation inputs for message %d on %s", pos, h.name)
	return inputJSON
}

// RecordBlockInputs writes block's validation inputs for targets to a JSON file the
// --recordBlockInputs.* flags place, under the run name by default. No targets means the WAVM, wasm,
// and local targets. It writes only when --recordBlockInputs.enable is set. It needs Validates or
// ValidatesOnRequest either way.
func (h *L2Handle) RecordBlockInputs(block uint64, targets ...rawdb.WasmTarget) {
	h.e.t.Helper()
	// Checked before the flag, so a scenario that lacks the role fails in CI and not only when recording.
	h.requireStatelessValidator()
	if !*testflag.RecordBlockInputsEnable {
		return
	}
	slug := *testflag.RecordBlockInputsWithSlug
	if slug == "" {
		// A flat slug keeps a recording one level under the base dir whatever matrix cells the run name adds.
		slug = strings.ReplaceAll(h.e.t.Name(), "/", "_")
	}
	options := []inputs.WriterOption{
		inputs.WithSlug(slug),
		inputs.WithTimestampDirEnabled(*testflag.RecordBlockInputsWithTimestampDirEnabled),
		inputs.WithBlockIdInFileNameEnabled(*testflag.RecordBlockInputsWithBlockIdInFileNameEnabled),
	}
	if dir := *testflag.RecordBlockInputsWithBaseDir; dir != "" {
		options = append(options, inputs.WithBaseDir(dir))
	}
	writer, err := inputs.NewWriter(options...)
	h.e.Require(err, "validation inputs writer")
	pos, err := arbutil.BlockNumberToMessageIndex(block, h.consensus.TxStreamer.ChainConfig().ArbitrumChainParams.GenesisBlockNum)
	h.e.Require(err, "message index of block %d", block)
	if len(targets) == 0 {
		targets = []rawdb.WasmTarget{rawdb.TargetWavm, rawdb.TargetWasm, rawdb.LocalTarget()}
	}
	inputJSON := h.ValidationInputsAt(pos, targets...)
	h.e.Require(writer.Write(&inputJSON), "writing validation inputs for block %d on %s", block, h.name)
}

// statelessValidator returns h's stateless validator once h has read the batch holding
// pos, which the validator needs to find the message's position. A follower reads that
// batch only from parent-chain blocks, which the wait mines.
func (h *L2Handle) statelessValidator(pos arbutil.MessageIndex) *staker.StatelessBlockValidator {
	h.e.t.Helper()
	sbv := h.requireStatelessValidator()
	source := h.consensus.GetParentChainDataSource()
	h.e.NotNil(source, "%s reads no parent chain batches", h.name)
	h.e.WaitForL1State(fmt.Sprintf("%s to read the batch holding message %d", h.name, pos), func() bool {
		_, found, err := source.FindInboxBatchContainingMessage(pos)
		return err == nil && found
	})
	return sbv
}

func (h *L2Handle) requireStatelessValidator() *staker.StatelessBlockValidator {
	h.e.t.Helper()
	sbv := h.consensus.StatelessBlockValidator
	// The node drops a validator that fails to start and logs "validation not set up".
	h.e.NotNil(sbv, "%s has no stateless validator; give it systest.ValidatesOnRequest(), or check the log for a failed start", h.name)
	return sbv
}

// waitValidated waits until every one of bvs has validated past the sequencer's last
// block with a scenario tx, and returns that block's message index.
func waitValidated(e *Env, bvs []*staker.BlockValidator) (arbutil.MessageIndex, error) {
	// Trailing internal-tx-only blocks are never validated on their own; wait
	// only up to the last block carrying a scenario tx (v1 block_validator_test parity).
	block, err := e.L2.Client.BlockByNumber(e.Ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("validation head: %w", err)
	}
	for !hasUsefulTx(block) {
		if block.NumberU64() == 0 {
			return 0, fmt.Errorf("validation requested but the chain produced no messages")
		}
		block, err = e.L2.Client.BlockByHash(e.Ctx, block.ParentHash())
		if err != nil {
			return 0, fmt.Errorf("validation walk-back: %w", err)
		}
	}
	// Block number equals message index on these chains (genesis = message 0).
	pos := arbutil.MessageIndex(block.NumberU64())
	// Subscribe before the first read, so a change in between wakes the wait
	// rather than being missed.
	validated, unsubscribe := subscribeValidatedAll(bvs)
	defer unsubscribe()
	// Every validator has to be past pos in the same round, because a reorg
	// can drop one back below it while another is still catching up.
	if err := e.await(waitSpec{
		desc:    fmt.Sprintf("block validation past message %d", pos),
		signals: []<-chan struct{}{validated},
		check: func() (bool, string, error) {
			lowest := lowestValidated(bvs)
			return lowest > pos, fmt.Sprint(lowest), nil
		},
		// Followers validate only what they sync from the L1 inbox, and the
		// simulated L1 only mines on demand.
		drive: e.L1.commitEmptyBlock,
	}); err != nil {
		return 0, err
	}
	return pos, nil
}

// subscribeValidatedAll merges every validator's signal into one channel, so
// one wait can watch them all.
func subscribeValidatedAll(bvs []*staker.BlockValidator) (<-chan struct{}, func()) {
	signals := make([]<-chan struct{}, 0, len(bvs))
	stops := make([]func(), 0, len(bvs))
	for _, bv := range bvs {
		validated, unsubscribe := bv.SubscribeValidated()
		signals = append(signals, validated)
		stops = append(stops, unsubscribe)
	}
	merged, stopMerge := mergeSignals(signals...)
	return merged, func() {
		stopMerge()
		for _, stop := range stops {
			stop()
		}
	}
}

// lowestValidated reports the count of the validator furthest behind.
func lowestValidated(bvs []*staker.BlockValidator) arbutil.MessageIndex {
	lowest := bvs[0].GetValidated()
	for _, bv := range bvs[1:] {
		lowest = min(lowest, bv.GetValidated())
	}
	return lowest
}

// verifyStaked is the post-hook of every test with a staking node: it waits until
// a validator is staked and an assertion beyond genesis exists on the rollup.
func verifyStaked(e *Env) error {
	if err := e.requireRunning(); err != nil {
		return err
	}
	deployInfo := e.L2.consensus.DeployInfo
	rollup, err := rollupgen.NewRollupUserLogic(deployInfo.Rollup, e.L1.Client)
	if err != nil {
		return fmt.Errorf("NewRollupUserLogic: %w", err)
	}
	filterer, err := rollupgen.NewRollupUserLogicFilterer(deployInfo.Rollup, e.L1.Client)
	if err != nil {
		return fmt.Errorf("NewRollupUserLogicFilterer: %w", err)
	}
	opts := &bind.CallOpts{Context: e.Ctx}
	heads, unsubscribe := e.L1.subscribeHeads(e.Ctx)
	defer unsubscribe()
	return e.await(waitSpec{
		desc:    "a staked assertion on the rollup",
		signals: []<-chan struct{}{heads},
		check: func() (bool, string, error) {
			stakers, err := rollup.StakerCount(opts)
			if err != nil {
				return false, "", fmt.Errorf("StakerCount: %w", err)
			}
			assertions, err := assertionsBeyondGenesis(e.Ctx, filterer, deployInfo.DeployedAt)
			if err != nil {
				return false, "", err
			}
			last := fmt.Sprintf("stakers=%d, assertions beyond genesis=%d", stakers, assertions)
			return stakers >= 1 && assertions >= 1, last, nil
		},
		drive: e.L1.commitEmptyBlock,
	})
}

// assertionsBeyondGenesis counts posted assertions, excluding the genesis assertion,
// which the rollup emits with a zero parent hash when it initializes.
func assertionsBeyondGenesis(ctx context.Context, filterer *rollupgen.RollupUserLogicFilterer, deployedAt uint64) (uint64, error) {
	it, err := filterer.FilterAssertionCreated(&bind.FilterOpts{Context: ctx, Start: deployedAt}, nil, nil)
	if err != nil {
		return 0, fmt.Errorf("FilterAssertionCreated: %w", err)
	}
	defer it.Close()
	var count uint64
	for it.Next() {
		if it.Event.ParentAssertionHash != ([32]byte{}) {
			count++
		}
	}
	if err := it.Error(); err != nil {
		return 0, fmt.Errorf("AssertionCreated logs: %w", err)
	}
	return count, nil
}

// hasUsefulTx reports whether the block carries any non-internal transaction.
func hasUsefulTx(block *types.Block) bool {
	for _, tx := range block.Transactions() {
		if tx.Type() != types.ArbitrumInternalTxType {
			return true
		}
	}
	return false
}
