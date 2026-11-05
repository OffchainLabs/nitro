// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"strings"
	"testing"
)

func TestDangerousAlwaysFallback_RejectsAnyTrustDisabled(t *testing.T) {
	cfg := ConfigDefaultL1Test()
	cfg.Dangerous.AlwaysFallbackToParentChainDA = true
	cfg.DA.AnyTrust.Enable = false

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "da.anytrust.enable=true") {
		t.Fatalf("expected error to mention da.anytrust.enable=true, got: %v", err)
	}
}

func TestDangerousAlwaysFallback_RejectsBlockValidatorWithoutRestAggregator(t *testing.T) {
	cfg := ConfigDefaultL1Test()
	cfg.Dangerous.AlwaysFallbackToParentChainDA = true
	cfg.DA.AnyTrust.Enable = true
	cfg.DA.AnyTrust.RestAggregator.Enable = false
	cfg.BlockValidator.Enable = true

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "block-validator.enable=true") {
		t.Fatalf("expected error to mention block-validator.enable=true, got: %v", err)
	}
}
