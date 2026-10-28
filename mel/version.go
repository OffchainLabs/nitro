// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package mel answers which MEL version a chain runs, read from its rollup.
//
// Under MEL the replay machine reads the parent chain itself, up to a target
// block each assertion names, instead of taking the inbox from the node. The
// chain-wide version says which machines and proof data a node must serve.
// Pre-MEL rollup logic has no melConfig(), so the call reverts; MEL logic
// returns a MelConfig whose version() and bridge() are readable. Binding it
// emits no event, so callers poll.
//
// The version does not pick the rules for any one assertion. Those follow from
// the generation of the parent's AssertionCreated log, because the first
// assertion after an upgrade still runs under its parent's config while the
// chain already reports the new version.
package mel

import (
	"errors"
	"fmt"
	"math/big"
)

var ErrUnknownMelVersion = errors.New("unknown MEL version")

// Version is a MEL version. The zero value is PreMel, so a chain whose rollup
// has no MelConfig needs no mapping.
type Version uint8

const (
	PreMel Version = iota
	Mel0
	Mel1
)

func (v Version) String() string {
	switch v {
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
	return 0, fmt.Errorf("%w: %v", ErrUnknownMelVersion, v)
}
