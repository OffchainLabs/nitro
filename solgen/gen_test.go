// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestCompareGenerations_VersionsDirectoryWhenContractsDiffer(t *testing.T) {
	tests := []struct {
		name      string
		dir       string
		olderABIs map[string]string
		newerABIs map[string]string
		want      []versionedDir
	}{
		{
			name:      "identical ABIs are shared",
			dir:       "bridge",
			olderABIs: map[string]string{"IBridge": `[{"type":"function","name":"submit","inputs":[]}]`},
			newerABIs: map[string]string{"IBridge": `[{"type":"function","name":"submit","inputs":[]}]`},
		},
		{
			name:      "formatting and key order only are shared",
			dir:       "bridge",
			olderABIs: map[string]string{"IBridge": `[{"type":"function","name":"submit","inputs":[]}]`},
			newerABIs: map[string]string{"IBridge": "[\n  {\n    \"name\": \"submit\",\n    \"type\": \"function\",\n    \"inputs\": []\n  }\n]"},
		},
		{
			name:      "reordered ABI entries are versioned",
			dir:       "bridge",
			olderABIs: map[string]string{"IBridge": `[{"type":"function","name":"a","inputs":[]},{"type":"function","name":"b","inputs":[]}]`},
			newerABIs: map[string]string{"IBridge": `[{"type":"function","name":"b","inputs":[]},{"type":"function","name":"a","inputs":[]}]`},
			want:      []versionedDir{{dir: "bridge", reason: "IBridge ABI differs between v3_2_0 and mel0"}},
		},
		{
			name: "changed ABI entry is versioned",
			dir:  "rollup",
			olderABIs: map[string]string{
				"RollupCore": `[{"type":"function","name":"confirm","inputs":[]}]`,
				"RollupUser": `[{"type":"function","name":"stake","inputs":[]}]`,
			},
			newerABIs: map[string]string{
				"RollupCore": `[{"type":"function","name":"confirm","inputs":[{"name":"root","type":"bytes32"}]}]`,
				"RollupUser": `[{"type":"function","name":"stake","inputs":[]}]`,
			},
			want: []versionedDir{{dir: "rollup", reason: "RollupCore ABI differs between v3_2_0 and mel0"}},
		},
		{
			name: "contract only in the older generation is versioned",
			dir:  "osp",
			olderABIs: map[string]string{
				"OneStepProver0":    `[{"type":"function","name":"prove","inputs":[]}]`,
				"OneStepProverHost": `[{"type":"function","name":"proveHost","inputs":[]}]`,
			},
			newerABIs: map[string]string{
				"OneStepProver0": `[{"type":"function","name":"prove","inputs":[]}]`,
			},
			want: []versionedDir{{dir: "osp", reason: "OneStepProverHost exists in v3_2_0 but not mel0"}},
		},
		{
			name:      "contract only in the newer generation is versioned",
			dir:       "rollup",
			olderABIs: map[string]string{},
			newerABIs: map[string]string{
				"IMELConfig": `[{"type":"function","name":"bridge","inputs":[]}]`,
			},
			want: []versionedDir{{dir: "rollup", reason: "IMELConfig exists in mel0 but not v3_2_0"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gens := []loadedGeneration{
				generationWith(t, "v3_2_0", tt.dir, tt.olderABIs),
				generationWith(t, "mel0", tt.dir, tt.newerABIs),
			}
			if got := compareGenerations(gens); !slices.Equal(got, tt.want) {
				t.Fatalf("compareGenerations() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCompareGenerations_ListsVersionedDirectoriesInOrder(t *testing.T) {
	abi := `[{"type":"function","name":"f","inputs":[]}]`
	changedABI := `[{"type":"function","name":"f","inputs":[{"name":"x","type":"uint256"}]}]`

	v3 := generationWith(t, "v3_2_0", "rollup", map[string]string{"RollupCore": abi})
	addContract(t, v3.artifacts, "bridge", "Bridge", abi)
	addContract(t, v3.artifacts, "osp", "OneStepProver0", abi)

	mel0 := generationWith(t, "mel0", "rollup", map[string]string{"RollupCore": changedABI})
	addContract(t, mel0.artifacts, "bridge", "Bridge", abi)
	addContract(t, mel0.artifacts, "osp", "OneStepProver0", changedABI)

	got := compareGenerations([]loadedGeneration{v3, mel0})
	want := []versionedDir{
		{dir: "osp", reason: "OneStepProver0 ABI differs between v3_2_0 and mel0"},
		{dir: "rollup", reason: "RollupCore ABI differs between v3_2_0 and mel0"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("compareGenerations() = %+v, want %+v", got, want)
	}
}

func TestCompareGenerations_VersionsNestedDirectoryPresentInOneGeneration(t *testing.T) {
	abi := `[{"type":"function","name":"f","inputs":[]}]`
	v3 := generationWith(t, "v3_2_0", "rollup", map[string]string{"RollupCore": abi})
	mel0 := generationWith(t, "mel0", "rollup", map[string]string{"RollupCore": abi})
	addContract(t, mel0.artifacts, "rollup/transition", "IRollupCoreTransition", abi)

	got := compareGenerations([]loadedGeneration{v3, mel0})
	want := []versionedDir{{dir: "rollup/transition", reason: "IRollupCoreTransition exists in mel0 but not v3_2_0"}}
	if !slices.Equal(got, want) {
		t.Fatalf("compareGenerations() = %+v, want %+v", got, want)
	}
}

func TestCompareGenerations_SharesNestedDirectoryWithEqualABIs(t *testing.T) {
	abi := `[{"type":"function","name":"f","inputs":[]}]`
	v3 := generationWith(t, "v3_2_0", "challengeV2/libraries", map[string]string{"MerkleTreeLib": abi})
	mel0 := generationWith(t, "mel0", "challengeV2/libraries", map[string]string{"MerkleTreeLib": abi})

	if got := compareGenerations([]loadedGeneration{v3, mel0}); got != nil {
		t.Fatalf("compareGenerations() = %+v, want nil", got)
	}
}

func TestCompareGenerations_SharesEveryDirectoryWithOneGeneration(t *testing.T) {
	only := generationWith(t, "mel0", "rollup", map[string]string{"RollupCore": `[{"type":"function","name":"f","inputs":[]}]`})

	if got := compareGenerations([]loadedGeneration{only}); got != nil {
		t.Fatalf("compareGenerations() = %+v, want nil", got)
	}
}

func TestCompareGenerations_SharesDirectoryWhenOnlyBytecodeDiffers(t *testing.T) {
	v3 := generationOf("v3_2_0", map[string][]string{"bridge": {"Bridge"}})
	mel0 := generationOf("mel0", map[string][]string{"bridge": {"Bridge"}})
	if got := compareGenerations([]loadedGeneration{v3, mel0}); got != nil {
		t.Fatalf("compareGenerations() = %+v, want none", got)
	}
}

func TestCompareGenerations_NamesTheAdjacentGenerationsThatDiffer(t *testing.T) {
	abi := `[{"type":"function","name":"f","inputs":[]}]`
	changedABI := `[{"type":"function","name":"f","inputs":[{"name":"x","type":"uint256"}]}]`
	gens := []loadedGeneration{
		generationWith(t, "v3_2_0", "rollup", map[string]string{"RollupCore": abi}),
		generationWith(t, "mel0", "rollup", map[string]string{"RollupCore": abi}),
		generationWith(t, "mel1", "rollup", map[string]string{"RollupCore": changedABI}),
	}

	got := compareGenerations(gens)

	want := []versionedDir{{dir: "rollup", reason: "RollupCore ABI differs between mel0 and mel1"}}
	if !slices.Equal(got, want) {
		t.Fatalf("compareGenerations() = %+v, want %+v", got, want)
	}
}

func TestAssignModules_EmitsSharedDirectoriesFromCurrentAndVersionedDirectoriesPerGeneration(t *testing.T) {
	gens := []loadedGeneration{
		generationOf("v3_2_0", map[string][]string{
			"bridge": {"Bridge"},
			"rollup": {"RollupCore", "RollupAdmin"},
		}),
		generationOf("mel0", map[string][]string{
			"bridge":            {"Bridge"},
			"rollup":            {"RollupCore", "RollupAdmin"},
			"rollup/transition": {"ITransition"},
		}),
	}
	versioned := map[string]bool{"rollup": true, "rollup/transition": true}
	tests := []struct {
		current string
		// Package -> its contracts, each written "<contract>@<generation it was taken from>"
		want map[string][]string
	}{
		{
			current: "v3_2_0",
			want: map[string][]string{
				"bridgegen":                 {"Bridge@v3_2_0"},
				"v3_2_0/rollupgen":          {"RollupAdmin@v3_2_0", "RollupCore@v3_2_0"},
				"mel0/rollupgen":            {"RollupAdmin@mel0", "RollupCore@mel0"},
				"mel0/rollup_transitiongen": {"ITransition@mel0"},
			},
		},
		{
			current: "mel0",
			want: map[string][]string{
				"bridgegen":                 {"Bridge@mel0"},
				"v3_2_0/rollupgen":          {"RollupAdmin@v3_2_0", "RollupCore@v3_2_0"},
				"mel0/rollupgen":            {"RollupAdmin@mel0", "RollupCore@mel0"},
				"mel0/rollup_transitiongen": {"ITransition@mel0"},
			},
		},
	}
	for _, tt := range tests {
		t.Run("current "+tt.current, func(t *testing.T) {
			// generationOf stores the generation name as each contract's bytecode,
			// and moduleContents prints that bytecode after the @
			got := moduleContents(assignModules(gens, tt.current, versioned))
			if !maps.EqualFunc(got, tt.want, slices.Equal[[]string]) {
				t.Fatalf("assignModules() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestModulePath_NamesTheGenerationOnlyForVersionedDirectories(t *testing.T) {
	versioned := map[string]bool{"rollup": true}
	tests := []struct {
		dir  string
		want string
	}{
		{dir: "rollup", want: filepath.Join("mel0", "rollupgen")},
		{dir: "node-interface", want: "node_interfacegen"},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			if got := modulePath(tt.dir, "mel0", versioned); got != tt.want {
				t.Fatalf("modulePath(%q) = %q, want %q", tt.dir, got, tt.want)
			}
		})
	}
}

func TestLoadGeneration_ParsesEveryArtifactBySourceDirectory(t *testing.T) {
	parent := t.TempDir()
	src := filepath.Join(parent, "contracts", "build", "contracts", "src")
	abi := `[{"inputs":[],"name":"f","type":"function"}]` // already canonical: sorted keys, no whitespace
	writeFile(t, filepath.Join(src, "rollup", "RollupCore.sol", "RollupCore.json"), `{"contractName":"RollupCore","abi":`+abi+`,"bytecode":"0x01"}`)
	writeFile(t, filepath.Join(src, "rollup", "RollupCore.sol", "RollupCore.dbg.json"), `{}`)
	writeFile(t, filepath.Join(src, "rollup", "transition", "deep", "ITransition.sol", "ITransition.json"), `{"contractName":"ITransition","abi":`+abi+`,"bytecode":""}`)
	writeFile(t, filepath.Join(src, "precompiles", "ArbSys.sol", "ArbSys.json"), `{"contractName":"ArbSys","abi":`+abi+`,"bytecode":""}`)
	writeFile(t, filepath.Join(src, "rollup", "build-info.json"), `{}`)

	got, err := loadGeneration(parent, generation{Name: "mel0", Checkout: "contracts"})

	if err != nil {
		t.Fatalf("loadGeneration() error = %v", err)
	}
	if got.generation != (generation{Name: "mel0", Checkout: "contracts"}) {
		t.Fatalf("loadGeneration() generation = %+v", got.generation)
	}
	wantNames := map[string][]string{
		"rollup":                 {"RollupCore"},
		"rollup/transition/deep": {"ITransition"},
	}
	if gotNames := contractNames(got.artifacts); !maps.EqualFunc(gotNames, wantNames, slices.Equal[[]string]) {
		t.Fatalf("loadGeneration() contracts = %v, want %v", gotNames, wantNames)
	}
	rollupCore := got.artifacts["rollup"]["RollupCore"]
	if rollupCore.Bytecode != "0x01" || rollupCore.abi != abi {
		t.Fatalf("loadGeneration() RollupCore = %+v, want bytecode 0x01 and abi %s", rollupCore, abi)
	}
}

func TestLoadGeneration_RejectsDuplicateContractNameInOneDirectory(t *testing.T) {
	parent := t.TempDir()
	src := filepath.Join(parent, "contracts", "build", "contracts", "src")
	abi := `[{"inputs":[],"name":"f","type":"function"}]`
	writeFile(t, filepath.Join(src, "rollup", "Admin.sol", "Shared.json"), `{"contractName":"Shared","abi":`+abi+`,"bytecode":""}`)
	writeFile(t, filepath.Join(src, "rollup", "User.sol", "Shared.json"), `{"contractName":"Shared","abi":`+abi+`,"bytecode":""}`)

	_, err := loadGeneration(parent, generation{Name: "mel0", Checkout: "contracts"})

	if !errors.Is(err, errDuplicateContract) {
		t.Fatalf("loadGeneration() error = %v, want %v", err, errDuplicateContract)
	}
	if !strings.Contains(err.Error(), "Shared") || !strings.Contains(err.Error(), "rollup") {
		t.Fatalf("loadGeneration() error = %q, want the contract and directory named", err)
	}
}

func TestLoadGeneration_FailsOnMissingBuildTree(t *testing.T) {
	_, err := loadGeneration(t.TempDir(), generation{Name: "mel0", Checkout: "contracts-mel0"})

	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("loadGeneration() error = %v, want %v", err, fs.ErrNotExist)
	}
}

func TestLoadGeneration_FailsOnBuildTreeWithoutArtifacts(t *testing.T) {
	parent := t.TempDir()
	writeFile(t, filepath.Join(parent, "contracts-mel0", "build", "contracts", "src", "rollup", "RollupCore.sol", "RollupCore.dbg.json"), `{}`)

	_, err := loadGeneration(parent, generation{Name: "mel0", Checkout: "contracts-mel0"})

	if !errors.Is(err, errNoArtifacts) {
		t.Fatalf("loadGeneration() error = %v, want %v", err, errNoArtifacts)
	}
}

func TestModuleName_ReplacesSeparatorsAndAppendsGen(t *testing.T) {
	tests := []struct {
		srcDir string
		want   string
	}{
		{srcDir: "rollup", want: "rollupgen"},
		{srcDir: "rollup/transition", want: "rollup_transitiongen"},
		{srcDir: "express-lane-auction", want: "express_lane_auctiongen"},
	}
	for _, tt := range tests {
		t.Run(tt.srcDir, func(t *testing.T) {
			if got := moduleName(tt.srcDir); got != tt.want {
				t.Fatalf("moduleName(%q) = %q, want %q", tt.srcDir, got, tt.want)
			}
		})
	}
}

func TestGenerationManifest_Validate_RejectsMalformedManifests(t *testing.T) {
	v3 := generation{Name: "v3_2_0", Checkout: "contracts"}
	mel0 := generation{Name: "mel0", Checkout: "contracts-mel0"}
	tests := []struct {
		name     string
		manifest generationManifest
		want     error
	}{
		{
			name:     "no generations",
			manifest: generationManifest{Current: "v3_2_0"},
			want:     errNoGenerations,
		},
		{
			name:     "generation without a name",
			manifest: generationManifest{Current: "v3_2_0", Generations: []generation{v3, {Checkout: "contracts-mel0"}}},
			want:     errIncompleteGeneration,
		},
		{
			name:     "generation without a checkout",
			manifest: generationManifest{Current: "v3_2_0", Generations: []generation{v3, {Name: "mel0"}}},
			want:     errIncompleteGeneration,
		},
		{
			name:     "duplicate name",
			manifest: generationManifest{Current: "v3_2_0", Generations: []generation{v3, {Name: "v3_2_0", Checkout: "contracts-mel0"}}},
			want:     errDuplicateGeneration,
		},
		{
			name:     "duplicate checkout",
			manifest: generationManifest{Current: "v3_2_0", Generations: []generation{v3, {Name: "mel0", Checkout: "contracts"}}},
			want:     errDuplicateCheckout,
		},
		{
			name:     "unknown current",
			manifest: generationManifest{Current: "mel1", Generations: []generation{v3, mel0}},
			want:     errUnknownCurrent,
		},
		{
			name:     "no current",
			manifest: generationManifest{Generations: []generation{v3, mel0}},
			want:     errUnknownCurrent,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, got := tt.manifest.validate(); !errors.Is(got, tt.want) {
				t.Fatalf("validate() error = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerationManifest_Validate_ReturnsCurrentGeneration(t *testing.T) {
	v3 := generation{Name: "v3_2_0", Checkout: "contracts"}
	mel0 := generation{Name: "mel0", Checkout: "contracts-mel0"}
	manifest := generationManifest{Current: "mel0", Generations: []generation{v3, mel0}}

	got, err := manifest.validate()

	if err != nil {
		t.Fatalf("validate() error = %v", err)
	}
	if got != mel0 {
		t.Fatalf("validate() = %+v, want %+v", got, mel0)
	}
}

func TestParseManifest_RejectsUnknownKey(t *testing.T) {
	data := `{"currentGeneration":"v3_2_0","generations":[{"name":"v3_2_0","checkout":"contracts"}]}`

	_, _, err := parseManifest([]byte(data))

	if err == nil || !strings.Contains(err.Error(), `unknown field "currentGeneration"`) {
		t.Fatalf("parseManifest() error = %v, want the unknown field named", err)
	}
}

func TestParseManifest_CheckedInManifest_ListsExistingCheckouts(t *testing.T) {
	data, err := os.ReadFile("generations.json")
	if err != nil {
		t.Fatal(err)
	}

	manifest, _, err := parseManifest(data)

	if err != nil {
		t.Fatalf("parseManifest(generations.json) error = %v", err)
	}
	for _, gen := range manifest.Generations {
		if info, err := os.Stat(filepath.Join("..", gen.Checkout)); err != nil || !info.IsDir() {
			t.Errorf("checkout %s of generation %s is not a directory at the repository root: %v", gen.Checkout, gen.Name, err)
		}
	}
}

func TestModuleSet_Get_CreatesEachPackageOnce(t *testing.T) {
	modules := moduleSet{}
	modules.get("rollupgen").addArtifact(HardHatArtifact{ContractName: "RollupCore"})
	modules.get("rollupgen").addArtifact(HardHatArtifact{ContractName: "RollupAdmin"})

	if len(modules) != 1 {
		t.Fatalf("modules = %d entries, want 1", len(modules))
	}
	want := []string{"RollupCore", "RollupAdmin"}
	if got, _, _ := modules["rollupgen"].bindInputs(); !slices.Equal(got, want) {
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
		{path: filepath.Join("contracts-precompiles", "src", "bridge", "Bridge.sol", "Bridge.json"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if got := skipArtifact(tt.path); got != tt.want {
				t.Fatalf("skipArtifact(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

func generationWith(t *testing.T, genName string, dir string, abiByContract map[string]string) loadedGeneration {
	t.Helper()
	gen := loadedGeneration{generation: generation{Name: genName}, artifacts: artifactsByDir{dir: contracts{}}}
	for contractName, abi := range abiByContract {
		addContract(t, gen.artifacts, dir, contractName, abi)
	}
	return gen
}

func addContract(t *testing.T, artifacts artifactsByDir, dir string, contractName string, abi string) {
	t.Helper()
	var parsed []interface{}
	if err := json.Unmarshal([]byte(abi), &parsed); err != nil {
		t.Fatalf("parse ABI of %s/%s: %v", dir, contractName, err)
	}
	if err := artifacts.add(dir, newContract(HardHatArtifact{ContractName: contractName, Abi: parsed})); err != nil {
		t.Fatal(err)
	}
}

// Each contract's bytecode is the generation name.
func generationOf(genName string, contractNamesByDir map[string][]string) loadedGeneration {
	gen := loadedGeneration{generation: generation{Name: genName}, artifacts: artifactsByDir{}}
	for dir, contractNames := range contractNamesByDir {
		gen.artifacts[dir] = contracts{}
		for _, contractName := range contractNames {
			gen.artifacts[dir][contractName] = contract{HardHatArtifact: HardHatArtifact{ContractName: contractName, Bytecode: genName}}
		}
	}
	return gen
}

func moduleContents(modules moduleSet) map[string][]string {
	contents := map[string][]string{}
	for pkgDir, module := range modules {
		for _, c := range module.contracts {
			contents[pkgDir] = append(contents[pkgDir], c.ContractName+"@"+c.Bytecode)
		}
	}
	return contents
}

func contractNames(artifacts artifactsByDir) map[string][]string {
	names := map[string][]string{}
	for dir, dirContracts := range artifacts {
		names[dir] = slices.Sorted(maps.Keys(dirContracts))
	}
	return names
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
