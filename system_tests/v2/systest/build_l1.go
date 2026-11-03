// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/bold/testing/setup"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	nitroinit "github.com/offchainlabs/nitro/cmd/nitro/init"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
)

// defaultL1Accounts are funded at L1 genesis: RollupOwner deploys the rollup,
// Sequencer is batch poster + data signer, User drives the delayed inbox.
// Validator is the first staking node's account.
var defaultL1Accounts = []string{"RollupOwner", "Sequencer", "Validator", "User"}

// l1AccountsFor adds the staker accounts past Validator, which defaultL1Accounts
// already funds.
func l1AccountsFor(spec Spec) []string {
	out := slices.Clone(defaultL1Accounts)
	for i := 1; i < stakerAccounts(spec); i++ {
		out = append(out, stakerAccount(i))
	}
	return out
}

// stakerAccounts counts the ValidatorN accounts: one per staking node, then the
// Safe's extra owners.
func stakerAccounts(spec Spec) int {
	return spec.stakers + spec.fastConfirm.UnwrapOr(FastConfirmer{}).extraOwners
}

// stakerAccount names the parent-chain account the staking node at index i posts
// from, counting the sequencer first and then followers in WithFollower order.
func stakerAccount(i int) string {
	if i == 0 {
		return "Validator"
	}
	return fmt.Sprintf("Validator%d", i+1)
}

func stakerTxOpts(ctx context.Context, info *arbtest.BlockchainTestInfo, staker int) *bind.TransactOpts {
	opts := info.GetDefaultTransactOpts(stakerAccount(staker), ctx)
	return &opts
}

const (
	blockChallengeLeafHeight     = uint64(1 << 5)
	bigStepChallengeLeafHeight   = uint64(1 << 10)
	smallStepChallengeLeafHeight = uint64(1 << 10)
)

// sequencerCredentials derives the batch-poster transactor and feed data signer
// from the funded Sequencer account on the parent chain.
func sequencerCredentials(ctx context.Context, parentInfo *arbtest.BlockchainTestInfo) (*bind.TransactOpts, signature.DataSignerFunc) {
	opts := parentInfo.GetDefaultTransactOpts("Sequencer", ctx)
	return &opts, signature.DataSignerFromPrivateKey(parentInfo.GetInfoWithPrivKey("Sequencer").PrivateKey)
}

// buildL1L2Node brings up an L1 parent chain, deploys the rollup, and starts a
// sequencer L2 wired to it, filling e.L1 and e.L2. overrides gains the
// pre-builds' config mutators, which the followers apply too.
func buildL1L2Node(t *testing.T, ctx context.Context, e *Env, overrides *overrides) func() {
	t.Helper()
	spec := e.Spec

	chainConfig := chainConfigFor(t, spec, *overrides)

	rb := rollbackGuard{e: e}
	defer rb.run()

	l1 := createL1Chain(t, ctx, spec)
	closeL1Chain := l1.close
	rb.stage(closeL1Chain)

	wasmModuleRoot := moduleRootFor(t, spec)
	if wasmModuleRoot == (common.Hash{}) {
		t.Fatalf("no wasm module root found under target/machines; run `make build-replay-env`")
	}

	deployParams := rollupDeployParamsFor(t, ctx, spec, l1.info, l1.client)
	rollupConfig := overrides.RollupConfig
	addresses, initMsg := deployRollup(t, ctx, l1.info, l1.client, chainConfig, wasmModuleRoot, deployParams, true, rollupConfig)
	registerRollup(l1.info, addresses)

	seqTxOpts, dataSigner := sequencerCredentials(ctx, l1.info)
	e.L1 = l1.handle(e)
	e.L1.rollup = addresses
	e.L1.redeploy = func(t testing.TB, ctx context.Context) *chaininfo.RollupAddresses {
		addresses, _ := deployRollup(t, ctx, l1.info, l1.client, chainConfig, wasmModuleRoot, deployParams, true, rollupConfig)
		return addresses
	}
	l2Info := newL2Info(t, chainConfig, overrides.InitData)
	*overrides = e.startPreBuilds(ctx, *overrides, l2Info)
	if overrides.coordinator != nil {
		overrides.coordinator.writePriorities(e, coordinatorMembers(*overrides))
	}
	cfg, addressFilter := configureSequencer(t, e, spec, *overrides, arbnode.ConfigDefaultL1Test(), addresses)
	// v1's BuildL1 sets this too. The batch poster's gas-delta probe is
	// unreliable on Amsterdam.
	if l1.fork >= forks.Amsterdam && cfg.Node.BatchPoster.ParentChainEip7623 == "auto" {
		cfg.Node.BatchPoster.ParentChainEip7623 = "yes"
	}
	var validatorTxOpts *bind.TransactOpts
	if overrides.Sequencer.stakes {
		validatorTxOpts = stakerTxOpts(ctx, l1.info, 0)
	}
	l2Handle := &L2Handle{
		ChainHandle:   ChainHandle{Info: l2Info, e: e, name: "l2"},
		addressFilter: addressFilter,
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: cfg.Node, execCfg: cfg.Exec, stackCfg: cfg.Stack, chainCfg: chainConfig, arbOSInit: spec.arbOSInit,
			initData: l2Info.ArbInitData, initMsg: initMsg, l1Client: l1.client, addresses: cfg.Rollup,
			validatorTxOpts: validatorTxOpts, posterTxOpts: seqTxOpts, dataSigner: dataSigner, blobReader: l1.blobReader, wasmRoot: wasmModuleRoot,
			trieNoAsyncFlush: cfg.TrieNoAsyncFlush, noHistoryIndexDelay: cfg.NoHistoryIndexDelay,
		},
	}
	if overrides.Sequencer.parentChainFaults {
		l2Handle.boot.injectParentChainFaults()
	}
	bootNode(l2Handle)
	cleanup := func() {
		l2Handle.stopNode()
		closeL1Chain()
	}
	rb.stage(cleanup)
	if overrides.coordinator != nil {
		e.WaitForChosenSequencer(l2Handle)
	}
	becomeChainOwner(t, ctx, spec, l2Handle.Client, l2Handle.Info)

	e.L2 = l2Handle

	rb.commit()
	return cleanup
}

// newParentChain builds the parent chain an L2 node's exec and consensus nodes
// share. Its l1Reader's poll loop never starts, because the consensus node
// builds and owns its own started reader.
func newParentChain(t *testing.T, ctx context.Context, parentClient *ethclient.Client, nodeConfig *arbnode.Config) *parent.ParentChain {
	t.Helper()
	parentChainID, err := parentClient.ChainID(ctx)
	if err != nil {
		t.Fatalf("parent chain ID: %v", err)
	}
	nodeFetcher := newConfigFetcher(nodeConfig)
	l1Reader := newL1Reader(t, ctx, parentClient, func() *headerreader.Config {
		return &nodeFetcher.Get().ParentChainReader
	})
	return parent.NewParentChainWithConfig(ctx, parentChainID, l1Reader,
		func() *parent.Config { return &parent.TestConfig })
}

// newL1Reader builds a parent-chain header reader over l1Client.
func newL1Reader(t *testing.T, ctx context.Context, l1Client *ethclient.Client, cfg func() *headerreader.Config) *headerreader.HeaderReader {
	t.Helper()
	arbSys, err := precompilesgen.NewArbSys(types.ArbSysAddress, l1Client)
	if err != nil {
		t.Fatalf("NewArbSys: %v", err)
	}
	l1Reader, err := headerreader.New(ctx, l1Client, cfg, arbSys)
	if err != nil {
		t.Fatalf("headerreader.New: %v", err)
	}
	return l1Reader
}

// l1Chain is a started parent chain and the pieces callers drive it through.
type l1Chain struct {
	info       *arbtest.BlockchainTestInfo
	client     *ethclient.Client
	miner      *externall1.MiningClient
	fork       forks.Fork
	blobReader containers.Option[daprovider.BlobReader]
	httpURL    string
	close      func()
}

func (c l1Chain) handle(e *Env) *L1Handle {
	return &L1Handle{
		ChainHandle: ChainHandle{Client: c.client, Info: c.info, e: e, name: "l1"},
		miner:       c.miner,
		httpURL:     c.httpURL,
	}
}

// createL1Chain starts the pinned upstream geth for the NITRO_TEST_L1_FORK
// preset, funding the spec's L1 accounts at genesis.
func createL1Chain(t *testing.T, ctx context.Context, spec Spec) l1Chain {
	t.Helper()
	fork := externall1.ResolveFork(t)
	l1Info := arbtest.NewL1TestInfo(t)
	l1Info.GenerateAccount("Faucet")
	for _, acct := range l1AccountsFor(spec) {
		l1Info.GenerateAccount(acct)
	}
	if fork >= forks.Amsterdam {
		l1Info.TransferGas = max(l1Info.TransferGas, externall1.AmsterdamNewAccountTransferGas)
		l1Info.NewAccountTransferGas = externall1.AmsterdamNewAccountTransferGas
	}
	alloc := make(map[common.Address]*big.Int, len(l1Info.Accounts))
	for _, account := range l1Info.Accounts {
		alloc[account.Address] = new(big.Int).SetUint64(math.MaxInt64)
	}
	faucet := l1Info.GetAddress("Faucet")
	// Not near 2^256, because the priority fees the Faucet collects as coinbase
	// would wrap its balance to near zero.
	alloc[faucet] = new(big.Int).Lsh(common.Big1, 255)
	l1 := externall1.Start(t, ctx, externall1.Params{
		Fork:     fork,
		Alloc:    alloc,
		BaseFee:  big.NewInt(50 * params.GWei),
		Coinbase: faucet,
		// A nil map leaves the pin staleness check on for a custom geth binary.
		GenesisOverrides: spec.l1GenesisOverrides,
		HTTP:             spec.l1HTTP,
	})
	return l1Chain{
		info:       l1Info,
		client:     l1.Client,
		miner:      l1.MiningClient,
		fork:       fork,
		blobReader: containers.Some[daprovider.BlobReader](l1.BlobReader),
		httpURL:    l1.HTTPEndpoint,
		close:      l1.Close,
	}
}

// The confirmation deadline reads the parent assertion's config hash, which
// genesis freezes. Nothing can stretch the period after the deploy.
const (
	defaultConfirmPeriodBlocks = 120
	// fastConfirmPeriodBlocks is v1's production value, out of reach of any
	// scenario's own mining inside its budget.
	fastConfirmPeriodBlocks = 45818
)

// rollupDeployParams are the deploy fields fast confirmation and ReferenceDA set.
type rollupDeployParams struct {
	ConfirmPeriodBlocks   uint64
	AnyTrustFastConfirmer common.Address
	CustomDAOsp           common.Address
}

// rollupDeployParamsFor returns the deploy params spec asks for, deploying the
// Safe when SafeConfirms is the fast confirmer and the ReferenceDA contracts under
// DAReferenceDA.
func rollupDeployParamsFor(
	t *testing.T,
	ctx context.Context,
	spec Spec,
	parentInfo *arbtest.BlockchainTestInfo,
	parentClient *ethclient.Client,
) rollupDeployParams {
	t.Helper()

	p := rollupDeployParams{ConfirmPeriodBlocks: defaultConfirmPeriodBlocks}
	if spec.fastConfirm.IsSome() {
		p = rollupDeployParams{ConfirmPeriodBlocks: fastConfirmPeriodBlocks, AnyTrustFastConfirmer: parentInfo.GetAddress(stakerAccount(0))}
		if spec.fastConfirm.Unwrap().safe {
			owners := make([]common.Address, stakerAccounts(spec))
			for i := range owners {
				owners[i] = parentInfo.GetAddress(stakerAccount(i))
			}
			p.AnyTrustFastConfirmer = deployFastConfirmSafe(t, ctx, parentInfo, parentClient, owners)
		}
	}
	if spec.DA == DAReferenceDA {
		p.CustomDAOsp = deployReferenceDAContracts(t, ctx, parentInfo, parentClient)
	}
	return p
}

// deployRollup deploys the BOLD rollup contracts and returns the rollup addresses
// plus the parsed init message read back from the parent chain's inbox.
func deployRollup(
	t testing.TB,
	ctx context.Context,
	parentInfo *arbtest.BlockchainTestInfo,
	parentClient *ethclient.Client,
	chainConfig *params.ChainConfig,
	wasmModuleRoot common.Hash,
	deployParams rollupDeployParams,
	useBlobs bool,
	cfgOverrides []func(*rollupgen.Config),
) (*chaininfo.RollupAddresses, *arbostypes.ParsedInitMessage) {
	t.Helper()

	rollupOwnerOpts := parentInfo.GetDefaultTransactOpts("RollupOwner", ctx)
	serializedChainConfig, err := json.Marshal(chainConfig)
	if err != nil {
		t.Fatalf("marshal chainConfig: %v", err)
	}

	stakeToken, tx, _, err := localgen.DeployTestWETH9(&rollupOwnerOpts, parentClient, "Weth", "WETH")
	if err != nil {
		t.Fatalf("DeployTestWETH9: %v", err)
	}
	if _, err := ensureTxSucceeded(ctx, parentClient, tx); err != nil {
		t.Fatalf("stake token deploy tx: %v", err)
	}

	cfg := rollupgen.Config{
		MiniStakeValues:     []*big.Int{big.NewInt(5), big.NewInt(4), big.NewInt(3), big.NewInt(2), big.NewInt(1)},
		ConfirmPeriodBlocks: deployParams.ConfirmPeriodBlocks,
		StakeToken:          stakeToken,
		BaseStake:           big.NewInt(1),
		WasmModuleRoot:      wasmModuleRoot,
		Owner:               rollupOwnerOpts.From,
		LoserStakeEscrow:    rollupOwnerOpts.From,
		// DeployFullRollupStack overrides this with RollupStackConfig.MinimumAssertionPeriod.
		MinimumAssertionPeriod: big.NewInt(0),
		ValidatorAfkBlocks:     201600,
		ChainId:                chainConfig.ChainID,
		ChainConfig:            string(serializedChainConfig),
		SequencerInboxMaxTimeVariation: rollupgen.ISequencerInboxMaxTimeVariation{
			DelayBlocks:   big.NewInt(60 * 60 * 24 / 15),
			FutureBlocks:  big.NewInt(12),
			DelaySeconds:  big.NewInt(60 * 60 * 24),
			FutureSeconds: big.NewInt(60 * 60),
		},
		LayerZeroBlockEdgeHeight:     new(big.Int).SetUint64(blockChallengeLeafHeight),
		LayerZeroBigStepEdgeHeight:   new(big.Int).SetUint64(bigStepChallengeLeafHeight),
		LayerZeroSmallStepEdgeHeight: new(big.Int).SetUint64(smallStepChallengeLeafHeight),
		GenesisAssertionState: rollupgen.AssertionState{
			GlobalState:    rollupgen.GlobalState{},
			MachineStatus:  1, // Finished
			EndHistoryRoot: [32]byte{},
		},
		GenesisInboxCount:          common.Big0,
		AnyTrustFastConfirmer:      deployParams.AnyTrustFastConfirmer,
		NumBigStepLevel:            3,
		ChallengeGracePeriodBlocks: 3,
		// Threshold 0 leaves the delay buffer off, matching v1's default, so the
		// delayed-inbox scenarios keep the batch-posting deadline they were written against.
		BufferConfig: rollupgen.BufferConfig{
			Threshold:            0,
			Max:                  14400,
			ReplenishRateInBasis: 500,
		},
		// At 0 the rollup reports the parent chain's current base fee, and the deploy's
		// own blocks decay that to 1 wei, which zeroes every L1 data cost ArbOS charges.
		DataCostEstimate: new(big.Int).Set(arbostypes.DefaultInitialL1BaseFee),
	}
	for _, f := range cfgOverrides {
		f(&cfg)
	}

	boldAddresses, err := setup.DeployFullRollupStack(
		ctx,
		parentClient,
		&rollupOwnerOpts,
		parentInfo.GetAddress("Sequencer"),
		cfg,
		setup.RollupStackConfig{UseBlobs: useBlobs, MinimumAssertionPeriod: cfg.MinimumAssertionPeriod.Int64(), CustomDAOsp: deployParams.CustomDAOsp},
	)
	if err != nil {
		t.Fatalf("DeployFullRollupStack: %v", err)
	}
	addresses := &chaininfo.RollupAddresses{
		Bridge:                 boldAddresses.Bridge,
		Inbox:                  boldAddresses.Inbox,
		SequencerInbox:         boldAddresses.SequencerInbox,
		Rollup:                 boldAddresses.Rollup,
		NativeToken:            common.Address{},
		UpgradeExecutor:        boldAddresses.UpgradeExecutor,
		ValidatorUtils:         boldAddresses.ValidatorUtils,
		ValidatorWalletCreator: boldAddresses.ValidatorWalletCreator,
		StakeToken:             stakeToken,
		DeployedAt:             boldAddresses.DeployedAt,
	}

	initMsg, err := nitroinit.GetConsensusParsedInitMsg(ctx, true, chainConfig.ChainID, parentClient, addresses, chainConfig)
	if err != nil {
		t.Fatalf("GetConsensusParsedInitMsg: %v", err)
	}
	return addresses, initMsg
}

// registerRollup names addresses' contracts in parentInfo, which is where
// scenarios look up the run's rollup.
func registerRollup(parentInfo *arbtest.BlockchainTestInfo, addresses *chaininfo.RollupAddresses) {
	parentInfo.SetContract("Bridge", addresses.Bridge)
	parentInfo.SetContract("SequencerInbox", addresses.SequencerInbox)
	parentInfo.SetContract("Inbox", addresses.Inbox)
	parentInfo.SetContract("UpgradeExecutor", addresses.UpgradeExecutor)
}

// DeployRollup deploys a second rollup for the run's chain with the run's deploy
// settings, and leaves env.L1.Info naming the run's own rollup. A node reads the
// second rollup once a Config hook sets the node's NodeConfig.Rollup.
func DeployRollup(s *PreBuildEnv) chaininfo.RollupAddresses {
	s.T.Helper()
	if s.L1 == nil {
		s.T.Fatalf("systest: DeployRollup needs a parent chain; register the test with WithL1()")
	}
	return *s.L1.redeploy(s.T, s.Ctx)
}
