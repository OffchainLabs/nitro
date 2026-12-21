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

	// Query the rollup contract for MelConfig and Bridge addresses
	melConfigAddr, rollupBridgeAddr, err := readRollup(opts, rollup, caller)
	if errors.Is(err, errRollupIsPreMel) {
		return Config{Version: PreMel}, nil
	}
	if err != nil {
		return Config{}, err
	}

	// Query the MelConfig contract for the MEL version and bridge address
	melVersion, bridgeAddr, err := readMelConfig(opts, melConfigAddr, caller)
	if err != nil {
		return Config{}, err
	}

	if bridgeAddr != rollupBridgeAddr {
		return Config{}, fmt.Errorf("%w: MelConfig %v names %v, rollup %v uses %v", ErrMelConfigBridgeMismatch, melConfigAddr, bridgeAddr, rollup, rollupBridgeAddr)
	}

	return Config{Version: melVersion, Address: melConfigAddr, Bridge: bridgeAddr}, nil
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

var errRollupIsPreMel = errors.New("rollup runs pre-MEL logic")

// readRollup returns the MelConfig address and bridge the rollup names.
func readRollup(opts *bind.CallOpts, rollup common.Address, caller bind.ContractCaller) (melConfigAddr, bridgeAddr common.Address, err error) {
	userLogic, err := rollupgen.NewRollupUserLogicCaller(rollup, caller)
	if err != nil {
		return common.Address{}, common.Address{}, err
	}

	melConfigAddr, err = userLogic.MelConfig(opts)
	if err != nil {
		// Pre-MEL rollup logic has no melConfig(), so the call reverts.
		if headerreader.IsExecutionReverted(err) {
			return common.Address{}, common.Address{}, errRollupIsPreMel
		}
		return common.Address{}, common.Address{}, fmt.Errorf("reading melConfig of rollup %v: %w", rollup, err)
	}
	if melConfigAddr == (common.Address{}) {
		return common.Address{}, common.Address{}, fmt.Errorf("%w: rollup %v", ErrMelConfigUnset, rollup)
	}

	bridgeAddr, err = userLogic.Bridge(opts)
	if err != nil {
		return common.Address{}, common.Address{}, fmt.Errorf("reading bridge of rollup %v: %w", rollup, err)
	}

	return melConfigAddr, bridgeAddr, nil
}

// readMelConfig returns the MEL version and bridge the MelConfig names.
func readMelConfig(opts *bind.CallOpts, melConfigAddr common.Address, caller bind.ContractCaller) (Version, common.Address, error) {
	melConfig, err := rollupgen.NewMelConfigCaller(melConfigAddr, caller)
	if err != nil {
		return VersionUnknown, common.Address{}, err
	}

	configVersion, err := melConfig.Version(opts)
	if err != nil {
		return VersionUnknown, common.Address{}, fmt.Errorf("reading version of MelConfig %v: %w", melConfigAddr, err)
	}
	version, err := VersionFromConfig(configVersion)
	if err != nil {
		return VersionUnknown, common.Address{}, fmt.Errorf("MelConfig %v: %w", melConfigAddr, err)
	}

	bridgeAddr, err := melConfig.Bridge(opts)
	if err != nil {
		return VersionUnknown, common.Address{}, fmt.Errorf("reading bridge of MelConfig %v: %w", melConfigAddr, err)
	}

	return version, bridgeAddr, nil
}
