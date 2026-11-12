// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"errors"
	"fmt"

	"github.com/offchainlabs/nitro/mel"
)

var ErrUnsupportedContractGeneration = errors.New("unsupported contract generation")

// ContractGeneration is a version of the rollup and challenge manager
// contracts. The Go bindings of each generation are under solgen/go/<generation>.
//
// An assertion is tagged with the generation of the contracts that emitted its
// AssertionCreated event. The tag says which config the assertion stores for
// its child: a v3_2_0 config has nextInboxPosition, a mel0 config has
// targetParentChainBlockHash. The zero value is v3_2_0. DecodeAssertionCreated
// in bold/protocol/sol sets the tag from the event's topic0: a pre-MEL event
// gives v3_2_0, a transitional or MEL0 event gives mel0.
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
		return mel.VersionUnknown, fmt.Errorf("%w: %v", ErrUnsupportedContractGeneration, g)
	}
}
