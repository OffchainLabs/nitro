// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/json"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/catalyst"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/bold/testing/setup"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	nitroinit "github.com/offchainlabs/nitro/cmd/nitro/init"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/util/testhelpers/externall1"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

// defaultL1Accounts are funded at L1 genesis: RollupOwner deploys the rollup,
// Sequencer is batch poster + data signer, User drives the delayed inbox.
// Validator stakes in the staking-validation topology.
var defaultL1Accounts = []string{"RollupOwner", "Sequencer", "Validator", "User"}

// l1AccountsFor adds Validator2, the Safe's second owner, in the Safe modes.
func l1AccountsFor(spec Spec) []string {
	switch spec.FastConfirm {
	case FastConfirmSafe, FastConfirmSafeWithoutQuorum:
		return append(slices.Clone(defaultL1Accounts), "Validator2")
	default:
		return defaultL1Accounts
	}
}

const (
	blockChallengeLeafHeight     = uint64(1 << 5)
	bigStepChallengeLeafHeight   = uint64(1 << 10)
	smallStepChallengeLeafHeight = uint64(1 << 10)
)

// inProcessL1Fork is the fork createInProcessL1Chain activates at genesis.
const inProcessL1Fork = forks.Amsterdam

// sequencerCredentials derives the batch-poster transactor and feed data signer
// from the funded Sequencer account on the parent chain.
func sequencerCredentials(ctx context.Context, parentInfo *arbtest.BlockchainTestInfo) (*bind.TransactOpts, signature.DataSignerFunc) {
	opts := parentInfo.GetDefaultTransactOpts("Sequencer", ctx)
	return &opts, signature.DataSignerFromPrivateKey(parentInfo.GetInfoWithPrivKey("Sequencer").PrivateKey)
}

// buildL1L2Node brings up an L1 parent chain, deploys the rollup, and starts a
// sequencer L2 wired to it. Returns Env (with L1 populated) and cleanup.
func buildL1L2Node(t *testing.T, ctx context.Context, spec Spec, overrides overrides) (*Env, func()) {
	t.Helper()

	nodeConfig, chainConfig, execCfg, stackCfg := seedConfigs(t, spec, overrides, arbnode.ConfigDefaultL1Test())
	addressFilter := newAddressFilter(t, spec, execCfg)

	if spec.Validate {
		mustEnableValidation(t, execCfg, nodeConfig, spec.ChainTipRecorder, "validation requested but no wasm machines found")
	}
	if spec.FollowerExec != "" {
		// The external follower verifies block hashes against this feed.
		nodeConfig.Feed.Output = wsbroadcastserver.DefaultTestBroadcasterConfig
		nodeConfig.Feed.Output.Enable = true
		nodeConfig.Feed.Output.Port = "0"
	}

	var rb rollbackGuard
	defer rb.run()

	l1 := createL1Chain(t, ctx, spec)
	closeL1Chain := l1.close
	rb.stage(closeL1Chain)
	// v1's BuildL1 sets this too. The batch poster's gas-delta probe is
	// unreliable on Amsterdam.
	if l1.fork >= forks.Amsterdam && nodeConfig.BatchPoster.ParentChainEip7623 == "auto" {
		nodeConfig.BatchPoster.ParentChainEip7623 = "yes"
	}

	wasmModuleRoot := latestWasmModuleRoot(t)
	if wasmModuleRoot == (common.Hash{}) {
		t.Fatalf("no wasm module root found under target/machines; run `make build-replay-env`")
	}

	deployParams := rollupDeployParamsFor(t, ctx, spec, l1.info, l1.client)
	addresses, initMsg := deployRollup(t, ctx, l1.info, l1.client, chainConfig, wasmModuleRoot, deployParams)

	seqTxOpts, dataSigner := sequencerCredentials(ctx, l1.info)
	e := newEnv(t, ctx, spec)
	l2Info := newL2Info(t, chainConfig, overrides.InitData)
	l2Handle := &L2Handle{
		ChainHandle:   ChainHandle{Info: l2Info, e: e, name: "l2"},
		addressFilter: addressFilter,
		boot: &nodeBoot{
			t: t, ctx: ctx,
			nodeCfg: nodeConfig, execCfg: execCfg, stackCfg: stackCfg, chainCfg: chainConfig, arbOSInit: spec.arbOSInit,
			initData: l2Info.ArbInitData, initMsg: initMsg, l1Client: l1.client, addresses: addresses,
			posterTxOpts: seqTxOpts, dataSigner: dataSigner, blobReader: l1.blobReader, wasmRoot: wasmModuleRoot,
		},
	}
	bootNode(l2Handle)
	cleanup := func() {
		l2Handle.Stop()
		closeL1Chain()
	}
	rb.stage(cleanup)
	becomeChainOwner(t, ctx, spec, l2Handle.Client, l2Handle.Info)

	l1Handle := l1.handle(e)
	l1Handle.initMsg = initMsg
	l1Handle.wasmRoot = wasmModuleRoot

	e.L2 = l2Handle
	e.L1 = l1Handle

	rb.commit()
	return e, cleanup
}

// newParentChain builds the parent chain an L2 node's exec and consensus nodes
// share. Its l1Reader's poll loop never starts, because the consensus node
// builds and owns its own started reader.
func newParentChain(t *testing.T, ctx context.Context, l1Client *ethclient.Client, nodeConfig *arbnode.Config) *parent.ParentChain {
	t.Helper()
	nodeFetcher := newConfigFetcher(nodeConfig)
	l1Reader := newL1Reader(t, ctx, l1Client, func() *headerreader.Config {
		return &nodeFetcher.Get().ParentChainReader
	})
	return parent.NewParentChainWithConfig(ctx, externall1.ChainID, l1Reader,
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
// backend, stack, and miner are nil on an external L1, and external is nil on
// an in-process one.
type l1Chain struct {
	info    *arbtest.BlockchainTestInfo
	client  *ethclient.Client
	backend *eth.Ethereum
	stack   *node.Node
	// miner seals this chain's blocks, and is how a scenario moves L1 time or
	// rewinds the head.
	miner      *l1Miner
	external   *externall1.MiningClient
	fork       forks.Fork
	blobReader containers.Option[daprovider.BlobReader]
	close      func()
}

func (c l1Chain) handle(e *Env) *L1Handle {
	return &L1Handle{
		ChainHandle: ChainHandle{Client: c.client, Info: c.info, e: e, name: "l1"},
		Backend:     c.backend,
		Stack:       c.stack,
		miner:       c.miner,
		external:    c.external,
		blobReader:  c.blobReader,
	}
}

// l1GenesisBaseFee is the in-process L1's genesis base fee, which the external
// L1 copies so a scenario sees the same parent chain on both.
var l1GenesisBaseFee = big.NewInt(50 * params.GWei)

// l1GenesisAlloc is both L1s' genesis funding for l1Info's accounts.
func l1GenesisAlloc(l1Info *arbtest.BlockchainTestInfo) map[common.Address]*big.Int {
	alloc := make(map[common.Address]*big.Int, len(l1Info.Accounts))
	for name, account := range l1Info.Accounts {
		alloc[account.Address] = new(big.Int).SetUint64(math.MaxInt64)
		if name == "Faucet" {
			// The dev genesis funds the Faucet with 2^256-9 wei, so the priority
			// fees it collects as coinbase would wrap its balance to near zero.
			alloc[account.Address] = new(big.Int).Lsh(common.Big1, 255)
		}
	}
	return alloc
}

// l1ForkFor returns the fork the parent chain runs: inProcessL1Fork under
// WithInProcessL1, and the NITRO_TEST_L1_FORK preset otherwise.
func l1ForkFor(inProcess bool) (forks.Fork, error) {
	if inProcess {
		return inProcessL1Fork, nil
	}
	return externall1.ForkFromEnv()
}

func createL1Chain(t *testing.T, ctx context.Context, spec Spec) l1Chain {
	t.Helper()
	fork, err := l1ForkFor(spec.InProcessL1)
	if err != nil {
		t.Fatalf("resolving the L1 fork: %v", err)
	}
	l1Info := newL1Info(t, l1AccountsFor(spec))
	if spec.InProcessL1 {
		return createInProcessL1Chain(t, l1Info)
	}
	return createExternalL1Chain(t, ctx, l1Info, fork, spec.l1GenesisOverrides)
}

func newL1Info(t *testing.T, accounts []string) *arbtest.BlockchainTestInfo {
	t.Helper()
	l1Info := arbtest.NewL1TestInfo(t)
	l1Info.GenerateAccount("Faucet")
	for _, acct := range accounts {
		l1Info.GenerateAccount(acct)
	}
	return l1Info
}

// createExternalL1Chain starts the pinned upstream geth for the
// NITRO_TEST_L1_FORK preset, funding l1Info's accounts at genesis.
func createExternalL1Chain(t *testing.T, ctx context.Context, l1Info *arbtest.BlockchainTestInfo, fork forks.Fork, genesisOverrides map[string]any) l1Chain {
	t.Helper()
	faucet := l1Info.GetAddress("Faucet")
	if fork >= forks.Amsterdam {
		l1Info.TransferGas = max(l1Info.TransferGas, externall1.AmsterdamNewAccountTransferGas)
		l1Info.NewAccountTransferGas = externall1.AmsterdamNewAccountTransferGas
	}
	l1 := externall1.Start(t, ctx, externall1.Params{
		Fork:     fork,
		Alloc:    l1GenesisAlloc(l1Info),
		BaseFee:  l1GenesisBaseFee,
		Coinbase: faucet,
		// A nil map leaves the pin staleness check on for a custom geth binary.
		GenesisOverrides: genesisOverrides,
	})
	return l1Chain{
		info:       l1Info,
		client:     l1.Client,
		external:   l1.MiningClient,
		fork:       fork,
		blobReader: containers.Some[daprovider.BlobReader](l1.BlobReader),
		close:      l1.Close,
	}
}

// createInProcessL1Chain starts a geth devnet (PoS via SimulatedBeacon) on
// Amsterdam, funding l1Info's accounts at genesis.
func createInProcessL1Chain(t *testing.T, l1Info *arbtest.BlockchainTestInfo) l1Chain {
	t.Helper()

	stackCfg := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackCfg.DataDir = ""
	stack, err := node.New(stackCfg)
	if err != nil {
		t.Fatalf("L1 node.New: %v", err)
	}
	started := false
	defer func() {
		if !started {
			closeStack("l1", stack)
		}
	}()

	nodeConf := ethconfig.Defaults
	nodeConf.NetworkId = externall1.ChainID.Uint64()
	faucetAddr := l1Info.GetAddress("Faucet")
	l1Genesis := core.DeveloperGenesisBlock(externall1.GasLimit, &faucetAddr)
	// The dev config activates Bogota, a placeholder for the fork after
	// Amsterdam, at genesis. Clearing BogotaTime keeps the L1 on Amsterdam, as
	// the l1-forks.json amsterdam preset does. Bogota alone pairs Amsterdam gas
	// costs with the Osaka tx gas cap, which the rollup creation tx exceeds.
	l1Genesis.Config.BogotaTime = nil            //nolint:staticcheck
	l1Genesis.Config.AmsterdamTime = new(uint64) //nolint:staticcheck

	for addr, balance := range l1GenesisAlloc(l1Info) {
		account := l1Genesis.Alloc[addr]
		if account.Balance != nil && addr != faucetAddr {
			balance.Add(balance, account.Balance)
		}
		account.Balance = balance
		l1Genesis.Alloc[addr] = account
	}
	l1Genesis.BaseFee = new(big.Int).Set(l1GenesisBaseFee)
	nodeConf.Genesis = l1Genesis
	nodeConf.Miner.Etherbase = faucetAddr
	nodeConf.Miner.PendingFeeRecipient = faucetAddr
	nodeConf.Miner.GasCeil = externall1.GasLimit
	nodeConf.SyncMode = ethconfig.FullSync
	// Amsterdam's gas schedule puts one rollup deploy tx's fee over the default
	// 1 ether cap. v1's external geth also runs with --rpc.txfeecap 0.
	nodeConf.RPCTxFeeCap = 0
	// The local tracker re-adds RPC-sent transactions a rewind orphaned, 10s
	// after start and then every minute. ethclient/simulated disables it too.
	nodeConf.TxPool.NoLocals = true

	l1Backend, err := eth.New(stack, &nodeConf)
	if err != nil {
		t.Fatalf("eth.New: %v", err)
	}

	simBeacon, err := catalyst.NewSimulatedBeacon(0, common.Address{}, l1Backend)
	if err != nil {
		t.Fatalf("NewSimulatedBeacon: %v", err)
	}
	if err := simBeacon.Initialize(context.Background()); err != nil {
		t.Fatalf("SimulatedBeacon.Initialize: %v", err)
	}
	stack.RegisterLifecycle(simBeacon)
	// Registered after the beacon so it stops first. Replacing
	// catalyst.RegisterSimulatedBeaconAPIs also drops the dev and testing RPC
	// namespaces, which nothing in v2 calls.
	l1Miner := newL1Miner(simBeacon, l1Backend.TxPool())
	stack.RegisterLifecycle(l1Miner)

	tempKeyStore := keystore.NewKeyStore(t.TempDir(), keystore.LightScryptN, keystore.LightScryptP)
	faucetAccount, err := tempKeyStore.ImportECDSA(l1Info.Accounts["Faucet"].PrivateKey, "passphrase")
	if err != nil {
		t.Fatalf("ImportECDSA: %v", err)
	}
	if err := tempKeyStore.Unlock(faucetAccount, "passphrase"); err != nil {
		t.Fatalf("keystore Unlock: %v", err)
	}
	l1Backend.AccountManager().AddBackend(tempKeyStore)

	// eth.New already registered l1Backend as a stack lifecycle; a manual Stop
	// would double-close the peer-dropper channel.
	stack.RegisterAPIs([]rpc.API{{
		Namespace: "eth",
		Service:   filters.NewFilterAPI(filters.NewFilterSystem(l1Backend.APIBackend, filters.Config{})),
	}})
	stack.RegisterAPIs(tracers.APIs(l1Backend.APIBackend))

	if err := stack.Start(); err != nil {
		t.Fatalf("L1 stack.Start: %v", err)
	}

	started = true
	client := ethclient.NewClient(stack.Attach())
	return l1Chain{
		info:       l1Info,
		client:     client,
		backend:    l1Backend,
		stack:      stack,
		miner:      l1Miner,
		fork:       inProcessL1Fork,
		blobReader: containers.Some[daprovider.BlobReader](&sharedL1BlobReader{beacon: simBeacon}),
		close: func() {
			client.Close()
			closeStack("l1", stack)
		},
	}
}

type sharedL1BlobReader struct {
	beacon *catalyst.SimulatedBeacon
}

func (r *sharedL1BlobReader) Initialize(context.Context) error {
	return nil
}

func (r *sharedL1BlobReader) GetBlobs(ctx context.Context, batchBlockHash common.Hash, versionedHashes []common.Hash) ([]kzg4844.Blob, error) {
	return r.beacon.GetBlobs(ctx, batchBlockHash, versionedHashes)
}

// The confirmation deadline reads the parent assertion's config hash, which
// genesis freezes. Nothing can stretch the period after the deploy.
const (
	defaultConfirmPeriodBlocks = 120
	// fastConfirmPeriodBlocks is v1's production value, out of reach of any
	// scenario's own mining inside its budget.
	fastConfirmPeriodBlocks = 45818
)

// rollupDeployParams are the two deploy fields fast confirmation sets. A
// general hatch over rollupgen.Config is NIT-5795.
type rollupDeployParams struct {
	ConfirmPeriodBlocks   uint64
	AnyTrustFastConfirmer common.Address
}

// rollupDeployParamsFor returns the deploy params spec asks for, deploying the
// Safe in the Safe modes.
func rollupDeployParamsFor(
	t *testing.T,
	ctx context.Context,
	spec Spec,
	parentInfo *arbtest.BlockchainTestInfo,
	parentClient *ethclient.Client,
) rollupDeployParams {
	t.Helper()

	switch spec.FastConfirm {
	case FastConfirmValidator:
		return rollupDeployParams{ConfirmPeriodBlocks: fastConfirmPeriodBlocks, AnyTrustFastConfirmer: parentInfo.GetAddress("Validator")}
	case FastConfirmSafe, FastConfirmSafeWithoutQuorum:
		safe := deployFastConfirmSafe(t, ctx, parentInfo, parentClient,
			[]common.Address{parentInfo.GetAddress("Validator"), parentInfo.GetAddress("Validator2")})
		return rollupDeployParams{ConfirmPeriodBlocks: fastConfirmPeriodBlocks, AnyTrustFastConfirmer: safe}
	default:
		return rollupDeployParams{ConfirmPeriodBlocks: defaultConfirmPeriodBlocks}
	}
}

// deployRollup deploys the BOLD rollup contracts and returns the rollup addresses
// plus the parsed init message read back from the parent chain's inbox.
func deployRollup(
	t *testing.T,
	ctx context.Context,
	parentInfo *arbtest.BlockchainTestInfo,
	parentClient *ethclient.Client,
	chainConfig *params.ChainConfig,
	wasmModuleRoot common.Hash,
	deployParams rollupDeployParams,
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
	if _, err := ensureTxSucceededWithin(ctx, parentClient, tx, DefaultSetupTxTimeout); err != nil {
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

	boldAddresses, err := setup.DeployFullRollupStack(
		ctx,
		parentClient,
		&rollupOwnerOpts,
		parentInfo.GetAddress("Sequencer"),
		cfg,
		setup.RollupStackConfig{UseBlobs: true, MinimumAssertionPeriod: 0},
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

	parentInfo.SetContract("Bridge", addresses.Bridge)
	parentInfo.SetContract("SequencerInbox", addresses.SequencerInbox)
	parentInfo.SetContract("Inbox", addresses.Inbox)
	parentInfo.SetContract("UpgradeExecutor", addresses.UpgradeExecutor)

	initMsg, err := nitroinit.GetConsensusParsedInitMsg(ctx, true, chainConfig.ChainID, parentClient, addresses, chainConfig)
	if err != nil {
		t.Fatalf("GetConsensusParsedInitMsg: %v", err)
	}
	return addresses, initMsg
}
