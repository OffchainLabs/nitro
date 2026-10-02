// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/r3labs/diff/v3"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/cmd/util/confighelpers"
	"github.com/offchainlabs/nitro/daprovider/anytrust"
	"github.com/offchainlabs/nitro/nitroversion"
	"github.com/offchainlabs/nitro/util/colors"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func TestEmptyCliConfig(t *testing.T) {
	f := pflag.NewFlagSet("", pflag.ContinueOnError)
	NodeConfigAddOptions(f)
	k, err := confighelpers.BeginCommonParse(f, []string{})
	Require(t, err)
	err = anytrust.FixKeysetCLIParsing("node.data-availability.rpc-aggregator.backends", k)
	Require(t, err)
	err = anytrust.FixKeysetCLIParsing("node.da.anytrust.rpc-aggregator.backends", k)
	Require(t, err)
	err = arbnode.FixCompressionLevelsCLIParsing("node.batch-poster.compression-levels", k)
	Require(t, err)
	var emptyCliNodeConfig NodeConfig
	err = confighelpers.EndCommonParse(k, &emptyCliNodeConfig)
	Require(t, err)
	emptyCliNodeConfig.Execution.StylusTarget.SetUnconfigurableDefaults()
	if !reflect.DeepEqual(emptyCliNodeConfig, NodeConfigDefault) {
		changelog, err := diff.Diff(emptyCliNodeConfig, NodeConfigDefault)
		Require(t, err)
		Fail(t, "empty cli config differs from expected default", changelog)
	}
}

func TestSeqConfig(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.transaction-streamer.track-block-metadata-from=10", " ")
	_, _, err := ParseNode(context.Background(), args)
	Require(t, err)
}

func TestUnsafeStakerConfig(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.staker.parent-chain-wallet.pathname /l1keystore --node.staker.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.staker.enable --node.staker.strategy MakeNodes --node.staker.staker-interval 10s --execution.forwarding-target null --node.staker.dangerous.without-block-validator", " ")
	_, _, err := ParseNode(context.Background(), args)
	Require(t, err)
}

const validatorArgs = "--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.staker.parent-chain-wallet.pathname /l1keystore --node.staker.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.staker.enable --node.staker.strategy MakeNodes --node.staker.staker-interval 10s --execution.forwarding-target null"

func TestValidatorConfig(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.staker.parent-chain-wallet.pathname /l1keystore --node.staker.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.staker.enable --node.staker.strategy MakeNodes --node.staker.staker-interval 10s --execution.forwarding-target null", " ")
	_, _, err := ParseNode(context.Background(), args)
	Require(t, err)
}

func TestInvalidCachingStateSchemeForValidator(t *testing.T) {
	validatorArgsWithPathScheme := fmt.Sprintf("%s --execution.caching.state-scheme path", validatorArgs)
	args := strings.Split(validatorArgsWithPathScheme, " ")
	_, _, err := ParseNode(context.Background(), args)
	if !strings.Contains(err.Error(), "path cannot be used as execution.caching.state-scheme when validator is required") {
		Fail(t, "failed to detect invalid state scheme for validator")
	}
}

// TestAggregatorConfig tests the deprecated --node.data-availability.* flags
// to ensure backward compatibility. These flags are deprecated in favor of
// --node.da.anytrust.* but must continue to work.
func TestAggregatorConfig(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.data-availability.enable --node.data-availability.rpc-aggregator.backends [{\"url\":\"http://localhost:8547\",\"pubkey\":\"abc==\"}] --node.transaction-streamer.track-block-metadata-from=10", " ")
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	// Verify migration copied config to new location
	if !nodeConfig.Node.DA.AnyTrust.Enable {
		Fail(t, "deprecated --node.data-availability.enable should migrate to Node.DA.AnyTrust.Enable")
	}
	if len(nodeConfig.Node.DA.AnyTrust.RPCAggregator.Backends) != 1 {
		Fail(t, "deprecated --node.data-availability.rpc-aggregator.backends should migrate to Node.DA.AnyTrust.RPCAggregator.Backends")
	}
}

// TestAggregatorConfigNewFlags tests the new --node.da.anytrust.* flags
func TestAggregatorConfigNewFlags(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.da.anytrust.enable --node.da.anytrust.rpc-aggregator.backends [{\"url\":\"http://localhost:8547\",\"pubkey\":\"abc==\"}] --node.transaction-streamer.track-block-metadata-from=10", " ")
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	if !nodeConfig.Node.DA.AnyTrust.Enable {
		Fail(t, "--node.da.anytrust.enable should set Node.DA.AnyTrust.Enable")
	}
	if len(nodeConfig.Node.DA.AnyTrust.RPCAggregator.Backends) != 1 {
		Fail(t, "--node.da.anytrust.rpc-aggregator.backends should set Node.DA.AnyTrust.RPCAggregator.Backends")
	}
}

func TestExternalProviderSingularConfig(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.da.external-provider.rpc.url http://localhost:8547 --node.da.external-provider.with-writer=true --node.transaction-streamer.track-block-metadata-from=10", " ")
	_, _, err := ParseNode(context.Background(), args)
	Require(t, err)
}

func TestCompressionLevelsConfig(t *testing.T) {
	args := strings.Split(`--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.batch-poster.compression-levels [{"backlog":0,"level":11,"recompression-level":11},{"backlog":30,"level":6,"recompression-level":11}] --node.transaction-streamer.track-block-metadata-from=10`, " ")
	_, _, err := ParseNode(context.Background(), args)
	Require(t, err)
}

func TestCompressionLevelsConflict(t *testing.T) {
	args := strings.Split(`--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.batch-poster.compression-level 8 --node.batch-poster.compression-levels [{"backlog":0,"level":11,"recompression-level":11}] --node.transaction-streamer.track-block-metadata-from=10`, " ")
	_, _, err := ParseNode(context.Background(), args)
	if err == nil {
		Fail(t, "expected error when both compression-level and compression-levels are specified")
	}
	if !strings.Contains(err.Error(), "cannot specify both compression-level (deprecated) and compression-levels") {
		Fail(t, "error message should mention conflict between deprecated and new config, got:", err.Error())
	}
}

func TestGenesisJsonFileDirectorySuppressesDefaultEmptyInit(t *testing.T) {
	chainId := uint64(42170)
	tempDir := t.TempDir()
	genesisFile := filepath.Join(tempDir, fmt.Sprintf("%d.json", chainId))
	Require(t, os.WriteFile(genesisFile, []byte("{}"), 0600))

	args := strings.Split(fmt.Sprintf("--persistent.chain /tmp/data --chain.id %d --init.genesis-json-file-directory %s", chainId, tempDir), " ")
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)

	if nodeConfig.Init.ResolvedGenesisJsonFile() != genesisFile {
		Fail(t, "expected genesis file resolved from directory", genesisFile, "got", nodeConfig.Init.ResolvedGenesisJsonFile())
	}
	if nodeConfig.Init.GenesisJsonFile != "" {
		Fail(t, "expected genesis-json-file to stay untouched by directory discovery, got", nodeConfig.Init.GenesisJsonFile)
	}
	if nodeConfig.Init.Empty {
		Fail(t, "expected genesis file from directory to suppress the empty init default")
	}
}

func TestExplicitEmptyInitConflictsWithDirectoryDiscovery(t *testing.T) {
	chainId := uint64(42170)
	tempDir := t.TempDir()
	Require(t, os.WriteFile(filepath.Join(tempDir, fmt.Sprintf("%d.json", chainId)), []byte("{}"), 0600))

	args := strings.Split(fmt.Sprintf("--persistent.chain /tmp/data --chain.id %d --init.empty --init.genesis-json-file-directory %s", chainId, tempDir), " ")
	_, _, err := ParseNode(context.Background(), args)
	if err == nil {
		Fail(t, "expected error when explicit init.empty is combined with a discovered genesis file")
	}
	if !strings.Contains(err.Error(), "cannot be both empty") {
		Fail(t, "expected empty init conflict error, got:", err.Error())
	}
}

const testInlineGenesisConfig = `{
	"persistent": {"chain": "/tmp/data"},
	"chain": {"id": 42170},
	"init": {
		"genesis-json": {
			"gasLimit": "0x11e1a300",
			"difficulty": "0x0",
			"alloc": {
				"0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E": {
					"balance": "0xde0b6b3a7640000",
					"nonce": "0x5",
					"code": "0x60ff",
					"storage": {"0x0000000000000000000000000000000000000000000000000000000000000001": "0x0000000000000000000000000000000000000000000000000000000000000002"}
				}
			},
			"serializedChainConfig": "{\"chainId\":42170,\"arbitrum\":{\"InitialArbOSVersion\":1}}"
		}
	}
}`

func TestInlineGenesisConfigFile(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "config.json")
	Require(t, WriteToConfigFile(configFile, testInlineGenesisConfig))

	nodeConfig, _, err := ParseNode(context.Background(), []string{"--conf.file", configFile})
	Require(t, err)

	if nodeConfig.Init.Empty {
		Fail(t, "expected inline genesis to disable the empty init default")
	}
	if nodeConfig.Init.GenesisJsonFile != "" {
		Fail(t, "expected genesis json file to stay empty, got", nodeConfig.Init.GenesisJsonFile)
	}
	var gen core.Genesis
	Require(t, json.Unmarshal([]byte(nodeConfig.Init.GenesisJson), &gen))
	if gen.GasLimit != 0x11e1a300 {
		Fail(t, "wrong gas limit", gen.GasLimit)
	}
	if !strings.Contains(gen.SerializedChainConfig, "42170") {
		Fail(t, "wrong serialized chain config", gen.SerializedChainConfig)
	}
	account, ok := gen.Alloc[common.HexToAddress("0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E")]
	if !ok {
		Fail(t, "expected account missing from genesis alloc")
	}
	expectedBalance, _ := new(big.Int).SetString("de0b6b3a7640000", 16)
	if account.Balance.Cmp(expectedBalance) != 0 {
		Fail(t, "wrong balance", account.Balance)
	}
	if account.Nonce != 5 {
		Fail(t, "wrong nonce", account.Nonce)
	}
	if len(account.Code) != 2 || account.Code[0] != 0x60 || account.Code[1] != 0xff {
		Fail(t, "wrong code", account.Code)
	}
	if account.Storage[common.HexToHash("0x01")] != common.HexToHash("0x02") {
		Fail(t, "wrong storage", account.Storage)
	}
}

func TestInlineGenesisAsJsonString(t *testing.T) {
	args := []string{
		"--persistent.chain", "/tmp/data",
		"--chain.id", "42170",
		"--init.genesis-json", `{"gasLimit":"0x11e1a300","difficulty":"0x0","alloc":{},"serializedChainConfig":"{\"chainId\":42170}"}`,
	}
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	var gen core.Genesis
	Require(t, json.Unmarshal([]byte(nodeConfig.Init.GenesisJson), &gen))
	if gen.GasLimit != 0x11e1a300 {
		Fail(t, "wrong gas limit", gen.GasLimit)
	}
	if nodeConfig.Init.Empty {
		Fail(t, "expected inline genesis to disable the empty init default")
	}
}

func TestAutoEmptyInitPreservedWithoutGenesis(t *testing.T) {
	// the init.genesis-json flag default (an empty string) is always present
	// in the parsed config tree and must not count as a configured genesis,
	// which would suppress the chain's init.empty default
	args := strings.Split("--persistent.chain /tmp/data --chain.id 42170", " ")
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	if !nodeConfig.Init.Empty {
		Fail(t, "expected the empty init default for a chain without pre-existing genesis state")
	}

	args = append(args, "--init.genesis-json", "")
	nodeConfig, _, err = ParseNode(context.Background(), args)
	Require(t, err)
	if !nodeConfig.Init.Empty {
		Fail(t, "expected an explicitly empty init.genesis-json to keep the empty init default")
	}
}

func TestInlineGenesisSkipsDirectoryDiscovery(t *testing.T) {
	tempDir := t.TempDir()
	Require(t, os.WriteFile(filepath.Join(tempDir, "42170.json"), []byte("{}"), 0600))

	configFile := filepath.Join(t.TempDir(), "config.json")
	Require(t, WriteToConfigFile(configFile, testInlineGenesisConfig))

	args := []string{"--conf.file", configFile, "--init.genesis-json-file-directory", tempDir}
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	if nodeConfig.Init.GenesisJsonFile != "" {
		Fail(t, "expected inline genesis to skip directory discovery, got", nodeConfig.Init.GenesisJsonFile)
	}
}

func TestGenesisFileWinsOverDirectoryDiscovery(t *testing.T) {
	tempDir := t.TempDir()
	Require(t, os.WriteFile(filepath.Join(tempDir, "42170.json"), []byte("{}"), 0600))

	explicitFile := "/explicit/genesis.json"
	args := strings.Split(fmt.Sprintf("--persistent.chain /tmp/data --chain.id 42170 --init.genesis-json-file %s --init.genesis-json-file-directory %s", explicitFile, tempDir), " ")
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	if nodeConfig.Init.GenesisJsonFile != explicitFile {
		Fail(t, "expected explicit genesis file to win over directory discovery, got", nodeConfig.Init.GenesisJsonFile)
	}
	if nodeConfig.Init.Empty {
		Fail(t, "expected configured genesis file to disable the empty init default")
	}
}

func TestGenesisModeDirectoryForcesLookup(t *testing.T) {
	tempDir := t.TempDir()
	genesisFile := filepath.Join(tempDir, "42170.json")
	Require(t, os.WriteFile(genesisFile, []byte("{}"), 0600))

	args := strings.Split(fmt.Sprintf("--persistent.chain /tmp/data --chain.id 42170 --init.genesis-mode directory --init.genesis-json-file /nonexistent.json --init.genesis-json-file-directory %s", tempDir), " ")
	nodeConfig, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	if nodeConfig.Init.ResolvedGenesisJsonFile() != genesisFile {
		Fail(t, "expected genesis-mode directory to resolve the directory file, got", nodeConfig.Init.ResolvedGenesisJsonFile())
	}
	if nodeConfig.Init.GenesisJsonFile != "/nonexistent.json" {
		Fail(t, "expected the ignored genesis-json-file to stay untouched, got", nodeConfig.Init.GenesisJsonFile)
	}
}

func TestGenesisModeDirectoryWithoutMatchFails(t *testing.T) {
	args := strings.Split(fmt.Sprintf("--persistent.chain /tmp/data --chain.id 42170 --init.genesis-mode directory --init.genesis-json-file-directory %s", t.TempDir()), " ")
	_, _, err := ParseNode(context.Background(), args)
	if err == nil {
		Fail(t, "expected error when genesis-mode is directory but no genesis file matches")
	}
}

func TestGenesisModeInlineWithoutGenesisFails(t *testing.T) {
	args := strings.Split("--persistent.chain /tmp/data --chain.id 42170 --init.genesis-mode inline", " ")
	_, _, err := ParseNode(context.Background(), args)
	if err == nil {
		Fail(t, "expected error when genesis-mode is inline but init.genesis-json is empty")
	}
}

func TestConfigVersionRange(t *testing.T) {
	type provenance struct {
		Tag    string
		Branch string
		Commit string
	}
	makeVersion := func(p provenance) nitroversion.Version {
		var timestamp string
		if p.Tag != "" {
			timestamp = "2026-01-02T03:04:05Z"
		}
		version, err := nitroversion.New(nitroversion.Provenance{
			Tag:       p.Tag,
			Branch:    p.Branch,
			Commit:    p.Commit,
			Timestamp: timestamp,
		})
		Require(t, err)
		return version
	}

	for _, tc := range []struct {
		name       string
		version    nitroversion.Version
		jsonConfig string
		// Empty error expectations mean the configuration is expected to parse.
		wantErr        error
		wantErrMessage string
	}{
		//////////////////////////////////////////////////////////////////////////////////////////////////////////
		// excluded from version checks - builds without a SemVer tag have no ordered version to enforce //
		//////////////////////////////////////////////////////////////////////////////////////////////////////////
		{
			name:       "excluded from version checks - local build without provenance",
			jsonConfig: `{"conf":{"min-version":"v3.9.9", "max-version":"v3.9.9"}}`,
		},
		{
			name:       "excluded from version checks - untagged ci build is not checked",
			version:    makeVersion(provenance{Branch: "dev"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.9", "max-version":"v3.9.9"}}`,
		},
		{
			name:       "excluded from version checks - untagged branch build is not checked",
			version:    makeVersion(provenance{Branch: "branch.name"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.9", "max-version":"v3.9.9"}}`,
		},
		{
			name:       "excluded from version checks - semver-looking branch remains untagged",
			version:    makeVersion(provenance{Branch: "v3.9.9"}),
			jsonConfig: `{"conf":{"max-version":"v3.9.8"}}`,
		},
		{
			name:       "excluded from version checks - consensus tag is not semver-tagged",
			version:    makeVersion(provenance{Tag: "consensus-v61"}),
			jsonConfig: `{"conf":{"min-version":"v99.0.0"}}`,
		},
		{
			name:       "excluded from version checks - non-semver private tag is not semver-tagged",
			version:    makeVersion(provenance{Tag: "v3.11.x-private-patches-1"}),
			jsonConfig: `{"conf":{"min-version":"v99.0.0"}}`,
		},
		//////////////////////////
		// version check passes //
		//////////////////////////
		{
			name:       "version check passes - no version fields present",
			version:    makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig: `{"conf":{}}`,
		},
		{
			name:           "version check passes - unknown key is reported",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"v3.9.0", "totally-unknown-key":true}}`,
			wantErrMessage: "invalid keys",
		},
		{
			name:       "version check passes - commit is metadata and does not affect ordering",
			version:    makeVersion(provenance{Tag: "v3.9.9", Commit: "26b4b9b"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.9","max-version":"v3.9.9"}}`,
		},
		{
			name:       "version check passes - simple",
			version:    makeVersion(provenance{Tag: "v3.9.3"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.0","max-version":"v3.10.0"}}`,
		},
		{
			name:       "version check passes - simple min",
			version:    makeVersion(provenance{Tag: "v3.9.0"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.0","max-version":"v3.10.0"}}`,
		},
		{
			name:       "version check passes - simple max",
			version:    makeVersion(provenance{Tag: "v3.10.0"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.0","max-version":"v3.10.0"}}`,
		},
		{
			name:       "version check passes - single",
			version:    makeVersion(provenance{Tag: "v3.9.3"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.3","max-version":"v3.9.3"}}`,
		},
		{
			name:       "version check passes - just max",
			version:    makeVersion(provenance{Tag: "v2.9.3"}),
			jsonConfig: `{"conf":{"max-version":"v3.9.3"}}`,
		},
		{
			name:       "version check passes - just min",
			version:    makeVersion(provenance{Tag: "v4.9.3"}),
			jsonConfig: `{"conf":{"min-version":"v3.9.3"}}`,
		},
		{
			name:       "version check passes - with prerelease",
			version:    makeVersion(provenance{Tag: "v3.8.1-rc.1"}),
			jsonConfig: `{"conf":{"min-version":"v3.8.0","max-version":"v3.10.0"}}`,
		},
		{
			name:       "version check passes - prerelease equals min-version",
			version:    makeVersion(provenance{Tag: "v3.8.1-rc.2"}),
			jsonConfig: `{"conf":{"min-version":"v3.8.1-rc.2"}}`,
		},
		{
			name:       "version check passes - prerelease later than min-version",
			version:    makeVersion(provenance{Tag: "v3.8.1-rc.3"}),
			jsonConfig: `{"conf":{"min-version":"v3.8.1-rc.2"}}`,
		},
		{
			name:       "version check passes - final release later than prerelease min-version",
			version:    makeVersion(provenance{Tag: "v3.8.1"}),
			jsonConfig: `{"conf":{"min-version":"v3.8.1-rc.2"}}`,
		},
		{
			name:       "version check passes - prerelease equals max-version",
			version:    makeVersion(provenance{Tag: "v3.8.1-rc.2"}),
			jsonConfig: `{"conf":{"max-version":"v3.8.1-rc.2"}}`,
		},
		{
			name:       "version check passes - prerelease earlier than max-version",
			version:    makeVersion(provenance{Tag: "v3.8.1-rc.1"}),
			jsonConfig: `{"conf":{"max-version":"v3.8.1-rc.2"}}`,
		},
		{
			name:       "version check passes - private derivative is between its base and next prerelease",
			version:    makeVersion(provenance{Tag: "v3.12.0-dev.1.private.2"}),
			jsonConfig: `{"conf":{"min-version":"v3.12.0-dev.1","max-version":"v3.12.0-dev.2"}}`,
		},
		/////////////////////////
		// version check fails //
		/////////////////////////
		{
			name:           "version check fails - tagged build is subject to bounds",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"max-version":"v3.9.8"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.max-version",
		},
		{
			name:           "version check fails - even with unknown key present",
			version:        makeVersion(provenance{Tag: "v3.10.1"}),
			jsonConfig:     `{"conf":{"min-version":"v3.9.0","max-version":"v3.10.0","totally-unknown-key":true}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.max-version",
		},
		{
			name:           "version check fails - prerelease is before final min-version",
			version:        makeVersion(provenance{Tag: "v3.9.0-rc.2"}),
			jsonConfig:     `{"conf":{"min-version":"v3.9.0","max-version":"v3.10.0"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.min-version",
		},
		{
			name:           "version check fails - prerelease is after max-version",
			version:        makeVersion(provenance{Tag: "v3.10.1-rc.2"}),
			jsonConfig:     `{"conf":{"min-version":"v3.9.0","max-version":"v3.10.0"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.max-version",
		},
		{
			name:           "version check fails - prerelease earlier than min-version prerelease",
			version:        makeVersion(provenance{Tag: "v3.8.1-rc.1"}),
			jsonConfig:     `{"conf":{"min-version":"v3.8.1-rc.2"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.min-version",
		},
		{
			name:           "version check fails - prerelease later than max-version prerelease",
			version:        makeVersion(provenance{Tag: "v3.8.1-rc.3"}),
			jsonConfig:     `{"conf":{"max-version":"v3.8.1-rc.2"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.max-version",
		},
		{
			name:           "version check fails - final release later than max-version prerelease",
			version:        makeVersion(provenance{Tag: "v3.8.1"}),
			jsonConfig:     `{"conf":{"max-version":"v3.8.1-rc.2"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.max-version",
		},
		{
			name:           "version check fails - newer than max-version",
			version:        makeVersion(provenance{Tag: "v3.9.1"}),
			jsonConfig:     `{"conf":{"max-version":"v3.9.0"}}`,
			wantErr:        nitroversion.ErrUnsupportedVersion,
			wantErrMessage: "conf.max-version",
		},
		/////////////////////////////
		// config versions invalid //
		/////////////////////////////
		{
			name:           "config versions invalid - invalid version bounds - min-version - short syntax not allowed",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"v3.9"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - invalid version bounds - max-version - short syntax not allowed",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"max-version":"v3.9"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.max-version",
		},
		{
			name:           "config versions invalid - min-version requires leading v",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"3.9.0"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - invalid version bounds - min-version",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"abc"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - invalid version bounds - max-version",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"max-version":"def"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.max-version",
		},
		{
			name:           "config versions invalid - build metadata not allowed in min-version",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"v3.9.0+build"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - build metadata not allowed in max-version",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"max-version":"v3.10.0+build"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.max-version",
		},
		{
			name:           "config versions invalid - unsupported alpha prerelease",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"v3.10.0-alpha.1"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - legacy commit suffix",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"max-version":"v3.10.0-rc.1-abcdef"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.max-version",
		},
		{
			name:           "config versions invalid - min-version is greater than max-version",
			version:        makeVersion(provenance{Tag: "v3.9.9"}),
			jsonConfig:     `{"conf":{"min-version":"v3.10.0","max-version":"v3.9.0"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "conf.min-version v3.10.0 is greater than conf.max-version v3.9.0",
		},
		{
			name:           "config versions invalid - reversed bounds are validated for untagged build",
			version:        makeVersion(provenance{Branch: "dev"}),
			jsonConfig:     `{"conf":{"min-version":"v3.10.0","max-version":"v3.9.0"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "conf.min-version v3.10.0 is greater than conf.max-version v3.9.0",
		},
		{
			name:           "config versions invalid - malformed bound is validated for untagged build",
			version:        makeVersion(provenance{Branch: "dev"}),
			jsonConfig:     `{"conf":{"min-version":"not-semver"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - reversed bounds are validated for consensus tag",
			version:        makeVersion(provenance{Tag: "consensus-v61"}),
			jsonConfig:     `{"conf":{"min-version":"v3.10.0","max-version":"v3.9.0"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "conf.min-version v3.10.0 is greater than conf.max-version v3.9.0",
		},
		{
			name:           "config versions invalid - malformed bound is validated for consensus tag",
			version:        makeVersion(provenance{Tag: "consensus-v61"}),
			jsonConfig:     `{"conf":{"min-version":"not-semver"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
		{
			name:           "config versions invalid - malformed bound is validated for local build",
			jsonConfig:     `{"conf":{"min-version":"not-semver"}}`,
			wantErr:        nitroversion.ErrInvalidVersionRange,
			wantErrMessage: "invalid conf.min-version",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configFile := filepath.Join(t.TempDir(), "config.json")
			Require(t, WriteToConfigFile(configFile, tc.jsonConfig))

			args := []string{"--persistent.chain", "/tmp/data", "--chain.id", "421613", "--conf.file", configFile}
			_, _, err := ParseNodeWithVersion(context.Background(), args, tc.version)

			if tc.wantErr == nil && tc.wantErrMessage == "" {
				Require(t, err)
				return
			}
			if err == nil {
				Fail(t, "expected error", tc.wantErr, tc.wantErrMessage)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				Fail(t, "expected error", tc.wantErr, "got:", err)
			}
			if tc.wantErrMessage != "" && !strings.Contains(err.Error(), tc.wantErrMessage) {
				Fail(t, "expected error containing", tc.wantErrMessage, "got:", err.Error())
			}
		})
	}
}

func TestReloads(t *testing.T) {
	var check func(node reflect.Value, cold bool, path string)
	check = func(node reflect.Value, cold bool, path string) {
		if node.Kind() != reflect.Struct {
			return
		}

		for i := 0; i < node.NumField(); i++ {
			hot := node.Type().Field(i).Tag.Get("reload") == "hot"
			dot := path + "." + node.Type().Field(i).Name
			if hot && cold {
				t.Fatalf(
					"Option %v%v%v is reloadable but %v%v%v is not",
					colors.Red, dot, colors.Clear,
					colors.Red, path, colors.Clear,
				)
			}
			if hot {
				colors.PrintBlue(dot)
			}
			check(node.Field(i), !hot, dot)
		}
	}

	config := NodeConfigDefault
	update := NodeConfigDefault
	update.Node.BatchPoster.MaxCalldataBatchSize++

	check(reflect.ValueOf(config), false, "config")
	Require(t, config.CanReload(&config))
	Require(t, config.CanReload(&update))

	testUnsafe := func() {
		t.Helper()
		if config.CanReload(&update) == nil {
			Fail(t, "failed to detect unsafe reload")
		}
		update = NodeConfigDefault
	}

	// check that non-reloadable fields fail assignment
	update.Metrics = !update.Metrics
	testUnsafe()
	update.ParentChain.ID++
	testUnsafe()
	update.Node.Staker.Enable = !update.Node.Staker.Enable
	testUnsafe()
}

func TestLiveNodeConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// create a config file
	configFile := filepath.Join(t.TempDir(), "config.json")
	jsonConfig := "{\"chain\":{\"id\":421613}}"
	Require(t, WriteToConfigFile(configFile, jsonConfig))

	args := strings.Split("--file-logging.enable=false --persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.transaction-streamer.track-block-metadata-from=10", " ")
	args = append(args, []string{"--conf.file", configFile}...)
	config, _, err := ParseNode(context.Background(), args)
	Require(t, err)

	liveConfig := genericconf.NewLiveConfig[*NodeConfig](args, config, func(ctx context.Context, args []string) (*NodeConfig, error) {
		nodeConfig, _, err := ParseNode(ctx, args)
		return nodeConfig, err
	})

	// check updating the config
	update := config.ShallowClone()
	expected := config.ShallowClone()
	update.Node.BatchPoster.MaxCalldataBatchSize += 100
	expected.Node.BatchPoster.MaxCalldataBatchSize += 100
	Require(t, liveConfig.Set(update))
	if !reflect.DeepEqual(liveConfig.Get(), expected) {
		Fail(t, "failed to set config")
	}

	// check that an invalid reload gets rejected
	update = config.ShallowClone()
	update.ParentChain.ID++
	if liveConfig.Set(update) == nil {
		Fail(t, "failed to reject invalid update")
	}
	if !reflect.DeepEqual(liveConfig.Get(), expected) {
		Fail(t, "config should not change if its update fails")
	}

	// starting the LiveConfig after testing LiveConfig.set to avoid race condition in the test
	liveConfig.Start(ctx)

	// reload config
	expected = config.ShallowClone()
	Require(t, syscall.Kill(syscall.Getpid(), syscall.SIGUSR1))
	if !PollLiveConfigUntilEqual(liveConfig, expected) {
		Fail(t, "live config differs from expected")
	}

	// check that reloading the config again doesn't change anything
	Require(t, syscall.Kill(syscall.Getpid(), syscall.SIGUSR1))
	time.Sleep(80 * time.Millisecond)
	if !reflect.DeepEqual(liveConfig.Get(), expected) {
		Fail(t, "live config differs from expected")
	}

	// change the config file
	expected = config.ShallowClone()
	expected.Node.BatchPoster.MaxCalldataBatchSize += 100
	jsonConfig = fmt.Sprintf("{\"node\":{\"batch-poster\":{\"max-calldata-batch-size\":\"%d\"}}, \"chain\":{\"id\":421613}}", expected.Node.BatchPoster.MaxCalldataBatchSize)
	Require(t, WriteToConfigFile(configFile, jsonConfig))

	// trigger LiveConfig reload
	Require(t, syscall.Kill(syscall.Getpid(), syscall.SIGUSR1))

	if !PollLiveConfigUntilEqual(liveConfig, expected) {
		Fail(t, "failed to update config", config.Node.BatchPoster.MaxCalldataBatchSize, update.Node.BatchPoster.MaxCalldataBatchSize)
	}

	// change chain.id in the config file (currently non-reloadable)
	jsonConfig = fmt.Sprintf("{\"node\":{\"batch-poster\":{\"max-calldata-batch-size\":\"%d\"}}, \"chain\":{\"id\":421703}}", expected.Node.BatchPoster.MaxCalldataBatchSize)
	Require(t, WriteToConfigFile(configFile, jsonConfig))

	// trigger LiveConfig reload
	Require(t, syscall.Kill(syscall.Getpid(), syscall.SIGUSR1))

	if PollLiveConfigUntilNotEqual(liveConfig, expected) {
		Fail(t, "failed to reject invalid update")
	}
}

func TestPeriodicReloadOfLiveNodeConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// create config file with ReloadInterval = 20 ms
	configFile := filepath.Join(t.TempDir(), "config.json")
	jsonConfig := "{\"conf\":{\"reload-interval\":\"20ms\"}}"
	Require(t, WriteToConfigFile(configFile, jsonConfig))

	args := strings.Split("--persistent.chain /tmp/data --init.dev-init --node.parent-chain-reader.enable=false --parent-chain.id 5 --chain.id 421613 --node.batch-poster.parent-chain-wallet.pathname /l1keystore --node.batch-poster.parent-chain-wallet.password passphrase --http.addr 0.0.0.0 --ws.addr 0.0.0.0 --node.sequencer --execution.sequencer.enable --node.feed.output.enable --node.feed.output.port 9642 --node.transaction-streamer.track-block-metadata-from=10", " ")
	args = append(args, []string{"--conf.file", configFile}...)
	config, _, err := ParseNode(context.Background(), args)
	Require(t, err)

	liveConfig := genericconf.NewLiveConfig[*NodeConfig](args, config, func(ctx context.Context, args []string) (*NodeConfig, error) {
		nodeConfig, _, err := ParseNode(ctx, args)
		return nodeConfig, err
	})
	liveConfig.Start(ctx)

	// test if periodic reload works
	expected := config.ShallowClone()
	expected.Conf.ReloadInterval = 0
	jsonConfig = "{\"conf\":{\"reload-interval\":\"0\"}}"
	Require(t, WriteToConfigFile(configFile, jsonConfig))
	start := time.Now()
	if !PollLiveConfigUntilEqual(liveConfig, expected) {
		Fail(t, fmt.Sprintf("failed to update config after %d ms, while reload interval is %s", time.Since(start).Milliseconds(), config.Conf.ReloadInterval))
	}

	// test if previous config successfully disabled periodic reload
	expected = config.ShallowClone()
	expected.Conf.ReloadInterval = 10 * time.Millisecond
	jsonConfig = "{\"conf\":{\"reload-interval\":\"10ms\"}}"
	Require(t, WriteToConfigFile(configFile, jsonConfig))
	time.Sleep(80 * time.Millisecond)
	if reflect.DeepEqual(liveConfig.Get(), expected) {
		Fail(t, "failed to disable periodic reload")
	}
}

type testConfigServer struct {
	*httptest.Server
	mutex  sync.Mutex
	status int
	body   string
	hits   atomic.Int64
}

func newTestConfigServer(t *testing.T, body string) *testConfigServer {
	t.Helper()
	s := &testConfigServer{status: http.StatusOK, body: body}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.hits.Add(1)
		s.mutex.Lock()
		status, body := s.status, s.body
		s.mutex.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *testConfigServer) set(status int, body string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.status = status
	s.body = body
}

func TestConfigURL(t *testing.T) {
	ctx := context.Background()
	baseArgs := []string{"--persistent.chain", "/tmp/data", "--chain.id", "421613"}
	withURL := func(url string, args ...string) []string {
		return append(append(slices.Clone(baseArgs), "--conf.url", url), args...)
	}
	const urlConfig = `{"node":{"batch-poster":{"max-calldata-batch-size":12345}}}`

	t.Run("loads config", func(t *testing.T) {
		srv := newTestConfigServer(t, urlConfig)
		config, _, err := ParseNode(ctx, withURL(srv.URL))
		Require(t, err)
		if config.Node.BatchPoster.MaxCalldataBatchSize != 12345 {
			Fail(t, "config from url not applied", config.Node.BatchPoster.MaxCalldataBatchSize)
		}
	})

	t.Run("local config file overrides url", func(t *testing.T) {
		srv := newTestConfigServer(t, urlConfig)
		configFile := filepath.Join(t.TempDir(), "config.json")
		Require(t, WriteToConfigFile(configFile, `{"node":{"batch-poster":{"max-calldata-batch-size":23456}}}`))
		config, _, err := ParseNode(ctx, withURL(srv.URL, "--conf.file", configFile))
		Require(t, err)
		if config.Node.BatchPoster.MaxCalldataBatchSize != 23456 {
			Fail(t, "local config file should override url", config.Node.BatchPoster.MaxCalldataBatchSize)
		}
	})

	t.Run("command line overrides url", func(t *testing.T) {
		srv := newTestConfigServer(t, urlConfig)
		config, _, err := ParseNode(ctx, withURL(srv.URL, "--node.batch-poster.max-calldata-batch-size", "34567"))
		Require(t, err)
		if config.Node.BatchPoster.MaxCalldataBatchSize != 34567 {
			Fail(t, "command line should override url", config.Node.BatchPoster.MaxCalldataBatchSize)
		}
	})

	t.Run("url overrides chain defaults", func(t *testing.T) {
		srv := newTestConfigServer(t, `{"node":{"feed":{"input":{"url":["ws://127.0.0.1:1"]}}}}`)
		config, _, err := ParseNode(ctx, []string{"--persistent.chain", "/tmp/data", "--chain.id", "42170", "--conf.url", srv.URL})
		Require(t, err)
		if !reflect.DeepEqual(config.Node.Feed.Input.URL, []string{"ws://127.0.0.1:1"}) {
			Fail(t, "url should override chain defaults", config.Node.Feed.Input.URL)
		}
	})

	t.Run("conf.url in downloaded config is ignored", func(t *testing.T) {
		other := newTestConfigServer(t, `{}`)
		srv := newTestConfigServer(t, fmt.Sprintf(`{"conf":{"url":%q}}`, other.URL))
		config, _, err := ParseNode(ctx, withURL(srv.URL))
		Require(t, err)
		if config.Conf.URL != srv.URL || other.hits.Load() != 0 {
			Fail(t, "conf.url from downloaded config should be ignored", config.Conf.URL, other.hits.Load())
		}
	})

	t.Run("conf.url in local config file is rejected", func(t *testing.T) {
		srv := newTestConfigServer(t, `{}`)
		configFile := filepath.Join(t.TempDir(), "config.json")
		Require(t, WriteToConfigFile(configFile, fmt.Sprintf(`{"conf":{"url":%q}}`, srv.URL)))
		_, _, err := ParseNode(ctx, append(slices.Clone(baseArgs), "--conf.file", configFile))
		if err == nil || !strings.Contains(err.Error(), "conf.url must be set on the command line") {
			Fail(t, "expected conf.url in config file to be rejected, got:", err)
		}
		if srv.hits.Load() != 0 {
			Fail(t, "conf.url from config file should not be fetched")
		}
	})

	t.Run("version range in url config is enforced", func(t *testing.T) {
		srv := newTestConfigServer(t, `{"conf":{"max-version":"v3.9.8"}}`)
		version, err := nitroversion.New(nitroversion.Provenance{Tag: "v3.9.9", Timestamp: "2026-01-02T03:04:05Z"})
		Require(t, err)
		_, _, err = ParseNodeWithVersion(ctx, withURL(srv.URL), version)
		if !errors.Is(err, nitroversion.ErrUnsupportedVersion) {
			Fail(t, "expected unsupported version error, got:", err)
		}
	})

	t.Run("download failure is fatal", func(t *testing.T) {
		closed := httptest.NewServer(http.NotFoundHandler())
		closed.Close()
		failing := newTestConfigServer(t, "")
		failing.set(http.StatusInternalServerError, "")
		invalid := newTestConfigServer(t, `{"node":`)
		for _, url := range []string{closed.URL, failing.URL, invalid.URL} {
			_, _, err := ParseNode(ctx, withURL(url))
			if err == nil || !strings.Contains(err.Error(), "error loading config from URL") {
				Fail(t, "expected error loading config from", url, "got:", err)
			}
		}
	})

	t.Run("max size is enforced", func(t *testing.T) {
		srv := newTestConfigServer(t, urlConfig)
		_, _, err := ParseNode(ctx, withURL(srv.URL, "--conf.url-max-size", "10"))
		if err == nil || !strings.Contains(err.Error(), "larger than conf.url-max-size") {
			Fail(t, "expected config to exceed max size, got:", err)
		}
		_, _, err = ParseNode(ctx, withURL(srv.URL, "--conf.url-max-size", "0"))
		Require(t, err)
	})

	t.Run("timeout is enforced", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		t.Cleanup(func() {
			srv.CloseClientConnections()
			srv.Close()
		})
		_, _, err := ParseNode(ctx, withURL(srv.URL, "--conf.url-timeout", "50ms"))
		if err == nil || !strings.Contains(err.Error(), "context deadline exceeded") {
			Fail(t, "expected download to time out, got:", err)
		}
	})
}

func TestConfigURLMatchesConfigFile(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "config.json")
	Require(t, WriteToConfigFile(configFile, testInlineGenesisConfig))
	fileConfig, _, err := ParseNode(context.Background(), []string{"--conf.file", configFile})
	Require(t, err)

	srv := newTestConfigServer(t, testInlineGenesisConfig)
	urlConfig, _, err := ParseNode(context.Background(), []string{"--conf.url", srv.URL})
	Require(t, err)

	urlConfig.Conf = fileConfig.Conf
	if !reflect.DeepEqual(fileConfig, urlConfig) {
		changelog, err := diff.Diff(fileConfig, urlConfig)
		Require(t, err)
		Fail(t, "config from url differs from config file", changelog)
	}
}

func TestPeriodicReloadOfConfigURL(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelInfo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	batchSizeConfig := func(size int) string {
		return fmt.Sprintf(`{"node":{"batch-poster":{"max-calldata-batch-size":%d}}}`, size)
	}
	srv := newTestConfigServer(t, batchSizeConfig(1000))
	args := []string{"--persistent.chain", "/tmp/data", "--chain.id", "421613", "--conf.reload-interval", "20ms", "--conf.url", srv.URL}
	config, _, err := ParseNode(ctx, args)
	Require(t, err)

	liveConfig := genericconf.NewLiveConfig[*NodeConfig](args, config, func(ctx context.Context, args []string) (*NodeConfig, error) {
		nodeConfig, _, err := ParseNode(ctx, args)
		return nodeConfig, err
	})
	liveConfig.Start(ctx)
	t.Cleanup(liveConfig.StopAndWait)
	batchSizeIs := func(size int) func() bool {
		return func() bool { return liveConfig.Get().Node.BatchPoster.MaxCalldataBatchSize == size }
	}

	srv.set(http.StatusOK, batchSizeConfig(2000))
	require.Eventually(t, batchSizeIs(2000), 5*time.Second, 10*time.Millisecond)

	srv.set(http.StatusInternalServerError, "")
	hits := srv.hits.Load()
	require.Eventually(t, func() bool { return srv.hits.Load() >= hits+3 }, 5*time.Second, 10*time.Millisecond)
	require.True(t, batchSizeIs(2000)(), "failed download should keep the current config")
	require.True(t, logHandler.WasLoggedWithAttr("error parsing live config", "error", "error loading config from URL"))

	srv.set(http.StatusOK, batchSizeConfig(3000))
	require.Eventually(t, batchSizeIs(3000), 5*time.Second, 10*time.Millisecond)
}

func TestConfigURLReloadCancelledOnShutdown(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelInfo)
	var hang atomic.Bool
	hanging := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() {
			select {
			case hanging <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})

	args := []string{"--persistent.chain", "/tmp/data", "--chain.id", "421613", "--conf.reload-interval", "20ms", "--conf.url", srv.URL}
	config, _, err := ParseNode(context.Background(), args)
	Require(t, err)
	liveConfig := genericconf.NewLiveConfig[*NodeConfig](args, config, func(ctx context.Context, args []string) (*NodeConfig, error) {
		nodeConfig, _, err := ParseNode(ctx, args)
		return nodeConfig, err
	})
	liveConfig.Start(context.Background())

	hang.Store(true)
	select {
	case <-hanging:
	case <-time.After(5 * time.Second):
		Fail(t, "reload did not download the config")
	}
	start := time.Now()
	liveConfig.StopAndWait()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		Fail(t, "shutdown waited for the config download", elapsed)
	}
	if logHandler.WasLogged("error parsing live config") {
		Fail(t, "cancelled reload should not log a parse error")
	}
}

func WriteToConfigFile(path string, jsonConfig string) error {
	return os.WriteFile(path, []byte(jsonConfig), 0600)
}

func PollLiveConfigUntilEqual(liveConfig *genericconf.LiveConfig[*NodeConfig], expected *NodeConfig) bool {
	return PollLiveConfig(liveConfig, expected, true)
}
func PollLiveConfigUntilNotEqual(liveConfig *genericconf.LiveConfig[*NodeConfig], expected *NodeConfig) bool {
	return PollLiveConfig(liveConfig, expected, false)
}

func PollLiveConfig(liveConfig *genericconf.LiveConfig[*NodeConfig], expected *NodeConfig, equal bool) bool {
	for i := 0; i < 16; i++ {
		if reflect.DeepEqual(liveConfig.Get(), expected) == equal {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func Require(t *testing.T, err error, text ...interface{}) {
	t.Helper()
	testhelpers.RequireImpl(t, err, text...)
}

func Fail(t *testing.T, printables ...interface{}) {
	t.Helper()
	testhelpers.FailImpl(t, printables...)
}
