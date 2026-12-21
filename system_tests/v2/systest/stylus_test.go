// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/core/state"

	"github.com/offchainlabs/nitro/arbcompress"
	"github.com/offchainlabs/nitro/arbos/programs"
)

func TestReadWasmRoundTrips(t *testing.T) {
	for _, file := range []string{RustProgram("multicall"), WatProgram("add")} {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		want, err := programs.Wat2Wasm(source)
		if err != nil {
			t.Fatal(err)
		}
		code, err := readWasm(file)
		if err != nil {
			t.Fatalf("readWasm(%s): %v", file, err)
		}
		compressed, dict, err := state.StripStylusPrefix(code)
		if err != nil {
			t.Fatalf("readWasm(%s): %v", file, err)
		}
		got, err := arbcompress.DecompressWithDictionary(compressed, len(want), arbcompress.Dictionary(dict))
		if err != nil {
			t.Fatalf("decompress readWasm(%s): %v", file, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("readWasm(%s) does not decompress to the program's wasm", file)
		}
	}
}

func TestReadWasmMissingFileNamesBuildTarget(t *testing.T) {
	_, err := readWasm(RustProgram("no-such-program"))
	if err == nil || !strings.Contains(err.Error(), "make test-go-deps") {
		t.Fatalf("want an error naming make test-go-deps, got %v", err)
	}
}
