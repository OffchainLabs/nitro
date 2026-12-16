// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"regexp"
	"strconv"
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
	"github.com/offchainlabs/nitro/util/containers"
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
		{"follower validating on request", func(b *builder) { WithFollower(ValidatesOnRequest())(b) }, "a follower has a role arb-reth can't serve"},
		{"late follower", func(b *builder) { WithL1()(b); WithFollower(StartsLater())(b) }, "a follower has a role arb-reth can't serve"},
		{"follower expecting a fatal", func(b *builder) { WithL1()(b); WithFollower(ExpectsFatal())(b) }, "a follower has a role arb-reth can't serve"},
		{"follower without a parent chain", func(b *builder) { WithFollower()(b) }, ""},
		{"staking follower", func(b *builder) { WithFollower(Stakes())(b) }, "a follower has a role arb-reth can't serve"},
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
		{"sequencing follower", func(b *builder) { WithL1()(b); WithFollower(Sequences())(b) }, "a follower has a role arb-reth can't serve"},
		{"parent-chain-only follower", func(b *builder) { WithFollower(ParentChainOnly())(b) }, ""},
		{"execution-client-only follower", func(b *builder) { WithL1()(b); WithFollower(ExecutionClientOnly())(b) }, ""},
		{"filtering follower", func(b *builder) { WithL1()(b); WithFollower(AddressFilter())(b) }, "a follower has a role arb-reth can't serve"},
		{"two followers", func(b *builder) { WithL1()(b); WithFollower()(b); WithFollower()(b) }, ""},
		{"second follower sequencing", func(b *builder) { WithL1()(b); WithFollower()(b); WithFollower(Sequences())(b) }, "a follower has a role arb-reth can't serve"},
		{"sequencer coordinator", func(b *builder) { WithL1()(b); WithSeqCoordinator(NewRedis())(b) }, "the test needs an in-process follower"},
		{"without external follower", func(b *builder) { WithL1()(b); WithFollower()(b); WithoutExternalFollower()(b) }, "the test needs an in-process follower"},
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

func TestExternalFollowerReadsFeed(t *testing.T) {
	reth := Spec{FollowerExec: "arb-reth"}
	parentChainOnly := nodeSpec{parentChainOnly: true}
	cases := []struct {
		name      string
		spec      Spec
		followers []nodeSpec
		want      bool
	}{
		{"geth", Spec{}, []nodeSpec{{}}, false},
		{"one follower", reth, []nodeSpec{{}}, true},
		{"parent-chain-only first follower", reth, []nodeSpec{parentChainOnly, {}}, false},
		{"parent-chain-only second follower", reth, []nodeSpec{{}, parentChainOnly}, true},
	}
	for _, c := range cases {
		if got := externalFollowerReadsFeed(c.spec, c.followers); got != c.want {
			t.Errorf("%s: externalFollowerReadsFeed = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRethCell(t *testing.T) {
	reth := scheduleParams{FollowerExec: "arb-reth"}
	t.Run("no axis without follower-exec", func(t *testing.T) {
		b := registered("X")
		out := expandMatrix(b, scheduleParams{})
		if len(out) != 1 || out[0].Spec.Name != "X" || out[0].Spec.FollowerExec != "" || len(out[0].overrides.Followers) != 0 {
			t.Fatalf("scheduled %+v, want one unchanged run named X", out)
		}
	})
	t.Run("eligible test follows on arb-reth", func(t *testing.T) {
		for name, c := range map[string]struct {
			setup      func(*builder)
			wantWeight weight
		}{
			"L2Only":    {func(b *builder) {}, weightMedium},
			"L1L2":      {func(b *builder) { WithL1()(b) }, weightHeavy},
			"MultiNode": {func(b *builder) { WithL1()(b); WithFollower()(b) }, weightHeavy},
		} {
			t.Run(name, func(t *testing.T) {
				b := registered("X")
				c.setup(b)
				out := expandMatrix(b, reth)
				if len(out) != 1 {
					t.Fatalf("scheduled %d runs, want 1", len(out))
				}
				it := out[0]
				if it.Spec.Name != "X/reth" || it.Spec.FollowerExec != "arb-reth" || it.SkipReason != "" {
					t.Fatalf("run %q on %q skipping %q, want X/reth on arb-reth", it.Spec.Name, it.Spec.FollowerExec, it.SkipReason)
				}
				if len(it.overrides.Followers) != 1 {
					t.Fatalf("followers = %d, want 1", len(it.overrides.Followers))
				}
				if len(it.Checks) != 1 {
					t.Fatalf("checks = %d, want 1 (waitFollowersSynced)", len(it.Checks))
				}
				if it.Spec.Weight != c.wantWeight {
					t.Fatalf("weight = %d, want %d", it.Spec.Weight, c.wantWeight)
				}
			})
		}
	})
	t.Run("ineligible test skips", func(t *testing.T) {
		for name, c := range map[string]struct {
			opt        TestOption
			wantOptOut bool
			wantReason string
		}{
			"staking follower": {WithFollower(Stakes()), false, "a follower has a role arb-reth can't serve"},
			"opted out":        {Compose(WithFollower(), WithoutExternalFollower()), true, "the test needs an in-process follower"},
		} {
			t.Run(name, func(t *testing.T) {
				b := registered("X")
				c.opt(b)
				it := expandMatrix(b, reth)[0]
				if it.SkipReason != c.wantReason || it.OptedOut != c.wantOptOut {
					t.Fatalf("skip %q (opted out %v), want %q (opted out %v)", it.SkipReason, it.OptedOut, c.wantReason, c.wantOptOut)
				}
				if it.Spec.FollowerExec != "" || len(it.overrides.Followers) != 1 {
					t.Fatalf("skipped run changed its follower: FollowerExec %q, %d followers", it.Spec.FollowerExec, len(it.overrides.Followers))
				}
			})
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
	}{
		{"root matches genesis", crypto.Keccak256Hash(rootNode), []string{hexutil.Encode(rootNode)}, ""},
		{"root differs from genesis", common.HexToHash("0x01"), []string{hexutil.Encode(rootNode)}, "want genesis root"},
		{"empty proof", crypto.Keccak256Hash(rootNode), []string{}, "no trie nodes"},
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
		})
	}
}

func TestExecClientMatrix(t *testing.T) {
	t.Run("reth without a binary panics", func(t *testing.T) {
		mustPanic(t, "needs -systest.follower-exec", func() {
			expandMatrix(newBuilder(), scheduleParams{MatrixExecClients: []execClient{execClientReth}})
		})
	})
	sp := scheduleParams{FollowerExec: "arb-reth", MatrixExecClients: []execClient{execClientGeth, execClientReth}}
	for name, opt := range map[string]TestOption{
		"eligible":   WithL1(),
		"ineligible": WithFollower(Stakes()),
	} {
		t.Run(name, func(t *testing.T) {
			b := registered("X", opt)
			want := expandMatrix(b, scheduleParams{})[0]
			out := expandMatrix(b, sp)
			if len(out) != 2 || out[0].Spec.Name != "X/geth" || out[1].Spec.Name != "X/reth" {
				t.Fatalf("scheduled %d runs, want X/geth and X/reth", len(out))
			}
			geth := out[0]
			if geth.SkipReason != "" || geth.Spec.FollowerExec != "" || len(geth.overrides.Followers) != len(want.overrides.Followers) || geth.Spec.Weight != want.Spec.Weight {
				t.Fatalf("geth run %+v differs from the run without the axis %+v", geth.Spec, want.Spec)
			}
			if reth := out[1]; (reth.SkipReason == "") != (reth.Spec.FollowerExec != "") {
				t.Fatalf("reth run on %q skips %q, want exactly one of the two", reth.Spec.FollowerExec, reth.SkipReason)
			}
		})
	}
}

func TestRethArbOSCap(t *testing.T) {
	capReason := fmt.Sprintf("arb-reth supports ArbOS %d and earlier", arbRethMaxArbOS)
	cases := []struct {
		name       string
		opt        TestOption
		sp         scheduleParams
		wantArbOS  []uint64
		wantReason []string
	}{
		{"unpinned", WithL1(), scheduleParams{}, []uint64{arbRethMaxArbOS}, []string{""}},
		{"ceiling below the cap", MaxArbOS(params.ArbosVersion_40), scheduleParams{}, []uint64{params.ArbosVersion_40}, []string{""}},
		{"pinned above the cap", WithArbOS(params.ArbosVersion_70), scheduleParams{}, []uint64{params.ArbosVersion_70}, []string{capReason}},
		{"matrix across the cap", MatrixArbOS(params.ArbosVersion_60, params.ArbosVersion_70), scheduleParams{},
			[]uint64{params.ArbosVersion_60, params.ArbosVersion_70}, []string{"", capReason}},
		{"flag above the cap", WithL1(), scheduleParams{ArbOS: containers.Some(params.ArbosVersion_70)}, []uint64{params.ArbosVersion_70}, []string{capReason}},
		{"ceiling above the cap", MaxArbOS(params.ArbosVersion_70 - 1), scheduleParams{}, []uint64{arbRethMaxArbOS}, []string{""}},
		{"floor above the cap", MinArbOS(params.ArbosVersion_70), scheduleParams{}, []uint64{arbRethMaxArbOS}, []string{capReason}},
		{"upgrade above the cap", Compose(WithArbOS(params.ArbosVersion_61), UpgradesArbOS(params.ArbosVersion_70)), scheduleParams{},
			[]uint64{params.ArbosVersion_61}, []string{capReason}},
		{"upgrade within the cap", Compose(WithArbOS(params.ArbosVersion_60), UpgradesArbOS(params.ArbosVersion_61)), scheduleParams{},
			[]uint64{params.ArbosVersion_60}, []string{""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := registered("X")
			c.opt(b)
			c.sp.FollowerExec = "arb-reth"
			out := expandMatrix(b, c.sp)
			if len(out) != len(c.wantArbOS) {
				t.Fatalf("scheduled %d runs, want %d", len(out), len(c.wantArbOS))
			}
			for i, it := range out {
				if got := it.Spec.ArbOSVersion.UnwrapOr(0); got != c.wantArbOS[i] || it.SkipReason != c.wantReason[i] {
					t.Errorf("%s at ArbOS %d skips %q, want ArbOS %d skipping %q", it.Spec.Name, got, it.SkipReason, c.wantArbOS[i], c.wantReason[i])
				}
			}
		})
	}
	t.Run("geth run keeps the default", func(t *testing.T) {
		b := registered("X")
		WithL1()(b)
		sp := scheduleParams{FollowerExec: "arb-reth", MatrixExecClients: []execClient{execClientGeth}}
		if got := expandMatrix(b, sp)[0].Spec.ArbOSVersion; got.IsSome() {
			t.Fatalf("geth run pinned to ArbOS %d, want the default", got.Unwrap())
		}
	})
}

func TestArbRethMaxArbOSMatchesChainspec(t *testing.T) {
	src, err := os.ReadFile("../../../crates/chainspec/src/lib.rs")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`MAX_ARBOS_VERSION_SUPPORTED: u64 = ARBOS_VERSION_(\d+);`).FindSubmatch(src)
	if m == nil {
		t.Fatal("crates/chainspec/src/lib.rs no longer sets MAX_ARBOS_VERSION_SUPPORTED to an ARBOS_VERSION_<n> constant")
	}
	if want := strconv.FormatUint(arbRethMaxArbOS, 10); string(m[1]) != want {
		t.Fatalf("arb-reth supports ArbOS %s, but arbRethMaxArbOS is %s", m[1], want)
	}
}
