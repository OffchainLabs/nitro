// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package chaininfo

import (
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/params"
)

func TestDefaultChainConfigsCopyCorrectly(t *testing.T) {
	for _, chainName := range []string{"arb1", "nova", "goerli-rollup", "arb-dev-test", "anytrust-dev-test"} {
		if !reflect.DeepEqual(DefaultChainConfigs[chainName], fetchChainConfig(chainName)) {
			t.Fatalf("copy of %s default chain config mismatch", chainName)
		}
	}
}

func TestDevTestChainsStartAtMaxDebugArbosVersion(t *testing.T) {
	for _, chainName := range []string{"arb-dev-test", "anytrust-dev-test"} {
		got := DefaultChainConfigs[chainName].ArbitrumChainParams.InitialArbOSVersion
		if got != params.MaxDebugArbosVersionSupported {
			t.Errorf("%s InitialArbOSVersion is %d, want MaxDebugArbosVersionSupported %d", chainName, got, params.MaxDebugArbosVersionSupported)
		}
	}
}
