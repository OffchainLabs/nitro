// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package precompiles

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/core/vm"
)

func TestContextBurn(t *testing.T) {
	// Start with 1000 gas available
	ctx := Context{
		gasSupplied: 1_000,
	}
	if got, want := ctx.GasLeft(), uint64(1000); got != want {
		t.Errorf("wrong gas left: got %v, want %v", got, want)
	}
	if got, want := ctx.Burned(), uint64(0); got != want {
		t.Errorf("wrong gas burned: got %v, want %v", got, want)
	}

	// Burn 700
	if err := ctx.Burn(700); err != nil {
		t.Errorf("unexpected error from burn: %v", err)
	}
	if got, want := ctx.GasLeft(), uint64(300); got != want {
		t.Errorf("wrong gas left: got %v, want %v", got, want)
	}
	if got, want := ctx.Burned(), uint64(700); got != want {
		t.Errorf("wrong gas burned: got %v, want %v", got, want)
	}

	// Burn 200
	if err := ctx.Burn(200); err != nil {
		t.Errorf("unexpected error from burn: %v", err)
	}
	if got, want := ctx.GasLeft(), uint64(100); got != want {
		t.Errorf("wrong gas left: got %v, want %v", got, want)
	}
	if got, want := ctx.Burned(), uint64(900); got != want {
		t.Errorf("wrong gas burned: got %v, want %v", got, want)
	}

	// Burn 200 more, which should error with out of gas
	if err := ctx.Burn(200); !errors.Is(err, vm.ErrOutOfGas) {
		t.Errorf("wrong erro from burn: got %v, want %v", err, vm.ErrOutOfGas)
	}
	if got, want := ctx.GasLeft(), uint64(0); got != want {
		t.Errorf("wrong gas left: got %v, want %v", got, want)
	}
	if got, want := ctx.Burned(), uint64(1000); got != want {
		t.Errorf("wrong gas burned: got %v, want %v", got, want)
	}
}
