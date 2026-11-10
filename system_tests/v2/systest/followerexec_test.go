// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/statetransfer"
	arbtest "github.com/offchainlabs/nitro/system_tests"
)

func TestFollowerExecEligibility(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(*builder)
		wantReason string
	}{
		{"L2-only", func(b *builder) {}, ""},
		{"with L1", func(b *builder) { WithL1()(b) }, ""},
		{"multi-node", func(b *builder) { WithL1()(b); WithFollower()(b) }, ""},
		{"follower validating on request", func(b *builder) { WithFollower(ValidatesOnRequest())(b) }, "a follower role arb-reth can't serve runs in-process"},
		{"late follower", func(b *builder) { WithL1()(b); WithFollower(StartsLater())(b) }, "a follower role arb-reth can't serve runs in-process"},
		{"follower expecting a fatal", func(b *builder) { WithL1()(b); WithFollower(ExpectsFatal())(b) }, "a follower role arb-reth can't serve runs in-process"},
		{"follower without a parent chain", func(b *builder) { WithFollower()(b) }, ""},
		{"staking follower", func(b *builder) { WithFollower(Stakes())(b) }, "a follower role arb-reth can't serve runs in-process"},
		{"staking sequencer", func(b *builder) { WithSequencer(Stakes())(b) }, ""},
		{"arbos pin", func(b *builder) { WithL1()(b); WithArbOS(params.ArbosVersion_40)(b) }, ""},
		{"arbos floor", func(b *builder) { WithL1()(b); MinArbOS(params.ArbosVersion_40)(b) }, ""},
		{"arbos ceiling", func(b *builder) { WithL1()(b); MaxArbOS(params.ArbosVersion_40)(b) }, ""},
		{"arbos matrix", func(b *builder) { WithL1()(b); MatrixArbOS(params.ArbosVersion_30, params.ArbosVersion_40)(b) }, ""},
		{"arbos init", func(b *builder) { WithL1()(b); WithArbOSInit(params.ArbOSInit{})(b) }, ""},
		{"init data override", func(b *builder) {
			WithL1()(b)
			WithInitDataOverride(func(*statetransfer.ArbosInitializationInfo) {})(b)
		}, ""},
		{"genesis account", func(b *builder) { WithL1()(b); WithGenesisAccount("Sender", big.NewInt(1))(b) }, ""},
		{"chain config override", func(b *builder) { WithL1()(b); WithChainConfigOverride(func(*params.ChainConfig) {})(b) }, ""},
		{"configured follower", func(b *builder) {
			WithL1()(b)
			WithFollower(Config(func(*NodeConfig, *Env) {}))(b)
		}, ""},
		{"sequencing follower", func(b *builder) { WithL1()(b); WithFollower(Sequences())(b) }, "a follower role arb-reth can't serve runs in-process"},
		{"parent-chain-only follower", func(b *builder) { WithFollower(ParentChainOnly())(b) }, ""},
		{"execution-client-only follower", func(b *builder) { WithL1()(b); WithFollower(ExecutionClientOnly())(b) }, ""},
		{"filtering follower", func(b *builder) { WithL1()(b); WithFollower(AddressFilter())(b) }, "a follower role arb-reth can't serve runs in-process"},
		{"two followers", func(b *builder) { WithL1()(b); WithFollower()(b); WithFollower()(b) }, "extra followers run in-process"},
		{"sequencer coordinator", func(b *builder) { WithL1()(b); WithSeqCoordinator(NewRedis())(b) }, "the scenario needs an in-process follower"},
		{"without external follower", func(b *builder) { WithL1()(b); WithFollower()(b); WithoutExternalFollower()(b) }, "the scenario needs an in-process follower"},
		{"L3", func(b *builder) { WithL1()(b); WithL3()(b) }, ""},
		{"onchain DA", func(b *builder) { WithDA(DAOnchain)(b) }, ""},
		{"AnyTrust", func(b *builder) { WithDA(DAAnyTrust)(b) }, ""},
		{"DA matrix", func(b *builder) { MatrixDA(DAOnchain, DAAnyTrust)(b) }, ""},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			c.setup(b)
			if reason := b.followerExecEligible(); reason != c.wantReason {
				t.Fatalf("reason = %q, want %q", reason, c.wantReason)
			}
		})
	}
}

func TestApplyFollowerExec(t *testing.T) {
	t.Run("no params value is a no-op", func(t *testing.T) {
		b := newBuilder()
		applyFollowerExec(b, scheduleParams{})
		if b.followerExec != "" || len(b.harnessChecks()) != 0 || b.topology() != TopologyL2Only {
			t.Fatalf("builder mutated without params value: %+v", b)
		}
	})
	t.Run("upgrades eligible topologies", func(t *testing.T) {
		for name, c := range map[string]struct {
			setup      func(*builder)
			wantWeight weight
		}{
			"L2Only":    {func(b *builder) {}, weightMedium},
			"L1L2":      {func(b *builder) { WithL1()(b) }, weightHeavy},
			"MultiNode": {func(b *builder) { WithL1()(b); WithFollower()(b) }, weightHeavy},
		} {
			t.Run(name, func(t *testing.T) {
				b := newBuilder()
				c.setup(b)
				applyFollowerExec(b, scheduleParams{FollowerExec: "arb-reth"})
				if got := b.freeze("").FollowerExec; got != "arb-reth" {
					t.Fatalf("Spec.FollowerExec = %q, want arb-reth", got)
				}
				if b.topology() != TopologyMultiNode {
					t.Fatalf("topology = %v, want TopologyMultiNode", b.topology())
				}
				if checks := b.harnessChecks(); len(checks) != 1 {
					t.Fatalf("harnessChecks = %d, want 1 (waitFollowersSynced)", len(checks))
				}
				if got := b.weight(); got != c.wantWeight {
					t.Fatalf("weight = %d, want %d", got, c.wantWeight)
				}
			})
		}
	})
	t.Run("ineligible test runs unchanged", func(t *testing.T) {
		b := newBuilder()
		WithFollower(Stakes())(b)
		checks := len(b.harnessChecks())
		applyFollowerExec(b, scheduleParams{FollowerExec: "arb-reth"})
		if b.followerExec != "" || len(b.harnessChecks()) != checks || len(b.followers) != 1 {
			t.Fatalf("ineligible builder mutated: %+v", b)
		}
	})
}

func TestSpawnFollowerExecFailsWhenTheBinaryExits(t *testing.T) {
	binPath, err := exec.LookPath("false")
	if err != nil {
		t.Skipf("no false binary: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err = spawnFollowerExec(t, ctx, binPath, []byte("{}"))
	if err == nil || !strings.Contains(err.Error(), "exited before answering eth_chainId") {
		t.Fatalf("spawnFollowerExec error = %v, want an early-exit error", err)
	}
}

func TestFollowerCallAllowed(t *testing.T) {
	tests := []struct {
		name    string
		method  string
		args    []any
		wantErr string
	}{
		{"latest read", "eth_getBlockByNumber", []any{"latest", false}, ""},
		{"numbered read", "eth_getBalance", []any{"0xabc", "0x1"}, ""},
		{"send raw tx", "eth_sendRawTransaction", []any{"0xdead"}, "read-only"},
		{"send raw tx sync", "eth_sendRawTransactionSync", []any{"0xdead", nil}, "read-only"},
		{"send raw tx conditional", "eth_sendRawTransactionConditional", []any{"0xdead", map[string]any{}}, "read-only"},
		{"safe tag", "eth_getBlockByNumber", []any{"safe", false}, "unreliable"},
		{"finalized tag", "eth_getBalance", []any{"0xabc", "finalized"}, "unreliable"},
		{"numbered log filter", "eth_getLogs", []any{map[string]any{"fromBlock": "0x0", "toBlock": "latest"}}, ""},
		{"finalized log filter", "eth_getLogs", []any{map[string]any{"fromBlock": "finalized", "toBlock": "latest"}}, "unreliable"},
		{"safe block receipts", "eth_getBlockReceipts", []any{rpc.BlockNumberOrHashWithNumber(rpc.SafeBlockNumber)}, "unreliable"},
		{"numbered block receipts", "eth_getBlockReceipts", []any{rpc.BlockNumberOrHashWithNumber(1)}, ""},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			err := followerCallAllowed(c.method, c.args)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("want allowed, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
		})
	}
}

func TestFollowerExecChainSpec(t *testing.T) {
	chainConfig := chaininfo.ArbitrumDevTestChainConfig()
	serialized, err := json.Marshal(chainConfig)
	if err != nil {
		t.Fatal(err)
	}
	initMsg := &arbostypes.ParsedInitMessage{
		ChainId:               chainConfig.ChainID,
		InitialL1BaseFee:      arbostypes.DefaultInitialL1BaseFee,
		ChainConfig:           chainConfig,
		SerializedChainConfig: serialized,
	}
	contract := common.HexToAddress("0xc0de")
	tests := []struct {
		name      string
		initData  func(*arbtest.BlockchainTestInfo)
		arbOSInit *params.ArbOSInit
	}{
		{name: "harness default"},
		{name: "genesis account", initData: func(info *arbtest.BlockchainTestInfo) {
			info.GenerateGenesisAccount("Sender", big.NewInt(1e18))
		}},
		{name: "contract with storage", initData: func(info *arbtest.BlockchainTestInfo) {
			info.ArbInitData.Accounts = append(info.ArbInitData.Accounts, statetransfer.AccountInitializationInfo{
				Addr:       contract,
				EthBalance: big.NewInt(1),
				ContractInfo: &statetransfer.AccountInitContractInfo{
					Code:            []byte{0x60, 0x00, 0x60, 0x00, 0xf3},
					ContractStorage: map[common.Hash]common.Hash{common.HexToHash("0x1"): common.HexToHash("0x2")},
				},
			})
		}},
		{name: "address table", initData: func(info *arbtest.BlockchainTestInfo) {
			info.ArbInitData.AddressTableContents = []common.Address{common.HexToAddress("0x10000"), common.HexToAddress("0x10001")}
		}},
		{name: "chain owner", initData: func(info *arbtest.BlockchainTestInfo) {
			info.ArbInitData.ChainOwner = common.HexToAddress("0x0c")
		}},
		{name: "transaction filtering", arbOSInit: &params.ArbOSInit{TransactionFilteringEnabled: true}},
		{name: "native token management", arbOSInit: &params.ArbOSInit{NativeTokenSupplyManagementEnabled: true}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			info := arbtest.NewArbTestInfo(t, chainConfig.ChainID)
			if c.initData != nil {
				c.initData(info)
			}
			chainSpec, err := followerExecChainSpec(initMsg, &info.ArbInitData, c.arbOSInit)
			if err != nil {
				t.Fatal(err)
			}
			var chainInfo struct {
				ChainConfig *params.ChainConfig `json:"chain-config"`
				Genesis     json.RawMessage     `json:"genesis"`
			}
			if err := json.Unmarshal(chainSpec, &chainInfo); err != nil {
				t.Fatal(err)
			}
			if chainInfo.ChainConfig == nil || chainInfo.ChainConfig.ChainID.Cmp(chainConfig.ChainID) != 0 {
				t.Fatalf("chain-info has wrong chain config: %+v", chainInfo.ChainConfig)
			}
			var gen core.Genesis
			if err := json.Unmarshal(chainInfo.Genesis, &gen); err != nil {
				t.Fatal(err)
			}
			if gen.Config != nil || gen.SerializedChainConfig == "" || gen.ArbOSInit == nil {
				t.Fatalf("invalid embedded Nitro genesis: %+v", gen)
			}
			wantInit := params.ArbOSInit{}
			if c.arbOSInit != nil {
				wantInit = *c.arbOSInit
			}
			if gen.ArbOSInit.NativeTokenSupplyManagementEnabled != wantInit.NativeTokenSupplyManagementEnabled ||
				gen.ArbOSInit.TransactionFilteringEnabled != wantInit.TransactionFilteringEnabled ||
				gen.ArbOSInit.InitialL1BaseFee.Cmp(initMsg.InitialL1BaseFee) != 0 {
				t.Fatalf("genesis ArbOS init %+v, want %+v with the init message's L1 base fee", gen.ArbOSInit, wantInit)
			}
			gen.Config = chainInfo.ChainConfig

			initReader := statetransfer.NewMemoryInitDataReader(&info.ArbInitData)
			want, err := arbosState.InitializeArbosInDatabase(rawdb.NewMemoryDatabase(), core.DefaultConfig().WithStateScheme(rawdb.HashScheme), initReader, chainConfig, c.arbOSInit, initMsg, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := gen.ToBlock().Root(); got != want {
				t.Fatalf("chain spec state root %s, harness genesis root %s", got, want)
			}
		})
	}
}

type stubProofAPI struct {
	genesisRoot common.Hash
	proof       []string
}

func (s *stubProofAPI) GetBlockByNumber(number rpc.BlockNumber, full bool) *types.Header {
	return &types.Header{Root: s.genesisRoot, Number: big.NewInt(0), Difficulty: big.NewInt(1)}
}

func (s *stubProofAPI) GetProof(addr common.Address, keys []string, block rpc.BlockNumberOrHash) map[string]any {
	return map[string]any{"address": addr, "accountProof": s.proof, "balance": "0x0", "nonce": "0x0"}
}

func TestCheckTrieRootIsGenesis(t *testing.T) {
	rootNode := []byte{0xc2, 0x80, 0x80}
	tests := []struct {
		name        string
		genesisRoot common.Hash
		proof       []string
		wantErr     string
		leftState   bool
	}{
		{"root matches genesis", crypto.Keccak256Hash(rootNode), []string{hexutil.Encode(rootNode)}, "", false},
		{"root differs from genesis", common.HexToHash("0x01"), []string{hexutil.Encode(rootNode)}, "want genesis root", true},
		{"empty proof", crypto.Keccak256Hash(rootNode), []string{}, "no trie nodes", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := rpc.NewServer()
			if err := srv.RegisterName("eth", &stubProofAPI{genesisRoot: tt.genesisRoot, proof: tt.proof}); err != nil {
				t.Fatalf("RegisterName: %v", err)
			}
			t.Cleanup(srv.Stop)
			client := rpc.DialInProc(srv)
			t.Cleanup(client.Close)
			err := checkTrieRootIsGenesis(t.Context(), client)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("checkTrieRootIsGenesis: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("checkTrieRootIsGenesis error = %v, want one containing %q", err, tt.wantErr)
			}
			if errors.Is(err, errResetLeftState) != tt.leftState {
				t.Fatalf("errors.Is(%v, errResetLeftState) = %v, want %v", err, !tt.leftState, tt.leftState)
			}
		})
	}
}
