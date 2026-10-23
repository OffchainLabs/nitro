// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi/abigen"
)

type HardHatArtifact struct {
	Format       string        `json:"_format"`
	ContractName string        `json:"contractName"`
	SourceName   string        `json:"sourceName"`
	Abi          []interface{} `json:"abi"`
	Bytecode     string        `json:"bytecode"`
}

type FoundryBytecode struct {
	Object string `json:"object"`
}

type FoundryArtifact struct {
	Abi      []interface{}   `json:"abi"`
	Bytecode FoundryBytecode `json:"bytecode"`
}

type moduleInfo struct {
	contractNames []string
	abis          []string
	bytecodes     []string
}

// moduleSet is keyed by package directory under solgen/go.
type moduleSet map[string]*moduleInfo

func (m moduleSet) get(dir string) *moduleInfo {
	if m[dir] == nil {
		m[dir] = &moduleInfo{}
	}
	return m[dir]
}

func (m *moduleInfo) addArtifact(artifact HardHatArtifact) {
	abi, err := json.Marshal(artifact.Abi)
	if err != nil {
		log.Fatal(err)
	}
	m.contractNames = append(m.contractNames, artifact.ContractName)
	m.abis = append(m.abis, string(abi))
	m.bytecodes = append(m.bytecodes, artifact.Bytecode)
}

func (m *moduleInfo) exportABIs(dest string) {
	for i, name := range m.contractNames {
		path := filepath.Join(dest, name+".abi")
		abi := m.abis[i] + "\n"

		// #nosec G306
		err := os.WriteFile(path, []byte(abi), 0o644)
		if err != nil {
			log.Fatal(err)
		}
	}
}

// generationManifest is the format of solgen/generations.json.
type generationManifest struct {
	Current     string       `json:"current"`
	Generations []generation `json:"generations"`
}

type generation struct {
	Name     string `json:"name"`
	Checkout string `json:"checkout"`
}

func main() {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		log.Fatal("bad path")
	}
	root := filepath.Dir(filename)
	parent := filepath.Dir(root)
	_, current := readManifest(filepath.Join(root, "generations.json"))

	hardHatPaths := slices.Concat(
		glob(filepath.Join(parent, current.Checkout, "build", "contracts", "src", "*", "*.sol", "*.json")),
		glob(filepath.Join(parent, "contracts-legacy", "build", "contracts", "src", "*", "*.sol", "*.json")),
		glob(filepath.Join(parent, "safe-smart-account", "build", "artifacts", "contracts", "*", "*.sol", "*.json")),
		glob(filepath.Join(parent, "safe-smart-account", "build", "artifacts", "contracts", "*.sol", "*.json")),
	)
	modules := moduleSet{}
	for _, path := range hardHatPaths {
		if !skipArtifact(path) {
			modules.get(artifactModule(path)).addArtifact(readHardHatArtifact(path))
		}
	}

	yul := modules.get("yulgen")
	addFoundryArtifacts(yul, filepath.Join(parent, current.Checkout, "out", "*", "*.yul", "*.json"))
	addFoundryArtifacts(yul, filepath.Join(parent, "contracts-local", "out", "gas-dimensions-yul", "*.yul", "*.json"))
	addFoundryArtifacts(modules.get("gas_dimensionsgen"), filepath.Join(parent, "contracts-local", "out", "gas-dimensions", "*.sol", "*.json"))
	addFoundryArtifacts(modules.get("localgen"), filepath.Join(parent, "contracts-local", "out", "src", "*.sol", "*.json"))
	addFoundryArtifacts(modules.get("precompilesgen"), filepath.Join(parent, "contracts-local", "out", "precompiles", "*.sol", "*.json"))

	// The upgrade executor is not compiled locally but imported from the nitro-contracts dependencies
	upgExecutorPath := filepath.Join(parent, current.Checkout, "node_modules", "@offchainlabs", "upgrade-executor", "build", "contracts", "src", "UpgradeExecutor.sol", "UpgradeExecutor.json")
	if _, err := os.Stat(upgExecutorPath); os.IsNotExist(err) {
		fmt.Println("skipping upgrade_executorgen: no artifact at", upgExecutorPath)
	} else {
		modules.get("upgrade_executorgen").addArtifact(readHardHatArtifact(upgExecutorPath))
	}

	for module, info := range modules {
		code, err := abigen.Bind(
			info.contractNames,
			info.abis,
			info.bytecodes,
			nil,
			module,
			nil,
			nil,
		)
		if err != nil {
			log.Fatal(err)
		}

		folder := filepath.Join(root, "go", module)

		err = os.MkdirAll(folder, 0o755)
		if err != nil {
			log.Fatal(err)
		}

		/*
			#nosec G306
			This file contains no private information so the permissions can be lenient
		*/
		err = os.WriteFile(filepath.Join(folder, module+".go"), []byte(code), 0o644)
		if err != nil {
			log.Fatal(err)
		}
	}

	fmt.Println("successfully generated go abi files")

	blockscout := filepath.Join(parent, "nitro-testnode", "blockscout", "init", "data")
	if _, err := os.Stat(blockscout); err != nil {
		fmt.Println("skipping abi export since blockscout is not present")
	} else {
		modules["precompilesgen"].exportABIs(blockscout)
		modules["node_interfacegen"].exportABIs(blockscout)
		fmt.Println("successfully exported abi files")
	}
}

var (
	errNoGenerations        = errors.New("lists no generations")
	errIncompleteGeneration = errors.New("lists a generation without a name or checkout")
	errDuplicateGeneration  = errors.New("lists a generation twice")
	errDuplicateCheckout    = errors.New("lists a checkout twice")
	errUnknownCurrent       = errors.New("names a current generation that is not listed")
)

func readManifest(path string) (generationManifest, generation) {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal("could not read ", path, ": ", err)
	}
	manifest, current, err := parseManifest(data)
	if err != nil {
		log.Fatal("generations manifest ", path, ": ", err)
	}
	return manifest, current
}

func parseManifest(data []byte) (generationManifest, generation, error) {
	var manifest generationManifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return generationManifest{}, generation{}, err
	}
	current, err := manifest.validate()
	if err != nil {
		return generationManifest{}, generation{}, err
	}
	return manifest, current, nil
}

// validate returns the current generation.
func (m generationManifest) validate() (generation, error) {
	if len(m.Generations) == 0 {
		return generation{}, errNoGenerations
	}
	names := map[string]bool{}
	checkouts := map[string]bool{}
	for _, gen := range m.Generations {
		if gen.Name == "" || gen.Checkout == "" {
			return generation{}, fmt.Errorf("%w: %+v", errIncompleteGeneration, gen)
		}
		if names[gen.Name] {
			return generation{}, fmt.Errorf("%w: %q", errDuplicateGeneration, gen.Name)
		}
		if checkouts[gen.Checkout] {
			return generation{}, fmt.Errorf("%w: %q", errDuplicateCheckout, gen.Checkout)
		}
		names[gen.Name] = true
		checkouts[gen.Checkout] = true
	}
	i := slices.IndexFunc(m.Generations, func(g generation) bool { return g.Name == m.Current })
	if i < 0 {
		return generation{}, fmt.Errorf("%w: %q", errUnknownCurrent, m.Current)
	}
	return m.Generations[i], nil
}

// Precompile bindings come from contracts-local.
func skipArtifact(path string) bool {
	return strings.Contains(path, ".dbg.json") || strings.Contains(path, "precompiles")
}

// HardHat writes artifacts to .../<dir>/<File>.sol/<Contract>.json.
func sourceDir(artifact string) string {
	return filepath.Dir(filepath.Dir(artifact))
}

func glob(pattern string) []string {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		log.Fatal(err)
	}
	return matches
}

func readJSON(path string, v any) {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatal("could not read ", path, ": ", err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		log.Fatal("failed to parse ", path, ": ", err)
	}
}

func readHardHatArtifact(path string) HardHatArtifact {
	var artifact HardHatArtifact
	readJSON(path, &artifact)
	return artifact
}

// A Foundry artifact has no contract name, so the name comes from the file name.
func readFoundryArtifact(path string) HardHatArtifact {
	var artifact FoundryArtifact
	readJSON(path, &artifact)
	return HardHatArtifact{
		ContractName: strings.TrimSuffix(filepath.Base(path), ".json"),
		Abi:          artifact.Abi,
		Bytecode:     artifact.Bytecode.Object,
	}
}

func addFoundryArtifacts(module *moduleInfo, pattern string) {
	for _, path := range glob(pattern) {
		module.addArtifact(readFoundryArtifact(path))
	}
}

func artifactModule(path string) string {
	module := strings.ReplaceAll(filepath.Base(sourceDir(path)), "-", "_")
	if strings.Contains(path, "contracts-legacy") {
		module += "_legacy_"
	}
	return module + "gen"
}
