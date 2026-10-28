// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"errors"
	"fmt"

	"github.com/offchainlabs/nitro/mel"
)

var ErrUnsupportedContractGeneration = errors.New("unsupported contract generation")

// ContractGeneration names one generation of the rollup and challenge-manager
// contracts, with its Go bindings under solgen/go/<generation>. An assertion
// is tagged with the generation of the contracts that emitted its
// AssertionCreated log, and that tag fixes which config type the assertion
// recorded for its children: v3_2_0 carries nextInboxPosition, mel0 carries
// targetParentChainBlockHash. The zero value is v3_2_0, so a log decoded from
// the pre-MEL event is tagged without any decoder work.
type ContractGeneration uint8

const (
	ContractGenerationV3_2_0 ContractGeneration = iota
	ContractGenerationMel0
)

func (g ContractGeneration) String() string {
	switch g {
	case ContractGenerationV3_2_0:
		return "v3_2_0"
	case ContractGenerationMel0:
		return "mel0"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(g))
	}
}

// MelVersion is the MEL version the children of an assertion tagged g run
// under. The mapping only goes this way: a config's generation fixes the
// machine it names, while the chain's version cannot name a generation, since
// the first assertion after an upgrade still runs under its parent's config.
func (g ContractGeneration) MelVersion() (mel.Version, error) {
	switch g {
	case ContractGenerationV3_2_0:
		return mel.PreMel, nil
	case ContractGenerationMel0:
		return mel.Mel0, nil
	default:
		return 0, fmt.Errorf("%w: %v", ErrUnsupportedContractGeneration, g)
	}
}
