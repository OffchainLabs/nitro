// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestModuleSet_Get_CreatesEachPackageOnce(t *testing.T) {
	modules := moduleSet{}
	modules.get("rollupgen").addArtifact(HardHatArtifact{ContractName: "RollupCore"})
	modules.get("rollupgen").addArtifact(HardHatArtifact{ContractName: "RollupAdmin"})

	if len(modules) != 1 {
		t.Fatalf("modules = %d entries, want 1", len(modules))
	}
	want := []string{"RollupCore", "RollupAdmin"}
	if got := modules["rollupgen"].contractNames; !reflect.DeepEqual(got, want) {
		t.Fatalf("rollupgen contracts = %v, want %v added through both get() calls", got, want)
	}
}

func TestReadHardHatArtifact_ParsesNameABIAndBytecode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Bridge.json")
	writeFile(t, path, `{"_format":"hh-sol-artifact-1","contractName":"Bridge","sourceName":"src/bridge/Bridge.sol","abi":[{"type":"function","name":"f","inputs":[]}],"bytecode":"0x6080"}`)

	got := readHardHatArtifact(path)
	want := HardHatArtifact{
		Format:       "hh-sol-artifact-1",
		ContractName: "Bridge",
		SourceName:   "src/bridge/Bridge.sol",
		Abi:          []interface{}{map[string]interface{}{"type": "function", "name": "f", "inputs": []interface{}{}}},
		Bytecode:     "0x6080",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readHardHatArtifact() = %+v, want %+v", got, want)
	}
}

func TestReadFoundryArtifact_NamesContractFromFileAndFlattensBytecode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ArbSys.json")
	writeFile(t, path, `{"abi":[{"type":"function","name":"f","inputs":[]}],"bytecode":{"object":"0x6080","sourceMap":""}}`)

	got := readFoundryArtifact(path)
	want := HardHatArtifact{
		ContractName: "ArbSys",
		Abi:          []interface{}{map[string]interface{}{"type": "function", "name": "f", "inputs": []interface{}{}}},
		Bytecode:     "0x6080",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("readFoundryArtifact() = %+v, want %+v", got, want)
	}
}

func TestArtifactModule_NamesPackageAfterSourceDirectory(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "legacy contract",
			path: filepath.Join("/repo", "contracts-legacy", "build", "contracts", "src", "bridge", "Bridge.sol", "Bridge.json"),
			want: "bridge_legacy_gen",
		},
		{
			name: "legacy contract in hyphenated directory",
			path: filepath.Join("/repo", "contracts-legacy", "build", "contracts", "src", "express-lane-auction", "ExpressLaneAuction.sol", "ExpressLaneAuction.json"),
			want: "express_lane_auction_legacy_gen",
		},
		{
			name: "safe contract in a subdirectory",
			path: filepath.Join("/repo", "safe-smart-account", "build", "artifacts", "contracts", "base", "Executor.sol", "Executor.json"),
			want: "basegen",
		},
		{
			name: "safe contract at the top level",
			path: filepath.Join("/repo", "safe-smart-account", "build", "artifacts", "contracts", "Safe.sol", "Safe.json"),
			want: "contractsgen",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := artifactModule(tt.path); got != tt.want {
				t.Fatalf("artifactModule(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestSourceDir_ReturnsTheSolidityFilesDirectory(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{
			path: filepath.Join("/repo", "contracts", "build", "contracts", "src", "rollup", "RollupCore.sol", "RollupCore.json"),
			want: filepath.Join("/repo", "contracts", "build", "contracts", "src", "rollup"),
		},
		{
			path: filepath.Join("/repo", "contracts", "build", "contracts", "src", "rollup", "transition", "ITransition.sol", "ITransition.json"),
			want: filepath.Join("/repo", "contracts", "build", "contracts", "src", "rollup", "transition"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := sourceDir(tt.path); got != tt.want {
				t.Fatalf("sourceDir(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestSkipArtifact_SkipsDebugAndPrecompileArtifacts(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{path: filepath.Join("src", "bridge", "Bridge.sol", "Bridge.json"), want: false},
		{path: filepath.Join("src", "bridge", "Bridge.sol", "Bridge.dbg.json"), want: true},
		{path: filepath.Join("src", "precompiles", "ArbSys.sol", "ArbSys.json"), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := skipArtifact(tt.path); got != tt.want {
				t.Fatalf("skipArtifact(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func writeFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
