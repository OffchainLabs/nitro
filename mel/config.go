// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package mel

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/solgen/go/mel0/rollupgen"
	"github.com/offchainlabs/nitro/util/headerreader"
)

// ErrMelConfigUnset is returned when the rollup runs MEL logic but has no
// MelConfig bound.
var ErrMelConfigUnset = errors.New("rollup has no MelConfig bound")

var ErrMelConfigBridgeMismatch = errors.New("MelConfig names a different bridge than the rollup")

var ErrUnsupportedMelVersion = errors.New("unsupported MEL version")

// Config is a chain's MEL version and the MelConfig it reads. Address and
// Bridge are zero when Version is PreMel.
type Config struct {
	Version Version
	Address common.Address
	Bridge  common.Address
}

// ReadConfig reads the rollup's MEL version and MelConfig. A reverting
// melConfig() means pre-MEL rollup logic and yields PreMel. Any other RPC
// failure is returned wrapped, so a transient failure stays distinguishable
// from the sentinel errors, which mean the chain cannot be run.
func ReadConfig(ctx context.Context, rollup common.Address, caller bind.ContractCaller) (Config, error) {
	opts := &bind.CallOpts{Context: ctx}
	userLogic, err := rollupgen.NewRollupUserLogicCaller(rollup, caller)
	if err != nil {
		return Config{}, err
	}
	address, err := userLogic.MelConfig(opts)
	if err != nil {
		if headerreader.IsExecutionReverted(err) {
			return Config{Version: PreMel}, nil
		}
		return Config{}, fmt.Errorf("reading melConfig of rollup %v: %w", rollup, err)
	}
	if address == (common.Address{}) {
		return Config{}, fmt.Errorf("%w: rollup %v", ErrMelConfigUnset, rollup)
	}
	melConfig, err := rollupgen.NewMelConfigCaller(address, caller)
	if err != nil {
		return Config{}, err
	}
	configVersion, err := melConfig.Version(opts)
	if err != nil {
		return Config{}, fmt.Errorf("reading version of MelConfig %v: %w", address, err)
	}
	version, err := VersionFromConfig(configVersion)
	if err != nil {
		return Config{}, fmt.Errorf("MelConfig %v: %w", address, err)
	}
	bridge, err := melConfig.Bridge(opts)
	if err != nil {
		return Config{}, fmt.Errorf("reading bridge of MelConfig %v: %w", address, err)
	}
	rollupBridge, err := userLogic.Bridge(opts)
	if err != nil {
		return Config{}, fmt.Errorf("reading bridge of rollup %v: %w", rollup, err)
	}
	if bridge != rollupBridge {
		return Config{}, fmt.Errorf("%w: MelConfig %v names %v, rollup %v uses %v", ErrMelConfigBridgeMismatch, address, bridge, rollup, rollupBridge)
	}
	return Config{Version: version, Address: address, Bridge: bridge}, nil
}

// CheckSupported reports whether this build can run a chain with cfg: it has
// the pre-MEL and MEL0 machines and proof data, nothing newer.
func CheckSupported(cfg Config) error {
	switch cfg.Version {
	case PreMel, Mel0:
		return nil
	default:
		return fmt.Errorf("%w: %v", ErrUnsupportedMelVersion, cfg.Version)
	}
}
