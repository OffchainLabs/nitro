// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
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
	contracts []contract
}

// moduleSet is keyed by package directory under solgen/go, such as "mel0/rollupgen".
type moduleSet map[string]*moduleInfo

func (m moduleSet) get(dir string) *moduleInfo {
	if m[dir] == nil {
		m[dir] = &moduleInfo{}
	}
	return m[dir]
}

func (m moduleSet) mustGet(dir string) *moduleInfo {
	if m[dir] == nil {
		log.Fatal("no generated package at solgen/go/", dir)
	}
	return m[dir]
}

func (m *moduleInfo) addArtifact(artifact HardHatArtifact) {
	m.add(newContract(artifact))
}

func (m *moduleInfo) addContracts(cs contracts) {
	for _, name := range slices.Sorted(maps.Keys(cs)) {
		m.add(cs[name])
	}
}

func (m *moduleInfo) add(c contract) {
	m.contracts = append(m.contracts, c)
}

func (m *moduleInfo) bindInputs() (names, abis, bytecodes []string) {
	for _, c := range m.contracts {
		names = append(names, c.ContractName)
		abis = append(abis, c.abi)
		bytecodes = append(bytecodes, c.Bytecode)
	}
	return names, abis, bytecodes
}

func (m *moduleInfo) exportABIs(dest string) {
	for _, c := range m.contracts {
		path := filepath.Join(dest, c.ContractName+".abi")
		abi := c.abi + "\n"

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
	manifest, current := readManifest(filepath.Join(root, "generations.json"))
	gens := make([]loadedGeneration, len(manifest.Generations))
	for i, gen := range manifest.Generations {
		var err error
		if gens[i], err = loadGeneration(parent, gen); err != nil {
			log.Fatal("could not load generation ", gen.Name, ": ", err)
		}
	}

	versioned := map[string]bool{}
	for _, v := range compareGenerations(gens) {
		fmt.Printf("versioning src/%s: %s\n", v.dir, v.reason)
		versioned[v.dir] = true
	}
	modules := assignModules(gens, current.Name, versioned)

	legacyPaths := slices.Concat(
		glob(filepath.Join(parent, "contracts-legacy", "build", "contracts", "src", "*", "*.sol", "*.json")),
		glob(filepath.Join(parent, "safe-smart-account", "build", "artifacts", "contracts", "*", "*.sol", "*.json")),
		glob(filepath.Join(parent, "safe-smart-account", "build", "artifacts", "contracts", "*.sol", "*.json")),
	)
	for _, path := range legacyPaths {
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

	for dir, info := range modules {
		pkg := filepath.Base(dir)
		names, abis, bytecodes := info.bindInputs()
		code, err := abigen.Bind(
			names,
			abis,
			bytecodes,
			nil,
			pkg,
			nil,
			nil,
		)
		if err != nil {
			log.Fatal("binding solgen/go/", dir, ": ", err)
		}

		folder := filepath.Join(root, "go", dir)

		err = os.MkdirAll(folder, 0o755)
		if err != nil {
			log.Fatal(err)
		}

		/*
			#nosec G306
			This file contains no private information so the permissions can be lenient
		*/
		err = os.WriteFile(filepath.Join(folder, pkg+".go"), []byte(code), 0o644)
		if err != nil {
			log.Fatal(err)
		}
	}

	fmt.Println("successfully generated go abi files")

	blockscout := filepath.Join(parent, "nitro-testnode", "blockscout", "init", "data")
	if _, err := os.Stat(blockscout); err != nil {
		fmt.Println("skipping abi export since blockscout is not present")
	} else {
		modules.mustGet("precompilesgen").exportABIs(blockscout)
		modules.mustGet(modulePath("node-interface", current.Name, versioned)).exportABIs(blockscout)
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

type contract struct {
	HardHatArtifact
	abi string // canonical JSON, see newContract
}

type contracts map[string]contract       // contract name -> contract
type artifactsByDir map[string]contracts // source directory -> its contracts

var errDuplicateContract = errors.New("duplicate contract name")

// A name must be unique within dir: abigen keys a package's contracts by name.
func (a artifactsByDir) add(dir string, c contract) error {
	if a[dir] == nil {
		a[dir] = contracts{}
	}
	if _, exists := a[dir][c.ContractName]; exists {
		return fmt.Errorf("%w: %s in src/%s", errDuplicateContract, c.ContractName, dir)
	}
	a[dir][c.ContractName] = c
	return nil
}

type loadedGeneration struct {
	generation
	artifacts artifactsByDir
}

type versionedDir struct {
	dir    string
	reason string
}

// Re-encoding sorts object keys and drops whitespace, so only content and array
// order count as an ABI difference.
func newContract(artifact HardHatArtifact) contract {
	abi, err := json.Marshal(artifact.Abi)
	if err != nil {
		log.Fatal(err)
	}
	return contract{HardHatArtifact: artifact, abi: string(abi)}
}

var errNoArtifacts = errors.New("no contract artifacts")

func loadGeneration(parent string, gen generation) (loadedGeneration, error) {
	src := filepath.Join(parent, gen.Checkout, "build", "contracts", "src")
	artifacts := artifactsByDir{}
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".json") || !strings.HasSuffix(filepath.Dir(path), ".sol") || skipArtifact(path) {
			return nil
		}
		dir, err := filepath.Rel(src, sourceDir(path))
		if err != nil {
			return err
		}
		return artifacts.add(filepath.ToSlash(dir), newContract(readHardHatArtifact(path)))
	})
	if err != nil {
		return loadedGeneration{}, err
	}
	if len(artifacts) == 0 {
		return loadedGeneration{}, fmt.Errorf("%w under %s", errNoArtifacts, src)
	}
	return loadedGeneration{generation: gen, artifacts: artifacts}, nil
}

func compareGenerations(gens []loadedGeneration) []versionedDir {
	dirs := map[string]bool{}
	for _, gen := range gens {
		for dir := range gen.artifacts {
			dirs[dir] = true
		}
	}
	var versioned []versionedDir
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		if reason, differs := dirDiffers(dir, gens); differs {
			versioned = append(versioned, versionedDir{dir: dir, reason: reason})
		}
	}
	return versioned
}

// Any two generations differ only if two adjacent ones do, so the manifest order
// changes only the reason, not the result.
func dirDiffers(dir string, gens []loadedGeneration) (string, bool) {
	names := map[string]bool{}
	for _, gen := range gens {
		for name := range gen.artifacts[dir] {
			names[name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		for i := 1; i < len(gens); i++ {
			prev, inPrev := gens[i-1].artifacts[dir][name]
			cur, inCur := gens[i].artifacts[dir][name]
			switch {
			case inPrev && !inCur:
				return fmt.Sprintf("%s exists in %s but not %s", name, gens[i-1].Name, gens[i].Name), true
			case !inPrev && inCur:
				return fmt.Sprintf("%s exists in %s but not %s", name, gens[i].Name, gens[i-1].Name), true
			case prev.abi != cur.abi:
				return fmt.Sprintf("%s ABI differs between %s and %s", name, gens[i-1].Name, gens[i].Name), true
			}
		}
	}
	return "", false
}

// Bytecode is not compared, so a shared package's deploy functions deploy the
// current generation's contracts.
func assignModules(gens []loadedGeneration, current string, versioned map[string]bool) moduleSet {
	modules := moduleSet{}
	for _, gen := range gens {
		for _, dir := range slices.Sorted(maps.Keys(gen.artifacts)) {
			if versioned[dir] || gen.Name == current {
				modules.get(modulePath(dir, gen.Name, versioned)).addContracts(gen.artifacts[dir])
			}
		}
	}
	return modules
}

func modulePath(dir string, gen string, versioned map[string]bool) string {
	if versioned[dir] {
		return filepath.Join(gen, moduleName(dir))
	}
	return moduleName(dir)
}

// Precompile bindings come from contracts-local.
func skipArtifact(path string) bool {
	return strings.HasSuffix(path, ".dbg.json") || filepath.Base(sourceDir(path)) == "precompiles"
}

func moduleName(srcDir string) string {
	return strings.NewReplacer("-", "_", "/", "_").Replace(srcDir) + "gen"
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
