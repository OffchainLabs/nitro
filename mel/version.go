// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package mel reads which MEL version a chain runs from its rollup contract.
package mel

import (
	"errors"
	"fmt"
	"math/big"
)

var ErrUnknownMelVersion = errors.New("unknown MEL version")

type Version uint8

const (
	VersionUnknown Version = iota
	PreMel
	Mel0
	Mel1
)

func (v Version) String() string {
	switch v {
	case VersionUnknown:
		return "unknown"
	case PreMel:
		return "pre-mel"
	case Mel0:
		return "mel0"
	case Mel1:
		return "mel1"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(v))
	}
}

// VersionFromChain maps MelConfig.version(), which counts from 0 for MEL0, to
// a Version.
func VersionFromChain(v *big.Int) (Version, error) {
	if v != nil && v.IsUint64() {
		switch v.Uint64() {
		case 0:
			return Mel0, nil
		case 1:
			return Mel1, nil
		}
	}
	return VersionUnknown, fmt.Errorf("%w: %v", ErrUnknownMelVersion, v)
}
