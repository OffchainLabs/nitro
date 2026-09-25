// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/redis/go-redis/v9"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/arbitrum"
	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/tracers"
	_ "github.com/ethereum/go-ethereum/eth/tracers/js"
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethclient/gethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/params/forks"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbnode/parent"
	"github.com/offchainlabs/nitro/arbos"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	arbosutil "github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/arbstate"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/blsSignatures"
	"github.com/offchainlabs/nitro/bold/testing/setup"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/cmd/conf"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	nitroinit "github.com/offchainlabs/nitro/cmd/nitro/init"
	"github.com/offchainlabs/nitro/consensus"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/daprovider/anytrust"
	"github.com/offchainlabs/nitro/daprovider/anytrust/tree"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/daprovider/data_streaming"
	"github.com/offchainlabs/nitro/daprovider/referenceda"
	dapserver "github.com/offchainlabs/nitro/daprovider/server"
	"github.com/offchainlabs/nitro/deploy"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/eventfilter"
	_ "github.com/offchainlabs/nitro/execution/nodeinterface"
	"github.com/offchainlabs/nitro/execution_consensus"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/ospgen"
	"github.com/offchainlabs/nitro/solgen/go/precompilesgen"
	"github.com/offchainlabs/nitro/solgen/go/rollupgen"
	"github.com/offchainlabs/nitro/solgen/go/upgrade_executorgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/dbutil"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/redisutil"
	"github.com/offchainlabs/nitro/util/signature"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
	testflag "github.com/offchainlabs/nitro/util/testhelpers/flag"
	"github.com/offchainlabs/nitro/util/testhelpers/github"
	"github.com/offchainlabs/nitro/validator/inputs"
	"github.com/offchainlabs/nitro/validator/server_api"
	"github.com/offchainlabs/nitro/validator/server_arb"
	"github.com/offchainlabs/nitro/validator/server_common"
	"github.com/offchainlabs/nitro/validator/valnode"
	rediscons "github.com/offchainlabs/nitro/validator/valnode/redis"
	valnoderedis "github.com/offchainlabs/nitro/validator/valnode/redis"
)

type SecondNodeParams struct {
	nodeConfig             *arbnode.Config
	execConfig             *gethexec.Config
	stackConfig            *node.Config
	anyTrustConfig         *anytrust.Config
	initData               *statetransfer.ArbosInitializationInfo
	addresses              *chaininfo.RollupAddresses
	useExecutionClientOnly bool
	// fatalErrChan, when non-nil, replaces the default fatalErrChan and also
	// suppresses StartWatchChanErr, so the caller owns the channel and must drain it.
	fatalErrChan chan error
}

type TestClient struct {
	ctx                    context.Context
	Client                 *ethclient.Client
	GethClient             *gethclient.Client
	L1BlobReader           containers.Option[daprovider.BlobReader]
	Stack                  *node.Node
	ConsensusNode          *arbnode.Node
	ExecNode               *gethexec.ExecutionNode
	ClientWrapper          *ClientWrapper
	ConsensusConfigFetcher ConfigFetcher[arbnode.Config]
	ExecutionConfigFetcher ConfigFetcher[gethexec.Config]
	ExternalL1Mining       *externalL1MiningClient

	// having cleanup() field makes cleanup customizable from default cleanup methods after calling build
	cleanup func()
}

func NewTestClient(ctx context.Context) *TestClient {
	return &TestClient{ctx: ctx}
}

func (tc *TestClient) SendSignedTx(t *testing.T, l2Client *ethclient.Client, transaction *types.Transaction, lInfo info) *types.Receipt {
	t.Helper()
	return SendSignedTxViaL1(t, tc.ctx, lInfo, tc.Client, l2Client, transaction)
}

func (tc *TestClient) SendUnsignedTx(t *testing.T, l2Client *ethclient.Client, transaction *types.Transaction, lInfo info) *types.Receipt {
	t.Helper()
	return SendUnsignedTxViaL1(t, tc.ctx, lInfo, tc.Client, l2Client, transaction)
}

func (tc *TestClient) TransferBalance(t *testing.T, from string, to string, amount *big.Int, lInfo info) (*types.Transaction, *types.Receipt) {
	t.Helper()
	return TransferBalanceTo(t, from, lInfo.GetAddress(to), amount, lInfo, tc.Client, tc.ctx)
}

func (tc *TestClient) TransferBalanceTo(t *testing.T, from string, to common.Address, amount *big.Int, lInfo info) (*types.Transaction, *types.Receipt) {
	t.Helper()
	return TransferBalanceTo(t, from, to, amount, lInfo, tc.Client, tc.ctx)
}

// FundNewAccount sends a value transfer that must create its recipient, with
// the selected fork's account-creation cost as the gas limit.
func (tc *TestClient) FundNewAccount(t *testing.T, lInfo info, from string, to common.Address, amount *big.Int) *types.Receipt {
	t.Helper()
	tx := lInfo.PrepareTxTo(from, &to, lInfo.NewAccountTransferGas, amount, nil)
	receipts := SendWaitTestTransactions(t, tc.ctx, tc.Client, []*types.Transaction{tx})
	return receipts[0]
}

func (tc *TestClient) GetBalance(t *testing.T, account common.Address) *big.Int {
	t.Helper()
	return GetBalance(t, tc.ctx, tc.Client, account)
}

func (tc *TestClient) GetBaseFee(t *testing.T) *big.Int {
	t.Helper()
	return GetBaseFee(t, tc.Client, tc.ctx)
}

func (tc *TestClient) GetBaseFeeAt(t *testing.T, blockNum *big.Int) *big.Int {
	t.Helper()
	return GetBaseFeeAt(t, tc.Client, tc.ctx, blockNum)
}

func (tc *TestClient) SendWaitTestTransactions(t *testing.T, txs []*types.Transaction) []*types.Receipt {
	t.Helper()
	return SendWaitTestTransactions(t, tc.ctx, tc.Client, txs)
}

func (tc *TestClient) AddTransactionsToSingleBlock(t *testing.T, txs []*types.Transaction) {
	t.Helper()
	if tc.ExternalL1Mining == nil {
		t.Fatal("test client has no external L1 mining client")
	}
	Require(t, tc.ExternalL1Mining.CommitTransactions(tc.ctx, txs))
}

// AdvanceL1Time advances the external parent chain and seals a block with the
// resulting timestamp.
func (tc *TestClient) AdvanceL1Time(ctx context.Context, d time.Duration) error {
	if tc.ExternalL1Mining == nil {
		return errors.New("test client has no external L1 mining client")
	}
	return tc.ExternalL1Mining.AdvanceTime(ctx, d)
}

func (tc *TestClient) DeployBigMap(t *testing.T, auth bind.TransactOpts) (common.Address, *localgen.BigMap) {
	t.Helper()
	return deployBigMap(t, tc.ctx, auth, tc.Client)
}

func (tc *TestClient) DeploySimple(t *testing.T, auth bind.TransactOpts) (common.Address, *localgen.Simple) {
	t.Helper()
	return deploySimple(t, tc.ctx, auth, tc.Client)
}

func (tc *TestClient) EnsureTxSucceeded(transaction *types.Transaction) (*types.Receipt, error) {
	return tc.EnsureTxSucceededWithTimeout(transaction, time.Second*5)
}

func (tc *TestClient) EnsureTxSucceededWithTimeout(transaction *types.Transaction, timeout time.Duration) (*types.Receipt, error) {
	return EnsureTxSucceededWithTimeout(tc.ctx, tc.Client, transaction, timeout)
}

func (tc *TestClient) BalanceDifferenceAtBlock(address common.Address, blockNum *big.Int) (*big.Int, error) {
	if blockNum.Cmp(common.Big1) < 0 {
		return nil, fmt.Errorf("blocknum must be > 1")
	}
	prevBlock := arbmath.BigSub(blockNum, common.Big1)
	prevBalance, err := tc.Client.BalanceAt(tc.ctx, address, prevBlock)
	if err != nil {
		return nil, err
	}
	newBalance, err := tc.Client.BalanceAt(tc.ctx, address, blockNum)
	if err != nil {
		return nil, err
	}
	return arbmath.BigSub(newBalance, prevBalance), nil
}

func (tc *TestClient) AdvanceBlocks(t *testing.T, numBlocks int, lInfo info) {
	for range numBlocks {
		tc.TransferBalance(t, "Faucet", "Faucet", common.Big1, lInfo)
	}
}

func (tc *TestClient) RecalibrateNonce(t *testing.T, lInfo info) {
	t.Helper()
	for account, accInfo := range lInfo.Accounts {
		if accInfo.PrivateKey != nil {
			currNonce, err := tc.Client.PendingNonceAt(tc.ctx, lInfo.GetAddress(account))
			Require(t, err)
			lInfo.GetInfoWithPrivKey(account).Nonce.Store(currNonce)
		}
	}
}

func (tc *TestClient) ReorgToOldBlock(block *types.Block) error {
	// The external L1 serves the engine API over IPC. A forkchoice update to an
	// old canonical block moves the head back without truncating the abandoned
	// blocks, matching core.BlockChain.ReorgToOldBlock semantics.
	var response engine.ForkChoiceResponse
	err := tc.Client.Client().CallContext(
		tc.ctx,
		&response,
		"engine_forkchoiceUpdatedV3",
		engine.ForkchoiceStateV1{HeadBlockHash: block.Hash()},
		nil,
	)
	if err != nil {
		return err
	}
	if response.PayloadStatus.Status != engine.VALID {
		return fmt.Errorf("forkchoice update to block %s returned status %s", block.Hash(), response.PayloadStatus.Status)
	}
	head, err := tc.Client.HeaderByNumber(tc.ctx, nil)
	if err != nil {
		return err
	}
	if head.Hash() != block.Hash() {
		return fmt.Errorf("external L1 head is %s after forkchoice update to block %s", head.Hash(), block.Hash())
	}
	return nil
}

var DefaultTestForwarderConfig = gethexec.ForwarderConfig{
	ConnectionTimeout:     2 * time.Second,
	IdleConnectionTimeout: 2 * time.Second,
	MaxIdleConnections:    1,
	RedisUrl:              "",
	UpdateInterval:        time.Millisecond * 10,
	RetryInterval:         time.Millisecond * 3,
}

var TestSequencerConfig = gethexec.SequencerConfig{
	Enable:                       true,
	MaxBlockSpeed:                time.Millisecond * 10,
	MaxRevertGasReject:           params.TxGas + 10000,
	MaxAcceptableTimestampDelta:  time.Hour,
	PollInterval:                 50 * time.Millisecond,
	SenderWhitelist:              []string{},
	Forwarder:                    DefaultTestForwarderConfig,
	QueueSize:                    128,
	QueueTimeout:                 time.Second * 5,
	MaxBlockTxCandidates:         gethexec.DefaultSequencerConfig.MaxBlockTxCandidates,
	NonceCacheSize:               4,
	MaxTxDataSize:                95000,
	NonceFailureCacheSize:        1024,
	NonceFailureCacheExpiry:      time.Second,
	ExpectedSurplusGasPriceMode:  "CalldataPrice",
	ExpectedSurplusSoftThreshold: "default",
	ExpectedSurplusHardThreshold: "default",
	EnableProfiling:              false,
	FilterSetReportingInterval:   time.Minute,
	// PGA only activates on collect-tips chains (ArbOS >= 60); tests below that run FIFO regardless.
	PGA: gethexec.DefaultPGAConfig,
}

func ExecConfigDefaultNonSequencerTest(t *testing.T, stateScheme string) *gethexec.Config {
	config := gethexec.ConfigDefault
	config.Caching.StateScheme = stateScheme
	config.ParentChainReader = headerreader.TestConfig
	config.Sequencer.Enable = false
	config.Forwarder = DefaultTestForwarderConfig
	config.ForwardingTarget = "null"
	config.TxPreChecker.Strictness = gethexec.TxPreCheckerStrictnessNone
	config.StylusTarget.AllowOffchainActivation = true

	Require(t, config.Validate())

	return &config
}

func ExecConfigDefaultTest(t *testing.T, stateScheme string) *gethexec.Config {
	config := gethexec.ConfigDefault
	config.Caching.StateScheme = stateScheme
	config.Sequencer = TestSequencerConfig
	config.ParentChainReader = headerreader.TestConfig
	config.ForwardingTarget = "null"
	config.TxPreChecker.Strictness = gethexec.TxPreCheckerStrictnessNone
	config.ExposeMultiGas = true
	config.TransactionFiltering = gethexec.TestTransactionFilteringConfig
	config.StylusTarget.AllowOffchainActivation = true

	Require(t, config.Validate())

	return &config
}

// DeployConfig contains options for deployOnParentChain
type DeployConfig struct {
	DeployBold                 bool
	DeployReferenceDAContracts bool
	DelayBufferThreshold       uint64
	// GenesisAssertionState, when set, replaces the empty genesis assertion the
	// rollup is normally deployed with. Setting it to a state past the chain's
	// genesis block reproduces a chain migrated to BoLD by BOLDUpgradeAction,
	// which seeds genesisAssertionState from the legacy rollup's latestConfirmed.
	// RollupAdminLogic.initialize places no constraints on it, and runs the same
	// code either way, so the resulting rollup state is indistinguishable.
	// GenesisInboxCount must be set alongside it.
	GenesisAssertionState *rollupgen.AssertionState
	GenesisInboxCount     *big.Int
}

type NodeBuilder struct {
	// NodeBuilder configuration
	ctx           context.Context
	ctxCancel     context.CancelFunc
	chainConfig   *params.ChainConfig
	arbOSInit     *params.ArbOSInit
	nodeConfig    *arbnode.Config
	execConfig    *gethexec.Config
	l2StackConfig *node.Config
	valnodeConfig *valnode.Config
	l3Config      *NitroConfig
	deployBold    bool
	parallelise   bool
	L1Info        info
	L2Info        info
	L3Info        info

	// L1, L2, L3 Node parameters
	dataDir                     string
	isSequencer                 bool
	takeOwnership               bool
	withL1                      bool
	defaultStateScheme          string
	addresses                   *chaininfo.RollupAddresses
	l3Addresses                 *chaininfo.RollupAddresses
	initMessage                 *arbostypes.ParsedInitMessage
	l3InitMessage               *arbostypes.ParsedInitMessage
	withProdConfirmPeriodBlocks bool
	delayBufferThreshold        uint64
	genesisAssertionState       *rollupgen.AssertionState
	genesisInboxCount           *big.Int
	withL1ClientWrapper         bool
	deployReferenceDAContracts  bool
	withReferenceDAProvider     bool
	externalL1GenesisOverrides  map[string]interface{}
	TrieNoAsyncFlush            bool
	NoHistoryIndexDelay         bool
	// If true, calls prestate tracer check AutomatedPrestateTracerTest on L2 cleanup
	WithPrestateTracerChecks bool

	// ReferenceDA server (created if withReferenceDAProvider is true)
	referenceDAServer *http.Server
	referenceDAURL    string

	// Created nodes
	L1 *TestClient
	L2 *TestClient
	L3 *TestClient
}

type NitroConfig struct {
	chainConfig   *params.ChainConfig
	arbOSConfig   *params.ArbOSInit
	nodeConfig    *arbnode.Config
	execConfig    *gethexec.Config
	stackConfig   *node.Config
	valnodeConfig *valnode.Config

	withProdConfirmPeriodBlocks bool
	isSequencer                 bool
}

func L3NitroConfigDefaultTest(t *testing.T) *NitroConfig {
	chainConfig := &params.ChainConfig{
		ChainID:             big.NewInt(333333),
		HomesteadBlock:      big.NewInt(0),
		DAOForkBlock:        nil,
		DAOForkSupport:      true,
		EIP150Block:         big.NewInt(0),
		EIP155Block:         big.NewInt(0),
		EIP158Block:         big.NewInt(0),
		ByzantiumBlock:      big.NewInt(0),
		ConstantinopleBlock: big.NewInt(0),
		PetersburgBlock:     big.NewInt(0),
		IstanbulBlock:       big.NewInt(0),
		MuirGlacierBlock:    big.NewInt(0),
		BerlinBlock:         big.NewInt(0),
		LondonBlock:         big.NewInt(0),
		ArbitrumChainParams: chaininfo.ArbitrumDevTestParams(),
		Clique: &params.CliqueConfig{
			Period: 0,
			Epoch:  0,
		},
	}

	valnodeConfig := valnode.TestValidationConfig
	return &NitroConfig{
		chainConfig:   chainConfig,
		nodeConfig:    arbnode.ConfigDefaultL1Test(),
		execConfig:    ExecConfigDefaultTest(t, rawdb.HashScheme),
		stackConfig:   testhelpers.CreateStackConfigForTest(t.TempDir()),
		valnodeConfig: &valnodeConfig,

		withProdConfirmPeriodBlocks: false,
		isSequencer:                 true,
	}
}

func NewNodeBuilder(ctxIn context.Context) *NodeBuilder {
	ctx, cancel := context.WithCancel(ctxIn)
	return &NodeBuilder{ctx: ctx, ctxCancel: cancel}
}

func (b *NodeBuilder) DefaultConfig(t *testing.T, withL1 bool) *NodeBuilder {
	// most used values across current tests are set here as default
	b.withL1 = withL1
	b.parallelise = true
	b.deployBold = true
	b.takeOwnership = true
	if withL1 {
		b.isSequencer = true
		b.nodeConfig = arbnode.ConfigDefaultL1Test()
		b.nodeConfig.MessageExtraction.Enable = *testflag.MelFlag
	} else {
		b.nodeConfig = arbnode.ConfigDefaultL2Test()
	}
	b.chainConfig = chaininfo.ArbitrumDevTestChainConfig()
	b.L1Info = NewL1TestInfo(t)
	b.L2Info = NewArbTestInfo(t, b.chainConfig.ChainID)
	b.dataDir = t.TempDir()
	b.l2StackConfig = testhelpers.CreateStackConfigForTest(b.dataDir)
	cp := valnode.TestValidationConfig
	b.valnodeConfig = &cp
	b.defaultStateScheme = rawdb.HashScheme
	if *testflag.StateSchemeFlag == rawdb.PathScheme || *testflag.StateSchemeFlag == rawdb.HashScheme {
		b.defaultStateScheme = *testflag.StateSchemeFlag
	}
	b.execConfig = ExecConfigDefaultTest(t, b.defaultStateScheme)
	b.l3Config = L3NitroConfigDefaultTest(t)

	return b
}

// Overrides the database selected with `--test_database_engine` flag
//
// Useful if the test needs a specific database engine to be used
func (b *NodeBuilder) WithDatabase(database string) *NodeBuilder {
	if database != dbutil.MemoryDB && database != rawdb.DBPebble && database != rawdb.DBLeveldb {
		panic("unknown database engine: " + database)
	}

	b.l2StackConfig.DBEngine = database
	b.l3Config.stackConfig.DBEngine = database
	return b
}

func (b *NodeBuilder) DontParalellise() *NodeBuilder {
	b.parallelise = false
	return b
}

func configureConsensusExecutionOverRPC(execConfig *gethexec.Config, nodeConfig *arbnode.Config, l2StackConfig *node.Config) {
	if l2StackConfig.WSHost == "" {
		l2StackConfig.WSHost = "localhost"
	}
	l2StackConfig.WSModules = append(l2StackConfig.WSModules, consensus.RPCNamespace, execution.RPCNamespace)
	nodeConfig.RPCServer.Enable = true
	nodeConfig.RPCServer.Public = true
	nodeConfig.RPCServer.Authenticated = false
	nodeConfig.ExecutionRPCClient.URL = "self"
	execConfig.RPCServer.Enable = true
	execConfig.RPCServer.Public = true
	execConfig.RPCServer.Authenticated = false
	execConfig.ConsensusRPCClient.URL = "self"
}

func (b *NodeBuilder) WithArbOSVersion(arbosVersion uint64) *NodeBuilder {
	newChainConfig := *b.chainConfig
	newChainConfig.ArbitrumChainParams.InitialArbOSVersion = arbosVersion
	b.chainConfig = &newChainConfig
	return b
}

func (b *NodeBuilder) WithArbOSInit(arbOSInit *params.ArbOSInit) *NodeBuilder {
	b.arbOSInit = arbOSInit
	return b
}

func (b *NodeBuilder) WithProdConfirmPeriodBlocks() *NodeBuilder {
	b.withProdConfirmPeriodBlocks = true
	return b
}

func (b *NodeBuilder) WithNoHistoryIndexDelay() *NodeBuilder {
	b.NoHistoryIndexDelay = true
	return b
}

func (b *NodeBuilder) WithPreBoldDeployment() *NodeBuilder {
	b.deployBold = false
	return b
}

func (b *NodeBuilder) WithWasmRootDir(wasmRootDir string) *NodeBuilder {
	b.valnodeConfig.Wasm.RootPath = wasmRootDir
	return b
}

func (b *NodeBuilder) WithExtraArchs(targets []string) *NodeBuilder {
	b.execConfig.StylusTarget.ExtraArchs = targets
	return b
}

func (b *NodeBuilder) WithChainTipBlockRecorder() *NodeBuilder {
	b.execConfig.RecordingDatabase.Mode = gethexec.BlockRecorderModeChainTip
	return b
}

func (b *NodeBuilder) WithLegacyBlockRecorder() *NodeBuilder {
	b.execConfig.RecordingDatabase.Mode = gethexec.BlockRecorderModeLegacy
	return b
}

type blockRecorderTestCase struct {
	name         string
	recorderMode string
	stateScheme  string
}

func blockRecorderTestCases() []blockRecorderTestCase {
	cases := []blockRecorderTestCase{
		{name: gethexec.BlockRecorderModeLegacy, recorderMode: gethexec.BlockRecorderModeLegacy, stateScheme: rawdb.HashScheme},
		{name: gethexec.BlockRecorderModeChainTip + "/" + rawdb.HashScheme, recorderMode: gethexec.BlockRecorderModeChainTip, stateScheme: rawdb.HashScheme},
		{name: gethexec.BlockRecorderModeChainTip + "/" + rawdb.PathScheme, recorderMode: gethexec.BlockRecorderModeChainTip, stateScheme: rawdb.PathScheme},
	}
	if testflag.StateSchemeFlag == nil || *testflag.StateSchemeFlag == "" {
		return cases
	}
	filtered := make([]blockRecorderTestCase, 0, len(cases))
	for _, tc := range cases {
		if tc.stateScheme == *testflag.StateSchemeFlag {
			filtered = append(filtered, tc)
		}
	}
	return filtered
}

// WithDelayBuffer sets the delay-buffer threshold, which is the number of blocks the batch-poster
// is allowed to delay a batch with a delayed message.
// Setting the threshold to zero disabled the delay buffer (default behaviour).
func (b *NodeBuilder) WithDelayBuffer(threshold uint64) *NodeBuilder {
	b.delayBufferThreshold = threshold
	return b
}

// WithAnchoredGenesisAssertion deploys the rollup with a genesis assertion that
// sits past the chain's genesis block, the way a chain migrated to BoLD by
// BOLDUpgradeAction looks. See DeployConfig.GenesisAssertionState.
func (b *NodeBuilder) WithAnchoredGenesisAssertion(state rollupgen.AssertionState, inboxCount *big.Int) *NodeBuilder {
	b.genesisAssertionState = &state
	b.genesisInboxCount = inboxCount
	return b
}

// WithReferenceDAContractsOnly deploys the ReferenceDA proof validator contract on L1
// but does not create a provider server. Use this when you need manual server setup
// (e.g., multi-writer tests that combine ReferenceDA with other DA backends).
func (b *NodeBuilder) WithReferenceDAContractsOnly() *NodeBuilder {
	b.deployReferenceDAContracts = true
	return b
}

// WithReferenceDA enables ReferenceDA with an external provider server.
// The server is created after L1 is built and configured automatically.
func (b *NodeBuilder) WithReferenceDA() *NodeBuilder {
	b.deployReferenceDAContracts = true
	b.withReferenceDAProvider = true
	return b
}

// setupReferenceDAServer creates the ReferenceDA provider server and configures the node.
// Must be called after BuildL1 completes (needs L1 client and deployed contracts).
func (b *NodeBuilder) setupReferenceDAServer(t *testing.T) {
	validatorAddr := b.L1Info.GetAddress("ReferenceDAProofValidator")
	dataSigner := signature.DataSignerFromPrivateKey(b.L1Info.GetInfoWithPrivKey("Sequencer").PrivateKey)

	b.referenceDAServer, b.referenceDAURL =
		createReferenceDAProviderServer(t, b.ctx, b.L1.Client, validatorAddr, dataSigner, 0)

	// Configure the node to use the ReferenceDA provider
	b.nodeConfig.DA.ExternalProvider.Enable = true
	b.nodeConfig.DA.ExternalProvider.RPC.URL = b.referenceDAURL
	b.nodeConfig.DA.ExternalProvider.WithWriter = true
}

func (b *NodeBuilder) RequireScheme(t *testing.T, scheme string) *NodeBuilder {
	if testflag.StateSchemeFlag != nil && *testflag.StateSchemeFlag != "" && *testflag.StateSchemeFlag != scheme {
		t.Skip("skipping because db scheme is set and not ", scheme)
	}
	if b.defaultStateScheme != scheme && b.execConfig != nil {
		b.execConfig.Caching.StateScheme = scheme
		Require(t, b.execConfig.Validate())
	}
	b.defaultStateScheme = scheme
	return b
}

func (b *NodeBuilder) ExecConfigDefaultTest(t *testing.T, sequencer bool) *gethexec.Config {
	if sequencer {
		ExecConfigDefaultTest(t, b.defaultStateScheme)
	}
	return ExecConfigDefaultNonSequencerTest(t, b.defaultStateScheme)
}

// WithL1ClientWrapper creates a ClientWrapper for the L1 RPC client before passing it to the L2 node.
func (b *NodeBuilder) WithL1ClientWrapper(t *testing.T) *NodeBuilder {
	if !b.withL1 {
		Fatal(t, "WithL1ClientWrapper only works when L1 is enabled")
	}
	b.withL1ClientWrapper = true
	return b
}

// WithExternalL1GenesisOverrides changes the external geth genesis chain
// config. The overrides are layered on top of the fork preset's
// forkScheduleOverrides from l1-forks.json: the caller wins per key and a nil
// value deletes the key.
func (b *NodeBuilder) WithExternalL1GenesisOverrides(overrides map[string]interface{}) *NodeBuilder {
	b.externalL1GenesisOverrides = overrides
	return b
}

func (b *NodeBuilder) TakeOwnership() *NodeBuilder {
	b.takeOwnership = true
	return b
}

func (b *NodeBuilder) WithTakeOwnership(takeOwnership bool) *NodeBuilder {
	b.takeOwnership = takeOwnership
	return b
}

func (b *NodeBuilder) waitForMelToReadInitMsg(t *testing.T, tc *TestClient) {
	t.Helper()
	if tc.ConsensusNode.MessageExtractor == nil {
		return
	}
	timeout := time.NewTimer(time.Minute)
	defer timeout.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		count, err := tc.ConsensusNode.TxStreamer.GetMessageCount()
		Require(t, err)
		if count > 0 {
			return
		}
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatal("timed out waiting for MEL to read init message")
		}
	}
}

// batchProgressSource reports how far a node has read the parent chain's posted batches. The
// legacy InboxTracker and the MEL message extractor both satisfy it.
type batchProgressSource interface {
	GetBatchCount() (uint64, error)
	GetBatchMessageCount(seqNum uint64) (arbutil.MessageIndex, error)
}

// waitForNodeToCatchUpWithParentChain blocks until the node has executed every
// message from the batches already posted to the parent chain. A node built on
// a parent chain that already holds batches starts behind and catches up in the
// background, so reading chain state before it settles samples a value that is
// still moving.
func (b *NodeBuilder) waitForNodeToCatchUpWithParentChain(t *testing.T) {
	t.Helper()
	node := b.L2.ConsensusNode
	if node == nil || b.L1 == nil || b.addresses == nil {
		return
	}
	// Under MEL the message extractor replaces the inbox tracker, so read whichever is wired.
	// Keying only off InboxTracker silently skipped the wait for every MEL node.
	var batches batchProgressSource
	switch {
	case node.InboxTracker != nil:
		batches = node.InboxTracker
	case node.MessageExtractor != nil:
		batches = node.MessageExtractor
	default:
		return
	}
	// The target has to come from the parent chain; the node's own batch count
	// only covers what it has read, so it is already reached mid-catch-up.
	seqInbox, err := bridgegen.NewSequencerInboxCaller(b.addresses.SequencerInbox, b.L1.Client)
	Require(t, err)
	posted, err := seqInbox.BatchCount(&bind.CallOpts{Context: b.ctx})
	Require(t, err)
	if !posted.IsUint64() || posted.Uint64() == 0 {
		return
	}
	targetBatch := posted.Uint64()

	deadline := time.Now().Add(time.Minute)
	for {
		trackedBatches, err := batches.GetBatchCount()
		Require(t, err)
		var targetMessage, executedMessage arbutil.MessageIndex
		if trackedBatches >= targetBatch {
			targetMessage, err = batches.GetBatchMessageCount(targetBatch - 1)
			Require(t, err)
			head, err := b.L2.ExecNode.ExecEngine.HeadMessageIndex()
			Require(t, err)
			executedMessage = head + 1
			if executedMessage >= targetMessage {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("node did not catch up with the parent chain: read %d/%d batches, executed %d/%d messages",
				trackedBatches, targetBatch, executedMessage, targetMessage)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (b *NodeBuilder) WithEventFilterRules(rules []eventfilter.EventRule) *NodeBuilder {
	if b.execConfig == nil {
		panic("execConfig must be initialised before setting event filter rules")
	}

	b.execConfig.TransactionFiltering.EventFilter.Rules = rules

	return b
}

func (b *NodeBuilder) Build(t *testing.T) func() {
	if b.parallelise {
		b.parallelise = false
		t.Parallel()
	}
	b.CheckConfig(t)
	if b.withL1 {
		b.BuildL1(t)
		if b.withReferenceDAProvider {
			b.setupReferenceDAServer(t)
		}
		cleanup := b.BuildL2OnL1(t)
		return cleanup
	}
	cleanup := b.BuildL2(t)
	return cleanup
}

type testCollection struct {
	room    atomic.Int64
	cond    *sync.Cond
	running map[string]int64
	waiting map[string]int64
}

var globalCollection *testCollection

func initTestCollection() {
	if globalCollection != nil {
		panic("trying to init testCollection twice")
	}
	globalCollection = &testCollection{}
	globalCollection.cond = sync.NewCond(&sync.Mutex{})
	room := int64(util.GoMaxProcs())
	if room < 2 {
		room = 2
	}
	globalCollection.running = make(map[string]int64)
	globalCollection.waiting = make(map[string]int64)
	globalCollection.room.Store(room)
}

// dropWeight decrements name's booked weight in m, deleting the entry once it
// reaches zero so finished tests don't leave stale zero-value keys behind.
func dropWeight(m map[string]int64, name string, weight int64) {
	current := m[name]
	if current-weight <= 0 {
		delete(m, name)
	} else {
		m[name] = current - weight
	}
}

func releaseRoom(name string, weight int64) {
	globalCollection.cond.L.Lock()
	defer globalCollection.cond.L.Unlock()
	dropWeight(globalCollection.running, name, weight)
	if globalCollection.room.Add(weight) > 0 {
		globalCollection.cond.Broadcast()
	}
}

// runningLocked records an admitted slot and schedules its return, unlocking
// cond.L. Both triggers are load-bearing. Cancellation returns each node's
// weight as a multi-node test tears them down. Cleanup covers a t.Fatal inside
// Build, which aborts the test before the caller builds its cancel closure.
func runningLocked(t testing.TB, ctx context.Context, weight int64) {
	name := t.Name()
	current := globalCollection.running[name]
	globalCollection.running[name] = current + weight
	globalCollection.cond.L.Unlock()

	stop := context.AfterFunc(ctx, func() {
		releaseRoom(name, weight)
	})
	t.Cleanup(func() {
		if stop() {
			releaseRoom(name, weight)
		}
	})
}

func WaitAndRun(t testing.TB, ctx context.Context, weight int64) error {
	name := t.Name()
	globalCollection.cond.L.Lock()
	current := globalCollection.waiting[name]
	globalCollection.waiting[name] = current + weight
	for globalCollection.room.Add(0-weight) < 0 {
		if globalCollection.room.Add(weight) > 0 {
			globalCollection.cond.Broadcast()
		}
		if ctx.Err() != nil {
			stopWaiting(name, weight)
			globalCollection.cond.L.Unlock()
			return fmt.Errorf("Context cancelled while waiting to launch test: %s", name)
		}
		globalCollection.cond.Wait()
	}
	stopWaiting(name, weight)
	runningLocked(t, ctx, weight)
	return nil
}

// stopWaiting drops name's queued weight. Callers must hold cond.L.
func stopWaiting(name string, weight int64) {
	dropWeight(globalCollection.waiting, name, weight)
}

func DontWaitAndRun(t testing.TB, ctx context.Context, weight int64) {
	globalCollection.room.Add(0 - weight)
	globalCollection.cond.L.Lock()
	runningLocked(t, ctx, weight)
}

func CurrentlyRunning() (map[string]int64, map[string]int64) {
	running := make(map[string]int64)
	waiting := make(map[string]int64)
	globalCollection.cond.L.Lock()
	for k, v := range globalCollection.running {
		if v > 0 {
			running[k] = v
		}
	}
	for k, v := range globalCollection.waiting {
		if v > 0 {
			waiting[k] = v
		}
	}
	globalCollection.cond.L.Unlock()
	return running, waiting
}

func (b *NodeBuilder) CheckConfig(t *testing.T) {
	if b.chainConfig == nil {
		b.chainConfig = chaininfo.ArbitrumDevTestChainConfig()
	}
	if b.nodeConfig == nil {
		b.nodeConfig = arbnode.ConfigDefaultL1Test()
	}
	if b.nodeConfig.ValidatorRequired() && (b.execConfig == nil || b.execConfig.RecordingDatabase.Mode != gethexec.BlockRecorderModeChainTip) {
		// Legacy validation recording currently requires hashdb.
		b.RequireScheme(t, rawdb.HashScheme)
	}
	if b.defaultStateScheme == "" {
		b.defaultStateScheme = env.GetTestStateScheme()
	}
	if b.execConfig == nil {
		b.execConfig = b.ExecConfigDefaultTest(t, true)
	}
	if b.L1Info == nil {
		b.L1Info = NewL1TestInfo(t)
	}
	if b.L2Info == nil {
		b.L2Info = NewArbTestInfo(t, b.chainConfig.ChainID)
	}
	if b.execConfig.RPC.MaxRecreateStateDepth == arbitrum.UninitializedMaxRecreateStateDepth {
		if b.execConfig.Caching.Archive {
			b.execConfig.RPC.MaxRecreateStateDepth = arbitrum.DefaultArchiveNodeMaxRecreateStateDepth
		} else {
			b.execConfig.RPC.MaxRecreateStateDepth = arbitrum.DefaultNonArchiveNodeMaxRecreateStateDepth
		}
	}
	if b.execConfig.Caching.StateHistory == gethexec.UninitializedStateHistory {
		if b.execConfig.Caching.Archive {
			b.execConfig.Caching.StateHistory = gethexec.DefaultArchiveNodeStateHistory
		} else {
			b.execConfig.Caching.StateHistory = gethexec.GetStateHistory(gethexec.DefaultSequencerConfig.MaxBlockSpeed)
		}
	}
}

func (b *NodeBuilder) BuildL1(t *testing.T) {
	fork := resolveExternalL1Fork(t)
	if fork >= forks.Amsterdam && b.nodeConfig.BatchPoster.ParentChainEip7623 == "auto" {
		// The gas-delta probe is unreliable on Amsterdam. Test configuration
		// declares the active rule without changing the selected preset.
		b.nodeConfig.BatchPoster.ParentChainEip7623 = "yes"
	}
	if b.parallelise {
		b.parallelise = false
		t.Parallel()
	}
	err := WaitAndRun(t, b.ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	b.L1 = NewTestClient(b.ctx)
	extL1 := CreateExternalL1(t, b.ctx, ExternalL1Params{
		Info:              b.L1Info,
		Fork:              fork,
		WithClientWrapper: b.withL1ClientWrapper,
		GenesisOverrides:  b.externalL1GenesisOverrides,
	})
	b.L1Info = extL1.Info
	b.L1.Client = extL1.Client
	b.L1.GethClient = extL1.GethClient
	b.L1.ClientWrapper = extL1.ClientWrapper
	b.L1.ExternalL1Mining = extL1.MiningClient
	b.L1.L1BlobReader = extL1.BlobReader
	b.L1.cleanup = extL1.Close
	locator, err := server_common.NewMachineLocator(b.valnodeConfig.Wasm.RootPath)
	Require(t, err)
	deployConfig := DeployConfig{
		DeployBold:                 b.deployBold,
		DeployReferenceDAContracts: b.deployReferenceDAContracts,
		DelayBufferThreshold:       b.delayBufferThreshold,
		GenesisAssertionState:      b.genesisAssertionState,
		GenesisInboxCount:          b.genesisInboxCount,
	}
	t.Logf("BuildL1 deployConfig: DeployBold=%v, DeployReferenceDAContracts=%v", deployConfig.DeployBold, deployConfig.DeployReferenceDAContracts)
	b.addresses, b.initMessage = deployOnParentChain(
		t,
		b.ctx,
		b.L1Info,
		b.L1.Client,
		&headerreader.TestConfig,
		b.chainConfig,
		locator.LatestWasmModuleRoot(),
		b.withProdConfirmPeriodBlocks,
		true,
		deployConfig,
	)
}

// resolveExternalL1Fork returns the fork preset the external L1 should run.
// This is the only place the NITRO_TEST_L1_FORK string becomes a typed
// forks.Fork; everything downstream compares the typed constants.
// An empty NITRO_TEST_L1_FORK selects the first entry of l1-forks.json.
func resolveExternalL1Fork(t *testing.T) forks.Fork {
	t.Helper()
	specs := loadExternalL1ForkSpecs(t)
	name := os.Getenv("NITRO_TEST_L1_FORK")
	if name == "" {
		name = specs[0].Name
	}
	names := make([]string, 0, len(specs))
	known := false
	for _, spec := range specs {
		names = append(names, spec.Name)
		known = known || spec.Name == name
	}
	if !known {
		t.Fatalf("unknown NITRO_TEST_L1_FORK value %q: expected one of %s (from l1-forks.json)", name, strings.Join(names, ", "))
	}
	fork, ok := externalL1ForkFromName(name)
	if !ok {
		t.Fatalf("l1-forks.json preset %q does not match any go-ethereum fork constant", name)
	}
	return fork
}

func clientForStackUseHTTP(stackConfig *node.Config) bool {
	return stackConfig.HTTPHost != ""
}

func buildOnParentChain(
	t *testing.T,
	ctx context.Context,

	dataDir string,

	parentChainInfo info,
	parentChainTestClient *TestClient,
	parentChainId *big.Int,

	chainConfig *params.ChainConfig,
	arbOSInit *params.ArbOSInit,
	stackConfig *node.Config,
	execConfig *gethexec.Config,
	nodeConfig *arbnode.Config,
	valnodeConfig *valnode.Config,
	isSequencer bool,
	chainInfo info,

	initMessage *arbostypes.ParsedInitMessage,
	addresses *chaininfo.RollupAddresses,
	trieNoAsyncFlush bool,
	noHistoryIndexDelay bool,
) *TestClient {
	if parentChainTestClient == nil {
		t.Fatal("must build parent chain before building chain")
	}

	chainTestClient := NewTestClient(ctx)

	arbSys, _ := precompilesgen.NewArbSys(types.ArbSysAddress, parentChainTestClient.Client)
	l1Reader, err := headerreader.New(parentChainTestClient.ctx, parentChainTestClient.Client, func() *headerreader.Config {
		return &parentChainTestClient.ConsensusConfigFetcher.Get().ParentChainReader
	}, arbSys)
	Require(t, err)
	parentChain := parent.NewParentChainWithConfig(ctx, parentChainId, l1Reader, func() *parent.Config { return &parent.TestConfig })

	var executionDB ethdb.Database
	var consensusDB ethdb.Database
	var blockchain *core.BlockChain
	_, chainTestClient.Stack, executionDB, consensusDB, blockchain = createNonL1BlockChainWithStackConfig(
		t, chainInfo, dataDir, chainConfig, arbOSInit, initMessage, stackConfig, execConfig, trieNoAsyncFlush, noHistoryIndexDelay)

	var sequencerTxOptsPtr *bind.TransactOpts
	var dataSigner signature.DataSignerFunc
	if isSequencer {
		sequencerTxOpts := parentChainInfo.GetDefaultTransactOpts("Sequencer", ctx)
		sequencerTxOptsPtr = &sequencerTxOpts
		dataSigner = signature.DataSignerFromPrivateKey(parentChainInfo.GetInfoWithPrivKey("Sequencer").PrivateKey)
	} else {
		nodeConfig.BatchPoster.Enable = false
		nodeConfig.Sequencer = false
		nodeConfig.DelayedSequencer.Enable = false
		execConfig.Sequencer.Enable = false
	}

	var validatorTxOptsPtr *bind.TransactOpts
	if nodeConfig.Staker.Enable {
		validatorTxOpts := parentChainInfo.GetDefaultTransactOpts("Validator", ctx)
		validatorTxOptsPtr = &validatorTxOpts
	}

	AddValNodeIfNeeded(t, ctx, nodeConfig, true, "", valnodeConfig.Wasm.RootPath)

	execConfigFetcher := NewCommonConfigFetcher(execConfig)
	fatalErrChan := make(chan error, 10)
	execNode, err := gethexec.CreateExecutionNode(ctx, chainTestClient.Stack, executionDB, blockchain, execConfigFetcher, gethexec.WithL1Client(containers.Some(parentChainTestClient.Client)), gethexec.WithParentChain(parentChain), gethexec.WithFatalErrChan(fatalErrChan))
	Require(t, err)
	chainTestClient.ExecutionConfigFetcher = execConfigFetcher

	locator, err := server_common.NewMachineLocator(valnodeConfig.Wasm.RootPath)
	Require(t, err)
	consensusConfigFetcher := NewCommonConfigFetcher(nodeConfig)
	chainTestClient.ConsensusNode, err = arbnode.CreateConsensusNode(
		ctx, chainTestClient.Stack, execNode, consensusDB, consensusConfigFetcher, blockchain.Config(), parentChainTestClient.Client,
		addresses, validatorTxOptsPtr, sequencerTxOptsPtr, dataSigner, fatalErrChan, parentChainTestClient.L1BlobReader, locator.LatestWasmModuleRoot(), parentChain)
	Require(t, err)
	chainTestClient.ConsensusConfigFetcher = consensusConfigFetcher

	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(ctx, chainTestClient.Stack, execNode, chainTestClient.ConsensusNode)
	Require(t, err)

	chainTestClient.Client = ClientForStack(t, chainTestClient.Stack, clientForStackUseHTTP(stackConfig))

	StartWatchChanErr(t, ctx, fatalErrChan, chainTestClient.ConsensusNode)

	chainTestClient.ExecNode = execNode
	chainTestClient.cleanup = cleanup

	chainTestClient.L1BlobReader = parentChainTestClient.L1BlobReader

	return chainTestClient
}

func (b *NodeBuilder) BuildL3OnL2(t *testing.T) func() {
	DontWaitAndRun(t, b.ctx, 1)
	b.L3Info = NewArbTestInfo(t, b.l3Config.chainConfig.ChainID)

	locator, err := server_common.NewMachineLocator(b.l3Config.valnodeConfig.Wasm.RootPath)
	Require(t, err)

	parentChainReaderConfig := headerreader.TestConfig
	parentChainReaderConfig.Dangerous.WaitForTxApprovalSafePoll = 0
	deployConfig := DeployConfig{
		DeployBold:                 b.deployBold,
		DeployReferenceDAContracts: false, // L3 doesn't need ReferenceDA
		DelayBufferThreshold:       0,
		GenesisAssertionState:      b.genesisAssertionState,
		GenesisInboxCount:          b.genesisInboxCount,
	}
	b.l3Addresses, b.l3InitMessage = deployOnParentChain(
		t,
		b.ctx,
		b.L2Info,
		b.L2.Client,
		&parentChainReaderConfig,
		b.l3Config.chainConfig,
		locator.LatestWasmModuleRoot(),
		b.l3Config.withProdConfirmPeriodBlocks,
		false,
		deployConfig,
	)

	if *testflag.ConsensusExecutionInSameProcessUseRPC {
		configureConsensusExecutionOverRPC(b.l3Config.execConfig, b.l3Config.nodeConfig, b.l3Config.stackConfig)
	}

	b.L3 = buildOnParentChain(
		t,
		b.ctx,

		b.dataDir,

		b.L2Info,
		b.L2,
		b.chainConfig.ChainID,

		b.l3Config.chainConfig,
		b.l3Config.arbOSConfig,
		b.l3Config.stackConfig,
		b.l3Config.execConfig,
		b.l3Config.nodeConfig,
		b.l3Config.valnodeConfig,
		b.l3Config.isSequencer,
		b.L3Info,

		b.l3InitMessage,
		b.l3Addresses,
		b.TrieNoAsyncFlush,
		b.NoHistoryIndexDelay,
	)

	b.waitForMelToReadInitMsg(t, b.L3)

	return func() {
		b.L3.cleanup()
	}
}

func (b *NodeBuilder) BuildL2OnL1(t *testing.T) func() {
	if *testflag.ConsensusExecutionInSameProcessUseRPC {
		configureConsensusExecutionOverRPC(b.execConfig, b.nodeConfig, b.l2StackConfig)
	}

	b.L2 = buildOnParentChain(
		t,
		b.ctx,

		b.dataDir,

		b.L1Info,
		b.L1,
		big.NewInt(1337),

		b.chainConfig,
		b.arbOSInit,
		b.l2StackConfig,
		b.execConfig,
		b.nodeConfig,
		b.valnodeConfig,
		b.isSequencer,
		b.L2Info,

		b.initMessage,
		b.addresses,
		b.TrieNoAsyncFlush,
		b.NoHistoryIndexDelay,
	)

	b.waitForMelToReadInitMsg(t, b.L2)

	b.waitForNodeToCatchUpWithParentChain(t)

	_, hasOwnerAccount := b.L2Info.Accounts["Owner"]
	if b.takeOwnership && hasOwnerAccount {
		ownerAddr := b.L2Info.GetAddress("Owner")
		onChainNonce, err := b.L2.Client.PendingNonceAt(b.ctx, ownerAddr)
		Require(t, err)
		b.L2Info.GetInfoWithPrivKey("Owner").Nonce.Store(onChainNonce)

		debugAuth := b.L2Info.GetDefaultTransactOpts("Owner", b.ctx)
		debugAuth.Nonce = new(big.Int).SetUint64(onChainNonce)

		// make auth a chain owner
		arbdebug, err := precompilesgen.NewArbDebug(common.HexToAddress("0xff"), b.L2.Client)
		Require(t, err, "failed to bind ArbDebug precompile")

		tx, err := arbdebug.BecomeChainOwner(&debugAuth)
		Require(t, err, "failed to send BecomeChainOwner tx")

		_, err = EnsureTxSucceeded(b.ctx, b.L2.Client, tx)
		Require(t, err)

		if b.chainConfig.ArbitrumChainParams.InitialArbOSVersion >= params.ArbosVersion_MultiConstraintFix {
			debugAuth.Nonce = nil // let the framework fill the nonce for subsequent calls
			arbowner, err := precompilesgen.NewArbOwner(common.HexToAddress("70"), b.L2.Client)
			Require(t, err)
			tx, err = arbowner.SetGasPricingConstraints(&debugAuth, [][3]uint64{{30_000_000, 102, 800_000}, {15_000_000, 600, 1_600_000}})
			Require(t, err)
			_, err = EnsureTxSucceeded(b.ctx, b.L2.Client, tx)
			Require(t, err)
		}

		if b.chainConfig.ArbitrumChainParams.InitialArbOSVersion >= params.ArbosVersion_60 {
			arbowner, err := precompilesgen.NewArbOwner(common.HexToAddress("70"), b.L2.Client)
			Require(t, err)
			tx, err = arbowner.SetCollectTips(&debugAuth, true)
			Require(t, err)
			_, err = EnsureTxSucceeded(b.ctx, b.L2.Client, tx)
			Require(t, err)
		}
	}

	return func() {
		if b.WithPrestateTracerChecks {
			AutomatedPrestateTracerTest(t, b.L2)
		}
		// Cancel context before stopping nodes so the StartWatchChanErr
		// goroutine exits cleanly via ctx.Done rather than blocking on
		// feedErrChan after shutdown.
		b.ctxCancel()
		b.L2.cleanup()
		if b.L1 != nil && b.L1.cleanup != nil {
			b.L1.cleanup()
		}
		if b.referenceDAServer != nil {
			if err := b.referenceDAServer.Shutdown(context.Background()); err != nil {
				t.Logf("Error shutting down ReferenceDA server: %v", err)
			}
		}
	}
}

// L2 -Only. Enough for tests that needs no interface to L1
// Requires precompiles.AllowDebugPrecompiles = true
func (b *NodeBuilder) BuildL2(t *testing.T) func() {
	if *testflag.ConsensusExecutionInSameProcessUseRPC {
		configureConsensusExecutionOverRPC(b.execConfig, b.nodeConfig, b.l2StackConfig)
	}
	if b.parallelise {
		b.parallelise = false
		t.Parallel()
	}
	err := WaitAndRun(t, b.ctx, 1)
	if err != nil {
		Fatal(t, err)
	}
	b.L2 = NewTestClient(b.ctx)

	AddValNodeIfNeeded(t, b.ctx, b.nodeConfig, true, "", b.valnodeConfig.Wasm.RootPath)

	var executionDB ethdb.Database
	var consensusDB ethdb.Database
	var blockchain *core.BlockChain
	b.L2Info, b.L2.Stack, executionDB, consensusDB, blockchain = createNonL1BlockChainWithStackConfig(
		t, b.L2Info, b.dataDir, b.chainConfig, b.arbOSInit, nil, b.l2StackConfig, b.execConfig, b.TrieNoAsyncFlush, b.NoHistoryIndexDelay)

	execConfigFetcher := NewCommonConfigFetcher(b.execConfig)
	fatalErrChan := make(chan error, 10)
	execNode, err := gethexec.CreateExecutionNode(b.ctx, b.L2.Stack, executionDB, blockchain, execConfigFetcher, gethexec.WithFatalErrChan(fatalErrChan))
	Require(t, err)
	b.L2.ExecutionConfigFetcher = execConfigFetcher

	locator, err := server_common.NewMachineLocator(b.valnodeConfig.Wasm.RootPath)
	Require(t, err)
	consensusConfigFetcher := NewCommonConfigFetcher(b.nodeConfig)
	b.L2.ConsensusNode, err = arbnode.CreateConsensusNode(
		b.ctx, b.L2.Stack, execNode, consensusDB, consensusConfigFetcher, blockchain.Config(),
		nil, nil, nil, nil, nil, fatalErrChan, containers.None[daprovider.BlobReader](), locator.LatestWasmModuleRoot(), nil)
	Require(t, err)
	b.L2.ConsensusConfigFetcher = consensusConfigFetcher

	// Give the node an init message
	err = b.L2.ConsensusNode.TxStreamer.AddFakeInitMessage()
	Require(t, err)

	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(b.ctx, b.L2.Stack, execNode, b.L2.ConsensusNode)
	Require(t, err)

	b.L2.Client = ClientForStack(t, b.L2.Stack, clientForStackUseHTTP(b.l2StackConfig))

	if b.takeOwnership {
		debugAuth := b.L2Info.GetDefaultTransactOpts("Owner", b.ctx)

		// make auth a chain owner
		arbdebug, err := precompilesgen.NewArbDebug(common.HexToAddress("0xff"), b.L2.Client)
		Require(t, err, "failed to bind ArbDebug precompile")

		tx, err := arbdebug.BecomeChainOwner(&debugAuth)
		Require(t, err, "failed to send BecomeChainOwner tx")

		_, err = EnsureTxSucceeded(b.ctx, b.L2.Client, tx)
		Require(t, err)

		if b.chainConfig.ArbitrumChainParams.InitialArbOSVersion >= params.ArbosVersion_60 {
			arbowner, err := precompilesgen.NewArbOwner(common.HexToAddress("70"), b.L2.Client)
			Require(t, err)
			tx, err = arbowner.SetCollectTips(&debugAuth, true)
			Require(t, err)
			_, err = EnsureTxSucceeded(b.ctx, b.L2.Client, tx)
			Require(t, err)
		}
	}

	StartWatchChanErr(t, b.ctx, fatalErrChan, b.L2.ConsensusNode)

	b.L2.ExecNode = execNode
	b.L2.cleanup = cleanup
	b.waitForMelToReadInitMsg(t, b.L2)
	return func() {
		if b.WithPrestateTracerChecks {
			AutomatedPrestateTracerTest(t, b.L2)
		}
		// Cancel context before stopping nodes so the StartWatchChanErr
		// goroutine exits cleanly via ctx.Done rather than blocking on
		// feedErrChan after shutdown.
		b.ctxCancel()
		b.L2.cleanup()
	}
}

type account struct {
	Balance *hexutil.Big                `json:"balance,omitempty"`
	Code    hexutil.Bytes               `json:"code,omitempty"`
	Nonce   *uint64                     `json:"nonce,omitempty"`
	Storage map[common.Hash]common.Hash `json:"storage,omitempty"`
}

type accountDump struct {
	Balance       *big.Int
	Nonce         uint64
	Code          []byte
	HashedStorage map[common.Hash]common.Hash
}

type stateDump struct {
	HashedAccounts map[common.Hash]*accountDump
}

// This uses the trie iterator to dump the state at a given block number.
// Ideally we'd use debug_dumpBlock, but it has a limit of 256 accounts,
// and we don't support configuring preimage storage which is necessary for it.
func dumpState(t *testing.T, client *TestClient, blockNumber uint64) *stateDump {
	bc := client.ExecNode.Backend.BlockChain()
	block := bc.GetBlockByNumber(blockNumber)
	sdb, err := bc.StateAt(block.Header())
	Require(t, err)
	trieId := trie.TrieID(block.Root())
	tr, err := trie.New(trieId, sdb.Database().TrieDB())
	Require(t, err)

	trieIt, err := tr.NodeIterator(nil)
	Require(t, err)
	it := trie.NewIterator(trieIt)
	dump := &stateDump{
		HashedAccounts: make(map[common.Hash]*accountDump),
	}
	for it.Next() {
		var data types.StateAccount
		err = rlp.DecodeBytes(it.Value, &data)
		Require(t, err)
		account := &accountDump{
			Balance:       data.Balance.ToBig(),
			Nonce:         data.Nonce,
			HashedStorage: make(map[common.Hash]common.Hash),
		}
		addrHash := common.BytesToHash(it.Key)

		dump.HashedAccounts[addrHash] = account
		if len(data.CodeHash) > 0 {
			codeHash := common.BytesToHash(data.CodeHash)
			if codeHash != types.EmptyCodeHash {
				account.Code = sdb.Reader().Code(common.Address{}, codeHash)
			}
		}

		if data.Root != types.EmptyRootHash {
			storageTrie, err := trie.NewStateTrie(trie.StorageTrieID(block.Root(), addrHash, data.Root), sdb.Database().TrieDB())
			Require(t, err)
			storageIt, err := storageTrie.NodeIterator(nil)
			Require(t, err)
			storageIterator := trie.NewIterator(storageIt)
			for storageIterator.Next() {
				key := common.BytesToHash(storageIterator.Key)
				_, value, _, err := rlp.Split(storageIterator.Value)
				Require(t, err)
				account.HashedStorage[key] = common.BytesToHash(value)
			}
		}
	}

	return dump
}

type PrePostStateMap struct {
	Post stateMap `json:"post"`
	Pre  stateMap `json:"pre"`
}

type stateMap = map[common.Address]*account

type blockTraceResult struct {
	Result PrePostStateMap `json:"result"`
	TxHash common.Hash     `json:"txHash"`
	Error  string          `json:"error"`
}

func AutomatedPrestateTracerTest(t *testing.T, client *TestClient) {
	blockHeight, err := client.Client.BlockNumber(client.ctx)
	Require(t, err)
	runningState := dumpState(t, client, 1)

	for block := uint64(2); block <= blockHeight; block++ {
		var traces []blockTraceResult
		traceConfig := map[string]interface{}{
			"tracer": "prestateTracer",
			"tracerConfig": map[string]interface{}{
				"diffMode": true,
			},
		}

		// #nosec G115
		err = client.Client.Client().CallContext(client.ctx, &traces, "debug_traceBlockByNumber", rpc.BlockNumber(block), traceConfig)
		Require(t, err)

		for i, trace := range traces {
			if trace.Error != "" {
				Fatal(t, "Tracer returned error for tx ", trace.TxHash, ": ", trace.Error)
			}
			for addr, contents := range trace.Result.Pre {
				hashedAddr := crypto.Keccak256Hash(addr.Bytes())
				runningAccount := runningState.HashedAccounts[hashedAddr]
				if runningAccount == nil {
					Fatal(t, "Account ", addr, " not found in previous state for prestate tracer test")
				}
				if contents.Balance == nil {
					Fatal(t, "Balance of account ", addr, " was nil in prestate tracer")
				}
				if !arbmath.BigEquals(contents.Balance.ToInt(), runningAccount.Balance) {
					Fatal(t, "Balance of account ", addr, " was ", runningAccount.Balance, " but tracer shows ", contents.Balance.ToInt())
				}

				// That just means zero nonce has been serialized to nil
				if contents.Nonce == nil && runningAccount.Nonce != 0 {
					Fatal(t, "Nonce of account ", addr, " was nil in prestate tracer")
				}

				if (contents.Nonce == nil && runningAccount.Nonce != 0) ||
					(contents.Nonce != nil && *contents.Nonce != runningAccount.Nonce) {
					Fatal(t, "Nonce of account ", addr, " was ", runningAccount.Nonce, " but tracer shows ", contents.Nonce)
				}
				if (len(contents.Code) != 0) != (len(runningAccount.Code) != 0) {
					Fatal(t, "Code presence of account ", addr, " was ", len(runningAccount.Code) != 0, " but tracer shows ", len(contents.Code) != 0)
				}
				if !bytes.Equal(contents.Code, runningAccount.Code) {
					Fatal(t, "Code of account ", addr, " was incorrect in prestate tracer")
				}
				accountPostTrace, accountInPost := trace.Result.Post[addr]

				for key, val := range contents.Storage {
					hashedKey := crypto.Keccak256Hash(key.Bytes())
					previousVal := runningAccount.HashedStorage[hashedKey]
					if i > 2 && val != previousVal {
						Fatal(t, "Account ", addr, " storage key ", key, " was ", previousVal, " but tracer shows ", val)
					}

					if accountInPost {
						_, storageInPost := accountPostTrace.Storage[key]
						if !storageInPost {
							// This slot was deleted
							delete(runningAccount.HashedStorage, hashedKey)
						}
					}
				}
				if !accountInPost {
					// This account was deleted
					delete(runningState.HashedAccounts, hashedAddr)
				}
			}

			for addr, contents := range trace.Result.Post {
				hashedAddr := crypto.Keccak256Hash(addr.Bytes())
				runningAccount, hadAccount := runningState.HashedAccounts[hashedAddr]
				preTrace, inPre := trace.Result.Pre[addr]

				if !hadAccount {
					runningAccount = &accountDump{
						HashedStorage: make(map[common.Hash]common.Hash),
					}
					runningState.HashedAccounts[hashedAddr] = runningAccount
				} else if !inPre {
					Fatal(t, "Account ", addr, " was not in tracer prestate but was in state")
				}
				if contents.Balance != nil {
					runningAccount.Balance = contents.Balance.ToInt()
				} else {
					runningAccount.Balance = new(big.Int).SetUint64(0)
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
						_, hadPreStorage := preTrace.Storage[key]
						if !hadPreStorage && runningAccount.HashedStorage[hashedKey] != (common.Hash{}) {
							Fatal(t, "Account ", addr, " storage key ", key, " was in state but not in prestate tracer")
						}
					}

					runningAccount.HashedStorage[hashedKey] = val
				}
			}
		}

		expectedState := dumpState(t, client, block)

		diff := cmp.Diff(expectedState, runningState, cmp.Comparer(func(x, y *big.Int) bool {
			return x.Cmp(y) == 0
		}))
		if diff != "" {
			Fatal(t, "State mismatch at block ", block, ":\n", diff)
		}
	}
}

// StopL2ForRestart cancels the builder context so the StartWatchChanErr
// goroutine exits cleanly, cleans up the L2 node, and creates a fresh
// builder context derived from parentCtx for subsequent Build2ndNode calls.
func (b *NodeBuilder) StopL2ForRestart(parentCtx context.Context) {
	b.ctxCancel()
	b.L2.cleanup()
	b.ctx, b.ctxCancel = context.WithCancel(parentCtx)
}

// L2 -Only. RestartL2Node shutdowns the existing l2 node and start it again using the same data dir.
func (b *NodeBuilder) RestartL2Node(t *testing.T) {
	if b.L2 == nil {
		t.Fatalf("L2 was not created")
	}
	b.L2.cleanup()

	l2info, stack, executionDB, consensusDB, blockchain := createNonL1BlockChainWithStackConfig(t, b.L2Info, b.dataDir, b.chainConfig, b.arbOSInit, b.initMessage, b.l2StackConfig, b.execConfig, b.TrieNoAsyncFlush, b.NoHistoryIndexDelay)

	execConfigFetcher := NewCommonConfigFetcher(b.execConfig)
	feedErrChan := make(chan error, 10)
	execNode, err := gethexec.CreateExecutionNode(b.ctx, stack, executionDB, blockchain, execConfigFetcher, gethexec.WithParentChain(b.L2.ExecNode.ParentChain), gethexec.WithFatalErrChan(feedErrChan))
	Require(t, err)

	locator, err := server_common.NewMachineLocator(b.valnodeConfig.Wasm.RootPath)
	Require(t, err)
	var sequencerTxOpts *bind.TransactOpts
	var validatorTxOpts *bind.TransactOpts
	var dataSigner signature.DataSignerFunc
	var l1Client *ethclient.Client
	if b.withL1 {
		sequencerTxOptsNP := b.L1Info.GetDefaultTransactOpts("Sequencer", b.ctx)
		sequencerTxOpts = &sequencerTxOptsNP
		validatorTxOptsNP := b.L1Info.GetDefaultTransactOpts("Validator", b.ctx)
		validatorTxOpts = &validatorTxOptsNP
		dataSigner = signature.DataSignerFromPrivateKey(b.L1Info.GetInfoWithPrivKey("Sequencer").PrivateKey)
		l1Client = b.L1.Client
	}
	consensusConfigFetcher := NewCommonConfigFetcher(b.nodeConfig)
	currentNode, err := arbnode.CreateConsensusNode(b.ctx, stack, execNode, consensusDB, consensusConfigFetcher, blockchain.Config(), l1Client, b.addresses, validatorTxOpts, sequencerTxOpts, dataSigner, feedErrChan, containers.None[daprovider.BlobReader](), locator.LatestWasmModuleRoot(), b.L2.ConsensusNode.ParentChain)
	Require(t, err)

	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(b.ctx, stack, execNode, currentNode)
	Require(t, err)
	client := ClientForStack(t, stack, clientForStackUseHTTP(b.l2StackConfig))

	StartWatchChanErr(t, b.ctx, feedErrChan, currentNode)

	l2 := NewTestClient(b.ctx)
	l2.ConsensusNode = currentNode
	l2.Client = client
	l2.ExecNode = execNode
	l2.cleanup = cleanup
	l2.Stack = stack
	l2.ExecutionConfigFetcher = execConfigFetcher
	l2.ConsensusConfigFetcher = consensusConfigFetcher

	b.L2 = l2
	b.L2Info = l2info
}

func build2ndNode(
	t *testing.T,
	ctx context.Context,

	firstNodeStackConfig *node.Config,
	firsNodeExecConfig *gethexec.Config,
	firstNodeNodeConfig *arbnode.Config,
	firstNodeInfo info,
	firstNodeTestClient *TestClient,
	valnodeConfig *valnode.Config,

	parentChainTestClient *TestClient,
	parentChainInfo info,

	params *SecondNodeParams,

	addresses *chaininfo.RollupAddresses,
	initMessage *arbostypes.ParsedInitMessage,
	noHistoryIndexDelay bool,
) (*TestClient, func()) {
	if params.nodeConfig == nil {
		params.nodeConfig = arbnode.ConfigDefaultL1NonSequencerTest()
		params.nodeConfig.MessageExtraction.Enable = firstNodeNodeConfig.MessageExtraction.Enable
	}
	if params.anyTrustConfig != nil {
		params.nodeConfig.DA.AnyTrust = *params.anyTrustConfig
	}
	if params.stackConfig == nil {
		params.stackConfig = firstNodeStackConfig
		// should use different dataDir from the previously used ones
		params.stackConfig.DataDir = t.TempDir()
		params.stackConfig.HTTPPort = 0
	}
	if params.initData == nil {
		params.initData = &firstNodeInfo.ArbInitData
	}
	if params.execConfig == nil {
		params.execConfig = firsNodeExecConfig
	}
	if params.addresses == nil {
		params.addresses = addresses
	}
	if params.execConfig.RPC.MaxRecreateStateDepth == arbitrum.UninitializedMaxRecreateStateDepth {
		if params.execConfig.Caching.Archive {
			params.execConfig.RPC.MaxRecreateStateDepth = arbitrum.DefaultArchiveNodeMaxRecreateStateDepth
		} else {
			params.execConfig.RPC.MaxRecreateStateDepth = arbitrum.DefaultNonArchiveNodeMaxRecreateStateDepth
		}
	}
	if firstNodeNodeConfig.BatchPoster.Enable && params.nodeConfig.BatchPoster.Enable && params.nodeConfig.BatchPoster.RedisUrl == "" {
		t.Fatal("The batch poster must use Redis when enabled for multiple nodes")
	}
	if *testflag.ConsensusExecutionInSameProcessUseRPC {
		configureConsensusExecutionOverRPC(params.execConfig, params.nodeConfig, params.stackConfig)
	}

	var cleanup func()
	testClient := NewTestClient(ctx)
	testClient.Client, testClient.ConsensusNode, testClient.ExecNode, cleanup, testClient.ConsensusConfigFetcher, testClient.ExecutionConfigFetcher =
		Create2ndNodeWithConfig(t, ctx, firstNodeTestClient.ConsensusNode, firstNodeTestClient.ExecNode, parentChainTestClient.Client, parentChainInfo, params.initData, params.nodeConfig, params.execConfig, params.stackConfig, valnodeConfig, params.addresses, initMessage, params.useExecutionClientOnly, parentChainTestClient.L1BlobReader, firstNodeTestClient.ConsensusNode.ParentChain, noHistoryIndexDelay, params.fatalErrChan)
	testClient.cleanup = cleanup

	testClient.L1BlobReader = parentChainTestClient.L1BlobReader
	return testClient, func() { testClient.cleanup() }
}

func (b *NodeBuilder) Build2ndNode(t *testing.T, params *SecondNodeParams) (*TestClient, func()) {
	DontWaitAndRun(t, b.ctx, 1)
	if b.L2 == nil {
		t.Fatal("builder did not previously build an L2 Node")
	}
	if b.L1 == nil {
		t.Fatal("builder did not previously build an L1 Node")
	}
	return build2ndNode(
		t,
		b.ctx,

		b.l2StackConfig,
		b.execConfig,
		b.nodeConfig,
		b.L2Info,
		b.L2,
		b.valnodeConfig,

		b.L1,
		b.L1Info,

		params,

		b.addresses,
		b.initMessage,
		b.NoHistoryIndexDelay,
	)
}

func (b *NodeBuilder) Build2ndNodeOnL3(t *testing.T, params *SecondNodeParams) (*TestClient, func()) {
	DontWaitAndRun(t, b.ctx, 1)
	if b.L3 == nil {
		t.Fatal("builder did not previously built an L3 Node")
	}
	if b.L2 == nil {
		t.Fatal("builder did not previously build an L2 Node")
	}
	if b.L1 == nil {
		t.Fatal("builder did not previously build an L1 Node")
	}
	return build2ndNode(
		t,
		b.ctx,

		b.l3Config.stackConfig,
		b.l3Config.execConfig,
		b.l3Config.nodeConfig,
		b.L3Info,
		b.L3,
		b.l3Config.valnodeConfig,

		b.L2,
		b.L2Info,

		params,

		b.l3Addresses,
		b.l3InitMessage,
		b.NoHistoryIndexDelay,
	)
}

func (b *NodeBuilder) BridgeBalance(t *testing.T, account string, amount *big.Int) (*types.Transaction, *types.Receipt) {
	return BridgeBalance(t, account, amount, b.L1Info, b.L2Info, b.L1.Client, b.L2.Client, b.ctx)
}

// checkBatchPosting sends a transaction and verifies it gets posted to L1 and syncs to followers. Returns the L2 block
// number of the transaction.
//
// This function works quickly because TestBatchPosterConfig sets MaxDelay=0, which forces
// the batch poster to post batches immediately rather than waiting (production uses MaxDelay=1 hour).
// The L1 block creation loop provides additional insurance that the batch posts quickly by:
//  1. Advancing L1 time to trigger any time-based posting logic
//  2. Ensuring the sequencer "catches up" to recent L1 state
//  3. Making the test deterministic and faster
//
// Note: In production with MaxDelay=1h, you'd need to wait much longer or have a full batch
// before posting occurs. This aggressive test configuration (MaxDelay=0, PollInterval=10ms)
// is designed for fast CI/CD, not realistic production behavior.
func checkBatchPosting(t *testing.T, ctx context.Context, builder *NodeBuilder, l2clientB *ethclient.Client) *big.Int {
	t.Helper()

	// Prepare transfer transaction on L2
	transferAmount := big.NewInt(1e12)
	recipientName := fmt.Sprintf("Recipient_%d", testhelpers.RandomUint32(0, 1<<30))
	builder.L2Info.GenerateAccount(recipientName)
	recipient := builder.L2Info.GetAddress(recipientName)
	tx := builder.L2Info.PrepareTxTo("Owner", &recipient, builder.L2Info.TransferGas, transferAmount, nil)

	// Check recipient balance before transfer
	recipientBalanceBefore, err := l2clientB.BalanceAt(ctx, recipient, nil)
	Require(t, err)

	// Send L2 transaction and wait for execution
	builder.L2.SendWaitTestTransactions(t, []*types.Transaction{tx})

	// Brief pause for inbox reader to process the message
	time.Sleep(time.Millisecond * 100)

	// Create L1 blocks to trigger batch posting (with MaxDelay=0, this ensures immediate posting)
	AdvanceL1(t, ctx, builder.L1.Client, builder.L1Info, 30)

	// Ensure the second node successfully processed the batch
	receipt, err := WaitForTx(ctx, l2clientB, tx.Hash(), time.Second*30)
	Require(t, err)

	recipientBalanceAfter, err := l2clientB.BalanceAt(ctx, recipient, nil)
	Require(t, err)

	expectedBalance := big.NewInt(0).Add(recipientBalanceBefore, transferAmount)
	if recipientBalanceAfter.Cmp(expectedBalance) != 0 {
		Fatal(t, "Unexpected balance:", recipientBalanceAfter)
	}

	return receipt.BlockNumber
}

func TransferBalance(
	t *testing.T, from, to string, amount *big.Int, l2info info, client *ethclient.Client, ctx context.Context,
) (*types.Transaction, *types.Receipt) {
	t.Helper()
	return TransferBalanceTo(t, from, l2info.GetAddress(to), amount, l2info, client, ctx)
}

func TransferBalanceTo(
	t *testing.T, from string, to common.Address, amount *big.Int, l2info info, client *ethclient.Client, ctx context.Context,
) (*types.Transaction, *types.Receipt) {
	t.Helper()
	tx := l2info.PrepareTxTo(from, &to, l2info.TransferGas, amount, nil)
	err := client.SendTransaction(ctx, tx)
	Require(t, err)
	res, err := EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)
	return tx, res
}

// if l2client is not nil - will wait until balance appears in l2
func BridgeBalance(
	t *testing.T, account string, amount *big.Int, l1info info, l2info info, l1client *ethclient.Client, l2client *ethclient.Client, ctx context.Context,
) (*types.Transaction, *types.Receipt) {
	t.Helper()

	// setup or validate the same account on l2info
	l1acct := l1info.GetInfoWithPrivKey(account)
	if l2info.Accounts[account] == nil {
		l2info.SetFullAccountInfo(account, &AccountInfo{
			Address:    l1acct.Address,
			PrivateKey: l1acct.PrivateKey,
		})
	} else {
		l2acct := l2info.GetInfoWithPrivKey(account)
		if l2acct.PrivateKey.X.Cmp(l1acct.PrivateKey.X) != 0 ||
			l2acct.PrivateKey.Y.Cmp(l1acct.PrivateKey.Y) != 0 {
			Fatal(t, "l2 account already exists and not compatible to l1")
		}
	}

	// check previous balance
	var l2Balance *big.Int
	var err error
	if l2client != nil {
		l2Balance, err = l2client.BalanceAt(ctx, l2info.GetAddress("Faucet"), nil)
		Require(t, err)
	}

	// send transaction
	data, err := hex.DecodeString("0f4d14e9000000000000000000000000000000000000000000000000000082f79cd90000")
	Require(t, err)
	tx := l1info.PrepareTx(account, "Inbox", l1info.TransferGas*100, amount, data)
	err = l1client.SendTransaction(ctx, tx)
	Require(t, err)
	res, err := EnsureTxSucceeded(ctx, l1client, tx)
	Require(t, err)

	// wait for balance to appear in l2
	if l2client != nil {
		l2Balance.Add(l2Balance, amount)
		for i := 0; true; i++ {
			balance, err := l2client.BalanceAt(ctx, l2info.GetAddress("Faucet"), nil)
			Require(t, err)
			if balance.Cmp(l2Balance) >= 0 {
				break
			}
			TransferBalance(t, "Faucet", "User", big.NewInt(1), l1info, l1client, ctx)
			if ctx.Err() != nil {
				Fatal(t, "bridging failed: context cancelled")
			}
			// Each loop iteration creates one L1 block. Under -race the
			// L1→L2 pipeline is significantly slower, hence the generous
			// 600-iteration budget.
			if i > 600 {
				Fatal(t, "bridging failed")
			}
			<-time.After(time.Millisecond * 100)
		}
	}

	return tx, res
}

// AdvanceL1 sends dummy transactions to L1 to create blocks.
func AdvanceL1(
	t *testing.T,
	ctx context.Context,
	l1client *ethclient.Client,
	l1info *BlockchainTestInfo,
	numBlocks int,
) {
	for i := 0; i < numBlocks; i++ {
		SendWaitTestTransactions(t, ctx, l1client, []*types.Transaction{
			l1info.PrepareTx("Faucet", "Faucet", 30000, big.NewInt(1e12), nil),
		})
	}
}

func SendSignedTxesInBatchViaL1(
	t *testing.T,
	ctx context.Context,
	l1info *BlockchainTestInfo,
	l1client *ethclient.Client,
	l2client *ethclient.Client,
	delayedTxes types.Transactions,
) types.Receipts {
	delayedInboxContract, err := bridgegen.NewInbox(l1info.GetAddress("Inbox"), l1client)
	Require(t, err)
	usertxopts := l1info.GetDefaultTransactOpts("User", ctx)

	wraped, err := gethexec.L2MessageBatchDataFromTxes(delayedTxes)
	Require(t, err)
	l1tx, err := delayedInboxContract.SendL2Message(&usertxopts, wraped)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, l1client, l1tx)
	Require(t, err)

	AdvanceL1(t, ctx, l1client, l1info, 30)
	var receipts types.Receipts
	for _, tx := range delayedTxes {
		receipt, err := EnsureTxSucceeded(ctx, l2client, tx)
		Require(t, err)
		receipts = append(receipts, receipt)
	}
	return receipts
}

func SendSignedTxViaL1(
	t *testing.T,
	ctx context.Context,
	l1info *BlockchainTestInfo,
	l1client *ethclient.Client,
	l2client *ethclient.Client,
	delayedTx *types.Transaction,
) *types.Receipt {
	delayedInboxContract, err := bridgegen.NewInbox(l1info.GetAddress("Inbox"), l1client)
	Require(t, err)
	usertxopts := l1info.GetDefaultTransactOpts("User", ctx)

	txbytes, err := delayedTx.MarshalBinary()
	Require(t, err)
	txwrapped := append([]byte{arbos.L2MessageKind_SignedTx}, txbytes...)
	l1tx, err := delayedInboxContract.SendL2Message(&usertxopts, txwrapped)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, l1client, l1tx)
	Require(t, err)

	AdvanceL1(t, ctx, l1client, l1info, 30)
	receipt, err := EnsureTxSucceeded(ctx, l2client, delayedTx)
	Require(t, err)
	return receipt
}

func SendUnsignedTxViaL1(
	t *testing.T,
	ctx context.Context,
	l1info *BlockchainTestInfo,
	l1client *ethclient.Client,
	l2client *ethclient.Client,
	templateTx *types.Transaction,
) *types.Receipt {
	delayedInboxContract, err := bridgegen.NewInbox(l1info.GetAddress("Inbox"), l1client)
	Require(t, err)

	usertxopts := l1info.GetDefaultTransactOpts("User", ctx)
	remapped := arbosutil.RemapL1Address(usertxopts.From)
	nonce, err := l2client.NonceAt(ctx, remapped, nil)
	Require(t, err)

	unsignedTx := types.NewTx(&types.ArbitrumUnsignedTx{
		ChainId:   templateTx.ChainId(),
		From:      remapped,
		Nonce:     nonce,
		GasFeeCap: templateTx.GasFeeCap(),
		Gas:       templateTx.Gas(),
		To:        templateTx.To(),
		Value:     templateTx.Value(),
		Data:      templateTx.Data(),
	})

	l1tx, err := delayedInboxContract.SendUnsignedTransaction(
		&usertxopts,
		arbmath.UintToBig(unsignedTx.Gas()),
		unsignedTx.GasFeeCap(),
		arbmath.UintToBig(unsignedTx.Nonce()),
		*unsignedTx.To(),
		unsignedTx.Value(),
		unsignedTx.Data(),
	)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, l1client, l1tx)
	Require(t, err)

	AdvanceL1(t, ctx, l1client, l1info, 30)
	receipt, err := EnsureTxSucceeded(ctx, l2client, unsignedTx)
	Require(t, err)
	return receipt
}

func GetBaseFee(t *testing.T, client *ethclient.Client, ctx context.Context) *big.Int {
	header, err := client.HeaderByNumber(ctx, nil)
	Require(t, err)
	return header.BaseFee
}

func GetBaseFeeAt(t *testing.T, client *ethclient.Client, ctx context.Context, blockNum *big.Int) *big.Int {
	header, err := client.HeaderByNumber(ctx, blockNum)
	Require(t, err)
	return header.BaseFee
}

type ConfigFetcher[T any] interface {
	Set(*T)
	Get() *T
	Start(context.Context)
	StopAndWait()
	Started() bool
}

type commonConfigFetcher[T any] struct {
	config atomic.Pointer[T]
}

func cloneAndValidateConfig[T any](cfg *T) *T {
	var b bytes.Buffer
	if err := gob.NewEncoder(&b).Encode(cfg); err != nil {
		panic("error marshalling config using gob: " + err.Error())
	}
	data := b.Bytes()
	var clonedCfg T
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&clonedCfg); err != nil {
		panic("error unmarshalling bytes using gob into clonedCfg: " + err.Error())
	}
	if v, ok := any(&clonedCfg).(interface{ Validate() error }); ok {
		if err := v.Validate(); err != nil {
			panic("invalid cloned config: " + err.Error())
		}
	}
	return &clonedCfg
}

func NewCommonConfigFetcher[T any](cfg *T) ConfigFetcher[T] {
	clonedCfg := cloneAndValidateConfig(cfg)
	fetcher := &commonConfigFetcher[T]{}
	fetcher.config.Store(clonedCfg)
	return fetcher
}

// Set first clones the cfg and then stores the new config atomically
func (fetcher *commonConfigFetcher[T]) Set(cfg *T) {
	clonedCfg := cloneAndValidateConfig(cfg)
	fetcher.config.Store(clonedCfg)
}

func (fetcher *commonConfigFetcher[T]) Get() *T {
	return fetcher.config.Load()
}

func (fetcher *commonConfigFetcher[T]) Start(context.Context) {}
func (fetcher *commonConfigFetcher[T]) StopAndWait()          {}
func (fetcher *commonConfigFetcher[T]) Started() bool         { return true }

func createRedisGroup(ctx context.Context, t *testing.T, streamName string, client redis.UniversalClient) {
	t.Helper()
	// Stream name and group name are the same.
	if _, err := client.XGroupCreateMkStream(ctx, streamName, streamName, "$").Result(); err != nil {
		log.Debug("Error creating stream group", "err", err)
	}
}

func destroyRedisGroup(ctx context.Context, t *testing.T, streamName string, client redis.UniversalClient) {
	t.Helper()
	if client == nil {
		return
	}
	if _, err := client.XGroupDestroy(ctx, streamName, streamName).Result(); err != nil {
		log.Debug("Error destroying a stream group", "error", err)
	}
}

func createTestValidationNode(t *testing.T, ctx context.Context, config *valnode.Config, spawnerOpts ...server_arb.SpawnerOption) (*valnode.ValidationNode, *node.Node) {
	stackConf := node.DefaultConfig
	stackConf.HTTPPort = 0
	stackConf.DataDir = ""
	stackConf.WSHost = "127.0.0.1"
	stackConf.WSPort = 0
	stackConf.WSModules = []string{server_api.Namespace}
	stackConf.P2P.NoDiscovery = true
	stackConf.P2P.ListenAddr = ""
	stackConf.DBEngine = env.GetTestDatabaseEngine()

	valnode.EnsureValidationExposedViaAuthRPC(&stackConf)

	stack, err := node.New(&stackConf)
	Require(t, err)

	configFetcher := func() *valnode.Config { return config }
	valnode, err := valnode.CreateValidationNode(configFetcher, stack, nil, spawnerOpts...)
	Require(t, err)

	err = stack.Start()
	Require(t, err)

	err = valnode.Start(ctx)
	Require(t, err)

	var redisConsumer *valnoderedis.ValidationServer
	if config.Arbitrator.RedisValidationServerConfig.Enabled() {
		redisConsumer, err = valnoderedis.NewValidationServer(&config.Arbitrator.RedisValidationServerConfig, valnode.GetExec())
		Require(t, err)
		redisConsumer.Start(ctx)
	}

	t.Cleanup(func() {
		stack.Close()
		valnode.Stop()
		if redisConsumer != nil {
			redisConsumer.StopOnly()
		}
	})

	return valnode, stack
}

type validated interface {
	Validate() error
}

func StaticFetcherFrom[T any](t *testing.T, config *T) func() *T {
	t.Helper()
	tCopy := *config
	asEmptyIf := interface{}(&tCopy)
	if asValidtedIf, ok := asEmptyIf.(validated); ok {
		err := asValidtedIf.Validate()
		if err != nil {
			Fatal(t, err)
		}
	}
	return func() *T { return &tCopy }
}

func configByValidationNode(clientConfig *arbnode.Config, valStack *node.Node) {
	clientConfig.BlockValidator.ValidationServerConfigs[0].URL = valStack.WSEndpoint()
	clientConfig.BlockValidator.ValidationServerConfigs[0].JWTSecret = ""
}

func currentRootModule(t *testing.T) common.Hash {
	t.Helper()
	locator, err := server_common.NewMachineLocator("")
	if err != nil {
		t.Fatalf("Error creating machine locator: %v", err)
	}
	return locator.LatestWasmModuleRoot()
}

func AddValNodeIfNeeded(t *testing.T, ctx context.Context, nodeConfig *arbnode.Config, useJit bool, redisURL string, wasmRootDir string) {
	if !nodeConfig.ValidatorRequired() || nodeConfig.BlockValidator.ValidationServerConfigs[0].URL != "" {
		return
	}
	AddValNode(t, ctx, nodeConfig, useJit, redisURL, wasmRootDir)
}

func AddValNode(t *testing.T, ctx context.Context, nodeConfig *arbnode.Config, useJit bool, redisURL string, wasmRootDir string) *node.Node {
	conf := valnode.TestValidationConfig
	conf.UseJit = useJit
	conf.Wasm.RootPath = wasmRootDir
	DontWaitAndRun(t, ctx, 2)
	// Enable redis streams when URL is specified
	if redisURL != "" {
		conf.Arbitrator.RedisValidationServerConfig = rediscons.TestValidationServerConfig
		redisClient, err := redisutil.RedisClientFromURL(redisURL)
		if err != nil {
			t.Fatalf("Error creating redis coordinator: %v", err)
		}
		redisStream := server_api.RedisStreamForRoot(rediscons.TestValidationServerConfig.StreamPrefix, currentRootModule(t))
		createRedisGroup(ctx, t, redisStream, redisClient)
		redisBoldStream := server_api.RedisBoldStreamForRoot(rediscons.TestValidationServerConfig.StreamPrefix, currentRootModule(t))
		createRedisGroup(ctx, t, redisBoldStream, redisClient)
		conf.Arbitrator.RedisValidationServerConfig.RedisURL = redisURL
		t.Cleanup(func() {
			destroyRedisGroup(ctx, t, redisStream, redisClient)
			destroyRedisGroup(ctx, t, redisBoldStream, redisClient)
		})
		conf.Arbitrator.RedisValidationServerConfig.ModuleRoots = []string{currentRootModule(t).Hex()}
	}
	_, valStack := createTestValidationNode(t, ctx, &conf)
	configByValidationNode(nodeConfig, valStack)
	return valStack
}

var (
	blockChallengeLeafHeight     = uint64(1 << 5) // 32
	bigStepChallengeLeafHeight   = uint64(1 << 10)
	smallStepChallengeLeafHeight = uint64(1 << 10)
)

// deployOnParentChainTimeout has to exceed bold/retry's 30-second sleep between attempts.
const deployOnParentChainTimeout = 2 * time.Minute

// deployCustomDAOSP deploys the OneStepProver contracts configured for custom DA.
// Returns the address of the custom OneStepProofEntry contract.
func deployCustomDAOSP(
	t *testing.T,
	ctx context.Context,
	client *ethclient.Client,
	opts *bind.TransactOpts,
	refDAValidatorAddr common.Address,
) common.Address {
	// Deploy custom OneStepProverHostIo with the ReferenceDAProofValidator
	ospHostIoAddr, tx, _, err := ospgen.DeployOneStepProverHostIo(opts, client, refDAValidatorAddr)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)

	// Deploy the other OSP contracts
	osp0Addr, tx, _, err := ospgen.DeployOneStepProver0(opts, client)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)

	ospMemAddr, tx, _, err := ospgen.DeployOneStepProverMemory(opts, client)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)

	ospMathAddr, tx, _, err := ospgen.DeployOneStepProverMath(opts, client)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)

	// Deploy custom OneStepProofEntry with all the OSP contracts
	customOspAddr, tx, _, err := ospgen.DeployOneStepProofEntry(opts, client, osp0Addr, ospMemAddr, ospMathAddr, ospHostIoAddr)
	Require(t, err)
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)

	return customOspAddr
}

func deployOnParentChain(
	t *testing.T,
	ctx context.Context,
	parentChainInfo info,
	parentChainClient *ethclient.Client,
	parentChainReaderConfig *headerreader.Config,
	chainConfig *params.ChainConfig,
	wasmModuleRoot common.Hash,
	prodConfirmPeriodBlocks bool,
	chainSupportsBlobs bool,
	deployConfig DeployConfig,
) (*chaininfo.RollupAddresses, *arbostypes.ParsedInitMessage) {
	// Must precede the transact opts below, which carry this ctx into bind's
	// nonce, gas and send calls.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(float64(deployOnParentChainTimeout)*getTestTimeoutScale()))
	defer cancel()

	var fundingTxs []*types.Transaction
	for _, acct := range DefaultChainAccounts {
		if !parentChainInfo.HasAccount(acct) {
			parentChainInfo.GenerateAccount(acct)
			fundingTxs = append(fundingTxs, parentChainInfo.PrepareTx("Faucet", acct, parentChainInfo.TransferGas, big.NewInt(9223372036854775807), nil))
		}
	}
	if len(fundingTxs) > 0 {
		// TODO(NIT-3910): Use ArbosInitializationInfo to fund accounts at genesis instead of sending transactions
		SendWaitTestTransactions(t, ctx, parentChainClient, fundingTxs)
	}

	parentChainTransactionOpts := parentChainInfo.GetDefaultTransactOpts("RollupOwner", ctx)
	serializedChainConfig, err := json.Marshal(chainConfig)
	Require(t, err)

	arbSys, _ := precompilesgen.NewArbSys(types.ArbSysAddress, parentChainClient)
	parentChainReader, err := headerreader.New(ctx, parentChainClient, func() *headerreader.Config { return parentChainReaderConfig }, arbSys)
	Require(t, err)
	parentChainReader.Start(ctx)
	defer parentChainReader.StopAndWait()

	nativeToken := common.Address{}
	maxDataSize := big.NewInt(117964)

	// Deploy ReferenceDA contracts if enabled (needed for both BOLD and legacy)
	if deployConfig.DeployReferenceDAContracts {
		t.Logf("Deploying ReferenceDA contracts (deployConfig.DeployReferenceDAContracts = true)")
		// Deploy ReferenceDAProofValidator with trusted signers
		// Using Sequencer as the trusted signer since it's the one signing certificates
		trustedSigners := []common.Address{parentChainInfo.GetAddress("Sequencer")}
		refDAValidatorAddr, tx, _, err := localgen.DeployReferenceDAProofValidator(
			&parentChainTransactionOpts, parentChainReader.Client(), trustedSigners)
		Require(t, err)
		_, err = EnsureTxSucceeded(ctx, parentChainReader.Client(), tx)
		Require(t, err)

		// Store the validator address in parentChainInfo
		parentChainInfo.SetContract("ReferenceDAProofValidator", refDAValidatorAddr)
		t.Logf("Set ReferenceDAProofValidator contract address: %s", refDAValidatorAddr.Hex())
	}

	var addresses *chaininfo.RollupAddresses
	if deployConfig.DeployBold {
		stakeToken, tx, _, err := localgen.DeployTestWETH9(
			&parentChainTransactionOpts,
			parentChainReader.Client(),
			"Weth",
			"WETH",
		)
		Require(t, err)
		_, err = EnsureTxSucceeded(ctx, parentChainReader.Client(), tx)
		Require(t, err)
		miniStakeValues := []*big.Int{big.NewInt(5), big.NewInt(4), big.NewInt(3), big.NewInt(2), big.NewInt(1)}
		genesisExecutionState := rollupgen.AssertionState{
			GlobalState:    rollupgen.GlobalState{},
			MachineStatus:  1, // Finished
			EndHistoryRoot: [32]byte{},
		}
		genesisInboxCount := common.Big0
		if deployConfig.GenesisAssertionState != nil {
			genesisExecutionState = *deployConfig.GenesisAssertionState
			genesisInboxCount = deployConfig.GenesisInboxCount
		}
		bufferConfig := rollupgen.BufferConfig{
			Threshold:            deployConfig.DelayBufferThreshold, // number of blocks
			Max:                  14400,                             // 2 days of blocks
			ReplenishRateInBasis: 500,                               // 5%
		}
		cfg := rollupgen.Config{
			MiniStakeValues:        miniStakeValues,
			ConfirmPeriodBlocks:    120,
			StakeToken:             stakeToken,
			BaseStake:              big.NewInt(1),
			WasmModuleRoot:         wasmModuleRoot,
			Owner:                  parentChainTransactionOpts.From,
			LoserStakeEscrow:       parentChainTransactionOpts.From,
			MinimumAssertionPeriod: big.NewInt(75),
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
			GenesisAssertionState:        genesisExecutionState,
			GenesisInboxCount:            genesisInboxCount,
			AnyTrustFastConfirmer:        common.Address{},
			NumBigStepLevel:              3,
			ChallengeGracePeriodBlocks:   3,
			BufferConfig:                 bufferConfig,
			DataCostEstimate:             big.NewInt(0),
		}

		// Deploy custom OSP for ReferenceDA if enabled
		var customOspAddr common.Address
		if deployConfig.DeployReferenceDAContracts {
			refDAValidatorAddr := parentChainInfo.GetAddress("ReferenceDAProofValidator")
			customOspAddr = deployCustomDAOSP(t, ctx, parentChainReader.Client(), &parentChainTransactionOpts, refDAValidatorAddr)
			t.Logf("Deployed custom OneStepProofEntry at %s", customOspAddr.Hex())
		}

		parentReader := parentChainReader.Client()
		rollupStackConfig := setup.RollupStackConfig{
			UseMockBridge:          false,
			UseMockOneStepProver:   false,
			UseBlobs:               chainSupportsBlobs,
			MinimumAssertionPeriod: 0,
		}

		if deployConfig.DeployReferenceDAContracts {
			rollupStackConfig.CustomDAOsp = customOspAddr
		}

		boldAddresses, err := setup.DeployFullRollupStack(
			ctx,
			parentReader,
			&parentChainTransactionOpts,
			parentChainInfo.GetAddress("Sequencer"),
			cfg,
			rollupStackConfig,
		)
		Require(t, err)
		addresses = &chaininfo.RollupAddresses{
			Bridge:                 boldAddresses.Bridge,
			Inbox:                  boldAddresses.Inbox,
			SequencerInbox:         boldAddresses.SequencerInbox,
			Rollup:                 boldAddresses.Rollup,
			NativeToken:            nativeToken,
			UpgradeExecutor:        boldAddresses.UpgradeExecutor,
			ValidatorUtils:         boldAddresses.ValidatorUtils,
			ValidatorWalletCreator: boldAddresses.ValidatorWalletCreator,
			StakeToken:             stakeToken,
			DeployedAt:             boldAddresses.DeployedAt,
		}
	} else {
		addresses, err = deploy.DeployLegacyOnParentChain(
			ctx,
			parentChainReader,
			&parentChainTransactionOpts,
			[]common.Address{parentChainInfo.GetAddress("Sequencer")},
			parentChainInfo.GetAddress("RollupOwner"),
			0,
			deploy.GenerateLegacyRollupConfig(prodConfirmPeriodBlocks, wasmModuleRoot, parentChainInfo.GetAddress("RollupOwner"), chainConfig, serializedChainConfig, common.Address{}),
			nativeToken,
			maxDataSize,
			chainSupportsBlobs,
		)
	}
	Require(t, err)
	parentChainInfo.SetContract("Bridge", addresses.Bridge)
	parentChainInfo.SetContract("SequencerInbox", addresses.SequencerInbox)
	parentChainInfo.SetContract("Inbox", addresses.Inbox)
	parentChainInfo.SetContract("UpgradeExecutor", addresses.UpgradeExecutor)
	initMessage, err := nitroinit.GetConsensusParsedInitMsg(ctx, true, chainConfig.ChainID, parentChainClient, addresses, chainConfig)
	Require(t, err)

	return addresses, initMessage
}

func PebbleExtraOptionsForTest(t *testing.T, execConfig *gethexec.Config, namespace string) *pebble.ExtraOptions {
	persistentConfig := conf.PersistentConfigDefault
	Require(t, persistentConfig.Pebble.ResolveWithStateScheme(execConfig.Caching.StateScheme))
	return persistentConfig.Pebble.ExtraOptions(namespace)
}

func createNonL1BlockChainWithStackConfig(
	t *testing.T, info *BlockchainTestInfo, dataDir string, chainConfig *params.ChainConfig, arbOSInit *params.ArbOSInit, initMessage *arbostypes.ParsedInitMessage, stackConfig *node.Config, execConfig *gethexec.Config, trieNoAsyncFlush bool, noHistoryIndexDelay bool,
) (*BlockchainTestInfo, *node.Node, ethdb.Database, ethdb.Database, *core.BlockChain) {
	if info == nil {
		info = NewArbTestInfo(t, chainConfig.ChainID)
	}
	if stackConfig == nil {
		stackConfig = testhelpers.CreateStackConfigForTest(dataDir)
	}
	if execConfig == nil {
		execConfig = ExecConfigDefaultTest(t, env.GetTestStateScheme())
	}
	Require(t, execConfig.Validate())

	stack, err := node.New(stackConfig)
	Require(t, err)

	chainData := rawdb.NewMemoryDatabase()
	if stack.Config().DBEngine != dbutil.MemoryDB {
		chainData, err = stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{MetricsNamespace: "l2chaindata/", PebbleExtraOptions: PebbleExtraOptionsForTest(t, execConfig, "l2chaindata")})
		Require(t, err)
	}
	wasmData := rawdb.NewMemoryDatabase()
	if stack.Config().DBEngine != dbutil.MemoryDB {
		wasmData, err = stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", PebbleExtraOptions: PebbleExtraOptionsForTest(t, execConfig, "wasm"), NoFreezer: true})
		Require(t, err)
	}

	executionDB := rawdb.WrapDatabaseWithWasm(chainData, wasmData)
	consensusDB := rawdb.NewMemoryDatabase()
	if stack.Config().DBEngine != dbutil.MemoryDB {
		consensusDB, err = stack.OpenDatabaseWithOptions("arbitrumdata", node.DatabaseOptions{MetricsNamespace: "arbitrumdata/", PebbleExtraOptions: PebbleExtraOptionsForTest(t, execConfig, "arbitrumdata"), NoFreezer: true})
		Require(t, err)
	}

	initReader := statetransfer.NewMemoryInitDataReader(&info.ArbInitData)
	if initMessage == nil {
		serializedChainConfig, err := json.Marshal(chainConfig)
		Require(t, err)
		initMessage = &arbostypes.ParsedInitMessage{
			ChainId:               chainConfig.ChainID,
			InitialL1BaseFee:      arbostypes.DefaultInitialL1BaseFee,
			ChainConfig:           chainConfig,
			SerializedChainConfig: serializedChainConfig,
		}
	}
	coreCacheConfig := gethexec.DefaultCacheConfigWithExtraFor(&execConfig.Caching, trieNoAsyncFlush, noHistoryIndexDelay)
	blockchain, err := gethexec.WriteOrTestBlockChain(executionDB, coreCacheConfig, initReader, chainConfig, arbOSInit, nil, initMessage, &gethexec.ConfigDefault.TxIndexer, 0, execConfig.ExposeMultiGas)
	Require(t, err)

	return info, stack, executionDB, consensusDB, blockchain
}

func ClientForStack(t *testing.T, backend *node.Node, useHTTP bool) *ethclient.Client {
	if useHTTP {
		ethClient, err := ethclient.Dial(backend.HTTPEndpoint())
		if err != nil {
			t.Fatalf("Failed to create client for stack with HTTP: %v", err)
		}
		return ethClient
	}
	return ethclient.NewClient(backend.Attach())
}

// isContextError returns true if the error is a context cancellation or
// deadline exceeded, checking both errors.Is unwrapping and string matching
// for wrapped errors that don't properly chain context sentinel errors.
func isContextError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "context canceled") || strings.Contains(msg, "context deadline exceeded")
}

func StartWatchChanErr(t *testing.T, ctx context.Context, feedErrChan chan error, node *arbnode.Node) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case err := <-feedErrChan:
			// Context errors in the feedErrChan indicate node shutdown:
			// the block validator or another component had its context
			// cancelled while work was in-flight. Suppress these regardless
			// of whether the test context is already done, because the node
			// may be explicitly stopped (e.g. for pruning) before the test
			// context is cancelled.
			if isContextError(err) {
				if ctx.Err() == nil {
					t.Logf("StartWatchChanErr: suppressed context error while test context still active (possible bug): %v", err)
				} else {
					t.Logf("StartWatchChanErr: suppressed context error (likely shutdown): %v", err)
				}
				return
			}
			t.Errorf("error occurred: %v", err)
			if node != nil {
				node.StopAndWait()
			}
		}
	}()
}

// pollUntil calls check every interval until it returns true, ctx is cancelled, or timeout elapses.
// The effective timeout is capped by the context's deadline if one is set.
// On timeout or context cancellation it calls t.Fatalf, so it must be called from the test goroutine.
// The check function should handle errors by logging and returning false, not by calling Fatal/Require.
func pollUntil(t *testing.T, ctx context.Context, timeout time.Duration, interval time.Duration, desc string, check func() bool) {
	t.Helper()
	pollUntilNoError(t, ctx, timeout, interval, desc, func() error {
		if check() {
			return nil
		}
		return errPollAgain
	})
}

// errPollAgain reports "not yet" from a bool check, which has no cause to name.
var errPollAgain = errors.New("condition not met")

// pollUntilNoError is pollUntil for checks that know why they failed: the last
// error goes into the fatal message, so a persistent RPC failure names itself
// instead of surfacing as a bare timeout.
func pollUntilNoError(t *testing.T, ctx context.Context, timeout time.Duration, interval time.Duration, desc string, check func() error) {
	t.Helper()
	timeout = time.Duration(float64(timeout) * getTestTimeoutScale())
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	iterations := 0
	var lastErr error
	for {
		if ctx.Err() != nil {
			t.Fatalf("context cancelled while waiting for %s after %d iterations: %v", desc, iterations, ctx.Err())
		}
		lastErr = check()
		if lastErr == nil {
			return
		}
		iterations++
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(interval)
	}
	if errors.Is(lastErr, errPollAgain) {
		t.Fatalf("timed out waiting for %s after %d iterations", desc, iterations)
	}
	t.Fatalf("timed out waiting for %s after %d iterations, last error: %v", desc, iterations, lastErr)
}

// retryUntilFound retries fn until it succeeds, retrying only errors whose message
// contains retrySubstr (e.g. "not found" or any substring of the expected transient error).
// It fatals on context cancellation, retry exhaustion, or non-matching errors.
// Like pollUntil, it calls t.Fatalf on failure, so it must be called from the test goroutine.
func retryUntilFound(t *testing.T, ctx context.Context, maxRetries int, interval time.Duration, desc string, retrySubstr string, fn func() error) {
	t.Helper()
	// Scale max retries so the total wait budget (maxRetries * interval) respects
	// NITRO_TEST_TIMEOUT_SCALE. We scale retries rather than interval so check
	// frequency stays the same.
	if scale := getTestTimeoutScale(); scale != 1.0 {
		scaled := int(float64(maxRetries) * scale)
		if scaled > maxRetries {
			maxRetries = scaled
		}
	}
	var lastErr error
	for retry := 0; retry < maxRetries; retry++ {
		lastErr = fn()
		if lastErr == nil {
			return
		}
		// Check context before classifying the error: context cancellation
		// during fn() should not be treated as a non-retryable error.
		if ctx.Err() != nil {
			t.Fatalf("%s: context cancelled after %d retries: %v (last error: %v)", desc, retry+1, ctx.Err(), lastErr)
		}
		if !strings.Contains(lastErr.Error(), retrySubstr) {
			t.Fatalf("%s: non-retryable error: %v", desc, lastErr)
		}
		t.Logf("%s retry %d/%d: %v", desc, retry+1, maxRetries, lastErr)
		time.Sleep(interval)
	}
	t.Fatalf("%s: exhausted %d retries: %v", desc, maxRetries, lastErr)
}

// goroutineErrorf reports an error from a background goroutine in a goroutine-safe way.
// It calls t.Errorf (safe from any goroutine, unlike t.Fatal) and cancels the context
// to signal other goroutines to stop. Errors caused by context cancellation are suppressed
// since they are expected consequences of another goroutine failing first.
// Returns true if an error was reported or the context is already cancelled, signaling
// the caller should return.
func goroutineErrorf(t *testing.T, ctx context.Context, cancel context.CancelFunc, err error, format string, args ...interface{}) bool {
	t.Helper()
	if err == nil {
		return false
	}
	if ctx.Err() == nil {
		t.Errorf(format, args...)
	} else {
		t.Logf("[suppressed] "+format, args...)
	}
	cancel()
	return true
}

// waitForFindInboxBatch polls FindInboxBatchContainingMessage until the batch
// containing msgIdx is found, returning the batch number. Any error is treated
// as immediately fatal. Calls t.Fatalf on timeout. The caller-supplied timeout
// is scaled by NITRO_TEST_TIMEOUT_SCALE so loaded CI runners get proportional
// headroom without every call site needing its own bump.
func waitForFindInboxBatch(t *testing.T, node *arbnode.Node, msgIdx arbutil.MessageIndex, timeout, interval time.Duration) uint64 {
	t.Helper()
	timeout = time.Duration(float64(timeout) * getTestTimeoutScale())
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		batchNum, found, err := node.GetParentChainDataSource().FindInboxBatchContainingMessage(msgIdx)
		if err != nil {
			t.Fatalf("FindInboxBatchContainingMessage(%d): %v", msgIdx, err)
		}
		if found {
			return batchNum
		}
		time.Sleep(interval)
	}
	t.Fatalf("timed out after %v waiting for batch containing message %d", timeout, msgIdx)
	return 0 // unreachable
}

// waitForBatchContainingMessage polls until the latest batch's message count
// exceeds msgPos, i.e. the message at index msgPos is included in a batch.
// Zero batches is treated as not-yet-ready; errors from batch queries are
// immediately fatal. Calls t.Fatalf on timeout.
func waitForBatchContainingMessage(t *testing.T, node *arbnode.Node, msgPos arbutil.MessageIndex, timeout, interval time.Duration) {
	t.Helper()
	var lastBatchCount uint64
	var lastMsgCount arbutil.MessageIndex
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		batches, err := node.GetParentChainDataSource().GetBatchCount()
		if err != nil {
			t.Fatalf("GetBatchCount: %v", err)
		}
		lastBatchCount = batches
		if batches > 0 {
			haveMessages, err := node.GetParentChainDataSource().GetBatchMessageCount(batches - 1)
			if err != nil {
				t.Fatalf("GetBatchMessageCount(%d): %v", batches-1, err)
			}
			lastMsgCount = haveMessages
			if haveMessages > msgPos {
				return
			}
		}
		time.Sleep(interval)
	}
	t.Fatalf("timed out after %v waiting for inbox position %d (last state: %d batches, %d messages)", timeout, msgPos, lastBatchCount, lastMsgCount)
}

func CheckEqual[T any](t *testing.T, want T, got T, printables ...interface{}) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		testhelpers.FailImpl(t, "wrong result, want ", want, ", got ", got, printables)
	}
}

func Create2ndNodeWithConfig(
	t *testing.T,
	ctx context.Context,
	first *arbnode.Node,
	firstExec *gethexec.ExecutionNode,
	parentChainClient *ethclient.Client,
	parentChainInfo *BlockchainTestInfo,
	chainInitData *statetransfer.ArbosInitializationInfo,
	nodeConfig *arbnode.Config,
	execConfig *gethexec.Config,
	stackConfig *node.Config,
	valnodeConfig *valnode.Config,
	addresses *chaininfo.RollupAddresses,
	initMessage *arbostypes.ParsedInitMessage,
	useExecutionClientOnly bool,
	blobReader containers.Option[daprovider.BlobReader],
	parentChain *parent.ParentChain,
	noHistoryIndexDelay bool,
	customFatalErrChan chan error,
) (*ethclient.Client, *arbnode.Node, *gethexec.ExecutionNode, func(), ConfigFetcher[arbnode.Config], ConfigFetcher[gethexec.Config]) {
	if nodeConfig == nil {
		nodeConfig = arbnode.ConfigDefaultL1NonSequencerTest()
	}
	if execConfig == nil {
		t.Fatal("should not be nil")
	}
	Require(t, execConfig.Validate())

	feedErrChan := customFatalErrChan
	if feedErrChan == nil {
		feedErrChan = make(chan error, 10)
	}
	if stackConfig == nil {
		stackConfig = testhelpers.CreateStackConfigForTest(t.TempDir())
	}
	chainStack, err := node.New(stackConfig)
	Require(t, err)

	chainData := rawdb.NewMemoryDatabase()
	if chainStack.Config().DBEngine != dbutil.MemoryDB {
		chainData, err = chainStack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{MetricsNamespace: "l2chaindata/", PebbleExtraOptions: PebbleExtraOptionsForTest(t, execConfig, "l2chaindata")})
		Require(t, err)
	}
	wasmData := rawdb.NewMemoryDatabase()
	if chainStack.Config().DBEngine != dbutil.MemoryDB {
		wasmData, err = chainStack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", PebbleExtraOptions: PebbleExtraOptionsForTest(t, execConfig, "wasm"), NoFreezer: true})
		Require(t, err)
	}
	executionDB := rawdb.WrapDatabaseWithWasm(chainData, wasmData)

	consensusDB := rawdb.NewMemoryDatabase()
	if chainStack.Config().DBEngine != dbutil.MemoryDB {
		consensusDB, err = chainStack.OpenDatabaseWithOptions("arbitrumdata", node.DatabaseOptions{MetricsNamespace: "arbitrumdata/", PebbleExtraOptions: PebbleExtraOptionsForTest(t, execConfig, "arbitrumdata"), NoFreezer: true})
		Require(t, err)
	}
	initReader := statetransfer.NewMemoryInitDataReader(chainInitData)

	dataSigner := signature.DataSignerFromPrivateKey(parentChainInfo.GetInfoWithPrivKey("Sequencer").PrivateKey)
	sequencerTxOpts := parentChainInfo.GetDefaultTransactOpts("Sequencer", ctx)
	validatorTxOpts := parentChainInfo.GetDefaultTransactOpts("Validator", ctx)

	chainConfig := firstExec.ArbInterface.BlockChain().Config()

	coreCacheConfig := gethexec.DefaultCacheConfigWithExtraFor(&execConfig.Caching, false, noHistoryIndexDelay)
	var tracer *tracing.Hooks
	if execConfig.VmTrace.TracerName != "" {
		tracer, err = tracers.LiveDirectory.New(execConfig.VmTrace.TracerName, json.RawMessage(execConfig.VmTrace.JSONConfig))
		Require(t, err)
	}
	blockchain, err := gethexec.WriteOrTestBlockChain(executionDB, coreCacheConfig, initReader, chainConfig, nil, tracer, initMessage, &execConfig.TxIndexer, 0, execConfig.ExposeMultiGas)
	Require(t, err)

	AddValNodeIfNeeded(t, ctx, nodeConfig, true, "", valnodeConfig.Wasm.RootPath)

	execConfigFetcher := NewCommonConfigFetcher(execConfig)
	currentExec, err := gethexec.CreateExecutionNode(ctx, chainStack, executionDB, blockchain, execConfigFetcher, gethexec.WithL1Client(containers.Some(parentChainClient)), gethexec.WithParentChain(parentChain), gethexec.WithFatalErrChan(feedErrChan))
	Require(t, err)

	var currentNode *arbnode.Node
	locator, err := server_common.NewMachineLocator(valnodeConfig.Wasm.RootPath)
	Require(t, err)
	consensusConfigFetcher := NewCommonConfigFetcher(nodeConfig)
	if useExecutionClientOnly {
		currentNode, err = arbnode.CreateConsensusNodeConnectedWithSimpleExecutionClient(ctx, chainStack, currentExec, consensusDB, consensusConfigFetcher, blockchain.Config(), parentChainClient, addresses, &validatorTxOpts, &sequencerTxOpts, dataSigner, feedErrChan, blobReader, locator.LatestWasmModuleRoot(), parentChain)
	} else {
		currentNode, err = arbnode.CreateConsensusNode(ctx, chainStack, currentExec, consensusDB, consensusConfigFetcher, blockchain.Config(), parentChainClient, addresses, &validatorTxOpts, &sequencerTxOpts, dataSigner, feedErrChan, blobReader, locator.LatestWasmModuleRoot(), parentChain)
	}

	Require(t, err)

	cleanup, err := execution_consensus.InitAndStartExecutionAndConsensusNodes(ctx, chainStack, currentExec, currentNode)
	if err != nil {
		// With a caller-owned fatalErrChan, surface init failure on the channel instead of failing here.
		if customFatalErrChan != nil {
			select {
			case customFatalErrChan <- err:
			default:
				t.Fatalf("custom fatal channel full, dropping init error: %v", err)
			}
			return nil, currentNode, currentExec, func() {
				if currentNode != nil {
					currentNode.StopAndWait()
				}
				if currentExec != nil {
					currentExec.StopAndWait()
				}
				if err := chainStack.Close(); err != nil {
					t.Logf("failed-init cleanup: stack close error: %v", err)
				}
			}, consensusConfigFetcher, execConfigFetcher
		}
		Require(t, err)
	}
	chainClient := ClientForStack(t, chainStack, clientForStackUseHTTP(stackConfig))

	if customFatalErrChan == nil {
		StartWatchChanErr(t, ctx, feedErrChan, currentNode)
	}

	return chainClient, currentNode, currentExec, cleanup, consensusConfigFetcher, execConfigFetcher
}

func GetBalance(t *testing.T, ctx context.Context, client *ethclient.Client, account common.Address) *big.Int {
	t.Helper()
	balance, err := client.BalanceAt(ctx, account, nil)
	Require(t, err, "could not get balance")
	return balance
}

func authorizeAnyTrustKeyset(
	t *testing.T,
	ctx context.Context,
	anyTrustSignerKey *blsSignatures.PublicKey,
	l1info info,
	l1client *ethclient.Client,
) {
	if anyTrustSignerKey == nil {
		return
	}
	keyset := &anytrustutil.DataAvailabilityKeyset{
		AssumedHonest: 1,
		PubKeys:       []blsSignatures.PublicKey{*anyTrustSignerKey},
	}
	wr := bytes.NewBuffer([]byte{})
	err := keyset.Serialize(wr)
	Require(t, err, "unable to serialize AnyTrust keyset")
	keysetBytes := wr.Bytes()

	sequencerInboxABI, err := abi.JSON(strings.NewReader(bridgegen.SequencerInboxABI))
	Require(t, err, "unable to parse sequencer inbox ABI")
	setKeysetCalldata, err := sequencerInboxABI.Pack("setValidKeyset", keysetBytes)
	Require(t, err, "unable to generate calldata")

	upgradeExecutor, err := upgrade_executorgen.NewUpgradeExecutor(l1info.Accounts["UpgradeExecutor"].Address, l1client)
	Require(t, err, "unable to bind upgrade executor")

	trOps := l1info.GetDefaultTransactOpts("RollupOwner", ctx)
	tx, err := upgradeExecutor.ExecuteCall(&trOps, l1info.Accounts["SequencerInbox"].Address, setKeysetCalldata)
	Require(t, err, "unable to set valid keyset")

	receipt, err := EnsureTxSucceeded(ctx, l1client, tx)
	Require(t, err, "unable to ensure transaction success for setting valid keyset")

	// Wait for the keyset event to be queryable via eth_getLogs
	// This prevents race conditions where batch posting happens before L1 indexing completes
	keysetHash := tree.Hash(keysetBytes)
	seqInbox, err := bridgegen.NewSequencerInbox(l1info.Accounts["SequencerInbox"].Address, l1client)
	Require(t, err, "unable to bind sequencer inbox")

	blockNum := receipt.BlockNumber.Uint64()
	maxRetries := 10
	for i := 0; i < maxRetries; i++ {
		filterOpts := &bind.FilterOpts{
			Start:   blockNum,
			End:     &blockNum,
			Context: ctx,
		}
		iter, err := seqInbox.FilterSetValidKeyset(filterOpts, [][32]byte{keysetHash})
		if err == nil {
			// Successfully queried logs, keyset is now fetchable
			iter.Close()
			break
		}
		if i == maxRetries-1 {
			Require(t, err, "unable to query keyset logs after retries")
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func setupConfigWithAnyTrust(
	t *testing.T, ctx context.Context, daModeString string,
) (*params.ChainConfig, *arbnode.Config, *anytrust.LifecycleManager, string, *blsSignatures.PublicKey) {
	l1NodeConfigA := arbnode.ConfigDefaultL1Test()
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	var dbPath string
	var err error

	enableFileStorage, enableAnyTrust := false, true
	switch daModeString {
	case "files":
		enableFileStorage = true
		chainConfig = chaininfo.ArbitrumDevTestAnyTrustChainConfig()
	case "onchain":
		enableAnyTrust = false
	case "referenceda":
		// For referenceda, we use the standard dev chain config (not AnyTrust)
		// chainConfig already initialized to ArbitrumDevTestChainConfig() above
		enableAnyTrust = false // We'll use external referenceda provider instead of AnyTrust
	default:
		Fatal(t, "unknown storage type")
	}
	dbPath = t.TempDir()
	anyTrustSignerKey, _, err := anytrust.GenerateAndStoreKeys(dbPath)
	Require(t, err)

	anyTrustConfig := anytrust.DefaultConfig
	anyTrustConfig.Enable = enableAnyTrust
	anyTrustConfig.Key.KeyDir = dbPath
	anyTrustConfig.LocalFileStorage.Enable = enableFileStorage
	anyTrustConfig.LocalFileStorage.DataDir = dbPath
	anyTrustConfig.LocalFileStorage.MaxRetention = time.Hour * 24 * 30
	anyTrustConfig.PanicOnError = true
	anyTrustConfig.DisableSignatureChecking = true

	l1NodeConfigA.DA.AnyTrust = anytrust.DefaultConfig
	var lifecycleManager *anytrust.LifecycleManager
	var daReader anytrustutil.Reader
	var daWriter anytrustutil.Writer
	var daHealthChecker anytrust.ServiceHealthChecker
	var signatureVerifier *anytrust.SignatureVerifier
	if daModeString != "onchain" && daModeString != "referenceda" {
		daReader, daWriter, signatureVerifier, daHealthChecker, lifecycleManager, err = anytrust.CreateDAComponentsForAnyTrustServer(ctx, &anyTrustConfig, nil, nil)

		Require(t, err)
		rpcLis, err := net.Listen("tcp", "localhost:0")
		Require(t, err)
		restLis, err := net.Listen("tcp", "localhost:0")
		Require(t, err)
		_, err = anytrust.StartRPCServerOnListener(ctx, rpcLis, genericconf.HTTPServerTimeoutConfigDefault, genericconf.HTTPServerBodyLimitDefault, daReader, daWriter, daHealthChecker, signatureVerifier)
		Require(t, err)
		_, err = anytrust.NewRestfulServerOnListener(restLis, genericconf.HTTPServerTimeoutConfigDefault, daReader, daHealthChecker)
		Require(t, err)

		beConfigA := anytrust.BackendConfig{
			URL:    "http://" + rpcLis.Addr().String(),
			Pubkey: blsPubToBase64(anyTrustSignerKey),
		}
		l1NodeConfigA.DA.AnyTrust.RPCAggregator = aggConfigForBackend(beConfigA)
		l1NodeConfigA.DA.AnyTrust.Enable = true
		l1NodeConfigA.DA.AnyTrust.RestAggregator = anytrust.DefaultRestfulClientAggregatorConfig
		l1NodeConfigA.DA.AnyTrust.RestAggregator.Enable = true
		l1NodeConfigA.DA.AnyTrust.RestAggregator.Urls = []string{"http://" + restLis.Addr().String()}
	} else if daModeString == "referenceda" {
		// For referenceda mode, we'll use external provider
		// The URL will be configured after the validator contract is deployed and server is created
		l1NodeConfigA.DA.ExternalProvider.Enable = true
		l1NodeConfigA.DA.AnyTrust.Enable = false
	}

	return chainConfig, l1NodeConfigA, lifecycleManager, dbPath, anyTrustSignerKey
}

// controllableWriter wraps a DA writer and can be controlled to return specific errors
type controllableWriter struct {
	mu              sync.RWMutex
	writer          daprovider.Writer
	shouldFallback  bool
	customError     error
	overrideMaxSize int // 0 means use underlying writer's max size; if set, Store returns ErrMessageTooLarge for messages exceeding this size
}

func (w *controllableWriter) SetShouldFallback(val bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.shouldFallback = val
}

func (w *controllableWriter) SetCustomError(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.customError = err
}

func (w *controllableWriter) SetMaxMessageSize(size int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.overrideMaxSize = size
}

func (w *controllableWriter) Store(msg []byte, timeout uint64) containers.PromiseInterface[[]byte] {
	w.mu.RLock()
	shouldFallback := w.shouldFallback
	customError := w.customError
	overrideMaxSize := w.overrideMaxSize
	w.mu.RUnlock()

	log.Info("controllableWriter.Store called", "msgLen", len(msg), "timeout", timeout, "shouldFallback", shouldFallback, "overrideMaxSize", overrideMaxSize)

	// Check for custom error first
	if customError != nil {
		log.Info("controllableWriter returning custom error", "error", customError)
		return containers.NewReadyPromise[[]byte](nil, customError)
	}

	// Check if message exceeds overrideMaxSize (simulates DA provider size limit)
	if overrideMaxSize > 0 && len(msg) > overrideMaxSize {
		log.Warn("controllableWriter returning ErrMessageTooLarge", "msgLen", len(msg), "maxSize", overrideMaxSize)
		return containers.NewReadyPromise[[]byte](nil, daprovider.ErrMessageTooLarge)
	}

	// Check for fallback signal
	if shouldFallback {
		log.Warn("controllableWriter returning ErrFallbackRequested")
		return containers.NewReadyPromise[[]byte](nil, daprovider.ErrFallbackRequested)
	}

	// Normal operation
	log.Info("controllableWriter delegating to underlying writer")
	return w.writer.Store(msg, timeout)
}

func (w *controllableWriter) GetMaxMessageSize() containers.PromiseInterface[int] {
	w.mu.RLock()
	overrideSize := w.overrideMaxSize
	w.mu.RUnlock()

	if overrideSize > 0 {
		log.Info("controllableWriter returning override max message size", "size", overrideSize)
		return containers.NewReadyPromise(overrideSize, nil)
	}
	return w.writer.GetMaxMessageSize()
}

// createReferenceDAProviderServer creates and starts a basic ReferenceDA provider server.
// This is a convenience wrapper around createReferenceDAProviderServerWithControl
// for tests that don't need runtime control of error injection.
func createReferenceDAProviderServer(t *testing.T, ctx context.Context, l1Client *ethclient.Client, validatorAddr common.Address, dataSigner signature.DataSignerFunc, port int) (*http.Server, string) {
	server, url, _ := createReferenceDAProviderServerWithControl(t, ctx, l1Client, validatorAddr, dataSigner, port, referenceda.DefaultConfig.MaxBatchSize)
	return server, url
}

// createReferenceDAProviderServerWithControl creates a ReferenceDA provider server with controllable error injection.
// Returns: server, URL, and controllableWriter for direct manipulation in tests.
func createReferenceDAProviderServerWithControl(t *testing.T, ctx context.Context, l1Client *ethclient.Client, validatorAddr common.Address, dataSigner signature.DataSignerFunc, port int, maxMessageSize int) (*http.Server, string, *controllableWriter) {
	// Create ReferenceDA components
	storage := referenceda.GetInMemoryStorage()
	reader := referenceda.NewReader(storage, l1Client, validatorAddr)
	writer := referenceda.NewWriter(dataSigner, maxMessageSize)
	validator := referenceda.NewValidator(l1Client, validatorAddr)

	// Create controllable wrapper
	wrappedWriter := &controllableWriter{
		writer: writer,
	}

	// Create server config
	serverConfig := &dapserver.ServerConfig{
		Addr:               "127.0.0.1",
		Port:               uint64(port), // #nosec G115
		JWTSecret:          "",
		EnableDAWriter:     true,
		ServerTimeouts:     dapserver.DefaultServerConfig.ServerTimeouts,
		RPCServerBodyLimit: dapserver.DefaultServerConfig.RPCServerBodyLimit,
	}

	// Create the provider server
	headerBytes := []byte{daprovider.DACertificateMessageHeaderFlag}
	server, err := dapserver.NewServerWithDAPProvider(ctx, serverConfig, reader, wrappedWriter, validator, headerBytes, data_streaming.PayloadCommitmentVerifier())
	Require(t, err)

	t.Logf("Started controllable ReferenceDA provider server at %s", server.Addr)

	// Return server, URL, and controllable writer for direct manipulation
	return server, server.Addr, wrappedWriter
}

func getDeadlineTimeout(t *testing.T, defaultTimeout time.Duration) time.Duration {
	testDeadLine, deadlineExist := t.Deadline()
	var timeout time.Duration
	if deadlineExist {
		timeout = time.Until(testDeadLine) - (time.Second * 10)
		if timeout > time.Second*10 {
			timeout = timeout - (time.Second * 10)
		}
	} else {
		timeout = defaultTimeout
	}

	return timeout
}

func deployBigMap(t *testing.T, ctx context.Context, auth bind.TransactOpts, client *ethclient.Client,
) (common.Address, *localgen.BigMap) {
	addr, tx, bigMap, err := localgen.DeployBigMap(&auth, client)
	Require(t, err, "could not deploy BigMap.sol contract")
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)
	return addr, bigMap
}

func deploySimple(
	t *testing.T, ctx context.Context, auth bind.TransactOpts, client *ethclient.Client,
) (common.Address, *localgen.Simple) {
	addr, tx, simple, err := localgen.DeploySimple(&auth, client)
	Require(t, err, "could not deploy Simple.sol contract")
	_, err = EnsureTxSucceeded(ctx, client, tx)
	Require(t, err)
	return addr, simple
}

func deployContractInitCode(code []byte, revert bool) []byte {
	// a small prelude to return the given contract code
	last_opcode := vm.RETURN
	if revert {
		last_opcode = vm.REVERT
	}
	deploy := []byte{byte(vm.PUSH32)}
	deploy = append(deploy, math.U256Bytes(big.NewInt(int64(len(code))))...)
	deploy = append(deploy, byte(vm.DUP1))
	deploy = append(deploy, byte(vm.PUSH1))
	deploy = append(deploy, 42) // the prelude length
	deploy = append(deploy, byte(vm.PUSH1))
	deploy = append(deploy, 0)
	deploy = append(deploy, byte(vm.CODECOPY))
	deploy = append(deploy, byte(vm.PUSH1))
	deploy = append(deploy, 0)
	deploy = append(deploy, byte(last_opcode))
	deploy = append(deploy, code...)
	return deploy
}

func deployContract(
	t *testing.T, ctx context.Context, auth bind.TransactOpts, client *ethclient.Client, code []byte,
) common.Address {
	address, err := deployContractForwardError(t, ctx, auth, client, code)
	Require(t, err)
	return address
}

// deployContractForwardError never reads auth.GasLimit; it always uses its own padded estimate.
// Honoring a caller's value would cap the deploy at that constant -- the 32M most callers set is
// under the ~41.5M an L2-only multicall deploy needs at the default 50 gwei parent chain price.
func deployContractForwardError(
	t *testing.T, ctx context.Context, auth bind.TransactOpts, client *ethclient.Client, code []byte,
) (common.Address, error) {
	deploy := deployContractInitCode(code, false)
	basefee := arbmath.BigMulByFrac(GetBaseFee(t, client, ctx), 6, 5) // current*1.2
	nonce, err := client.NonceAt(ctx, auth.From, nil)
	if err != nil {
		return common.Address{}, err
	}
	gas, err := client.EstimateGas(ctx, ethereum.CallMsg{
		From:      auth.From,
		GasPrice:  basefee,
		GasTipCap: auth.GasTipCap,
		Value:     big.NewInt(0),
		Data:      deploy,
	})
	if err != nil {
		return common.Address{}, err
	}
	// Batch posting reports sequenced before the deploy executes raise the L1 calldata
	// price by more than the estimate's own padding covers.
	gas += gas / 5
	tx := types.NewContractCreation(nonce, big.NewInt(0), gas, basefee, deploy)
	tx, err = auth.Signer(auth.From, tx)
	if err != nil {
		return common.Address{}, err
	}
	if err := client.SendTransaction(ctx, tx); err != nil {
		return common.Address{}, err
	}
	_, err = EnsureTxSucceeded(ctx, client, tx)
	if err != nil {
		return common.Address{}, err
	}
	return crypto.CreateAddress(auth.From, nonce), nil
}

func sendContractCall(
	t *testing.T, ctx context.Context, to common.Address, client *ethclient.Client, data []byte,
) []byte {
	t.Helper()
	msg := ethereum.CallMsg{
		To:    &to,
		Value: big.NewInt(0),
		Data:  data,
	}
	res, err := client.CallContract(ctx, msg, nil)
	Require(t, err)
	return res
}

func doUntil(t *testing.T, delay time.Duration, max int, lambda func() bool) {
	t.Helper()
	for i := 0; i < max; i++ {
		if lambda() {
			return
		}
		time.Sleep(delay)
	}
	Fatal(t, "failed to complete after ", delay*time.Duration(max))
}

func initDefaultTestLog() {
	flag.Parse()
	if *testflag.LogLevelFlag != "" {
		logLevel, err := strconv.ParseInt(*testflag.LogLevelFlag, 10, 32)
		if err != nil || logLevel > int64(log.LevelCrit) {
			log.Warn("-test_loglevel exists but out of bound, ignoring", "logLevel", *testflag.LogLevelFlag, "max", log.LvlTrace)
		}
		glogger := log.NewGlogHandler(
			log.NewTerminalHandler(io.Writer(os.Stderr), false))
		glogger.Verbosity(slog.Level(logLevel))
		log.SetDefault(log.NewLogger(glogger))
	}
}

func TestMain(m *testing.M) {
	initDefaultTestLog()
	testhelpers.StartHangDump()
	initTestCollection()
	code := m.Run()
	os.Exit(code)
}

func logParser[T any](t *testing.T, source string, name string) func(*types.Log) *T {
	parser := arbosutil.NewLogParser[T](source, name)
	return func(log *types.Log) *T {
		t.Helper()
		event, err := parser(log)
		Require(t, err, "failed to parse log")
		return event
	}
}

// recordBlock writes a json file with all of the data needed to validate a block.
//
// This can be used as an input to the arbitrator prover to validate a block.
func recordBlock(t *testing.T, block uint64, builder *NodeBuilder, targets ...rawdb.WasmTarget) {
	t.Helper()
	if !*testflag.RecordBlockInputsEnable {
		return
	}
	ctx := builder.ctx
	inboxPos := arbutil.MessageIndex(block)
	waitForBatchContainingMessage(t, builder.L2.ConsensusNode, inboxPos, 60*time.Second, 250*time.Millisecond)
	var options []inputs.WriterOption
	options = append(options, inputs.WithTimestampDirEnabled(*testflag.RecordBlockInputsWithTimestampDirEnabled))
	options = append(options, inputs.WithBlockIdInFileNameEnabled(*testflag.RecordBlockInputsWithBlockIdInFileNameEnabled))
	if *testflag.RecordBlockInputsWithBaseDir != "" {
		options = append(options, inputs.WithBaseDir(*testflag.RecordBlockInputsWithBaseDir))
	}
	if *testflag.RecordBlockInputsWithSlug != "" {
		options = append(options, inputs.WithSlug(*testflag.RecordBlockInputsWithSlug))
	} else {
		options = append(options, inputs.WithSlug(t.Name()))
	}
	validationInputsWriter, err := inputs.NewWriter(options...)
	Require(t, err)
	inputJson, err := builder.L2.ConsensusNode.StatelessBlockValidator.ValidationInputsAt(ctx, inboxPos, targets...)
	if err != nil {
		Fatal(t, "failed to get validation inputs", block, err)
	}
	if err := validationInputsWriter.Write(&inputJson); err != nil {
		Fatal(t, "failed to write validation inputs", block, err)
	}
}

func populateMachineDir(t *testing.T, cr *github.ConsensusRelease) string {
	assets, err := cr.RequiredAssets()
	Require(t, err)
	baseDir := t.TempDir()
	machineDir := baseDir + "/machines"
	err = os.Mkdir(machineDir, 0755)
	Require(t, err)
	latestDir := machineDir + "/latest"
	err = os.Mkdir(latestDir, 0755)
	Require(t, err)
	mrFile, err := os.Create(machineDir + "/latest/module-root.txt")
	Require(t, err)
	_, err = mrFile.WriteString(cr.WavmModuleRoot)
	Require(t, err)
	for name, assetURL := range assets {
		downloadFile(t, assetURL, latestDir+"/"+name)
	}
	return machineDir
}

func downloadFile(t *testing.T, source url.URL, path string) {
	resp, err := http.Get(source.String())
	Require(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		Fatal(t, "failed to download", source.String(), resp.Status)
	}
	file, err := os.Create(path)
	Require(t, err)
	defer file.Close()
	_, err = io.Copy(file, resp.Body)
	Require(t, err)
}
func sequenceTransactions(
	t *testing.T,
	builder *NodeBuilder,
	header *arbostypes.L1IncomingMessageHeader,
	hooks *gethexec.FullSequencingHooks,
) (*types.Block, []gethexec.TxResult) {
	sequencedMsg, block, err := builder.L2.ExecNode.ExecEngine.SequenceTransactions(header, hooks)
	Require(t, err)
	if sequencedMsg == nil {
		Fatal(t, "sequencedMsg is nil")
	}
	err = builder.L2.ConsensusNode.TxStreamer.WriteSequencedMsg(sequencedMsg)
	Require(t, err)
	err = builder.L2.ExecNode.AppendLastSequencedBlock()
	Require(t, err)
	return block, hooks.SequencedTxes()
}

// sequenceTransactionsInTheSameBlock sequences all the given transactions into a
// single block, using the sequencer's real pre/post tx filters and bypassing the
// txQueue. It returns the produced block and the per-transaction results.
func sequenceTransactionsInTheSameBlock(
	t *testing.T,
	builder *NodeBuilder,
	txes types.Transactions,
) (*types.Block, []gethexec.TxResult) {
	sequencer := builder.L2.ExecNode.Sequencer
	sequencer.Pause()
	defer sequencer.Activate()
	header, hooks := sequencer.MakeSameBlockSequencingHooksAndHeaderForTest(t, txes)
	block, sequencedTxes := sequenceTransactions(t, builder, header, hooks)
	sequencer.DispatchPendingFilteredTxReportsForTest(t)
	return block, sequencedTxes
}

func waitForTCP(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			err := conn.Close()
			if err != nil {
				t.Logf("warning: failed to close connection: %v", err)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	Fatal(t, "timed out waiting for TCP", addr)
}

// Used only by challengetest-tagged files; the linter doesn't see those callers in default builds.
//
//nolint:unused
func keepChainMoving(t *testing.T, delay time.Duration, ctx context.Context, l1Info *BlockchainTestInfo, client *ethclient.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
			time.Sleep(delay)
			if ctx.Err() != nil {
				return
			}
			to := l1Info.GetAddress("Faucet")
			tx := l1Info.PrepareTxTo("Faucet", &to, l1Info.TransferGas, common.Big0, nil)
			if err := client.SendTransaction(ctx, tx); err != nil {
				if ctx.Err() != nil {
					return
				}
				t.Log("Error sending tx:", err)
				continue
			}
			if _, err := EnsureTxSucceeded(ctx, client, tx); err != nil {
				if ctx.Err() != nil {
					return
				}
				t.Log("Error ensuring tx succeeded:", err)
				continue
			}
		}
	}
}

func writeTxToBatch(writer io.Writer, tx *types.Transaction) error {
	txData, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	var segment []byte
	segment = append(segment, arbstate.BatchSegmentKindL2Message)
	segment = append(segment, arbos.L2MessageKind_SignedTx)
	segment = append(segment, txData...)
	err = rlp.Encode(writer, segment)
	return err
}

func confirmLatestBlock(ctx context.Context, t *testing.T, l1Info *BlockchainTestInfo, backend *ethclient.Client) {
	t.Helper()
	// With the test L1's on-demand block production, the finalized block is
	// considered to be the nearest multiple of 32 less than or equal to the
	// block number.
	for i := 0; i < 32; i++ {
		SendWaitTestTransactions(t, ctx, backend, []*types.Transaction{
			l1Info.PrepareTx("Faucet", "Faucet", 30000, big.NewInt(1e12), nil),
		})
	}
}
