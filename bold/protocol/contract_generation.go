// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package protocol

import (
	"errors"
	"fmt"
)

var ErrUnsupportedContractGeneration = errors.New("unsupported contract generation")

// ContractGeneration names one generation of the rollup and challenge-manager
// contracts, with its Go bindings under solgen/go/<generation>. An assertion
// is tagged with the generation of the contracts that emitted its
// AssertionCreated log, and that tag fixes which config type the assertion
// recorded for its children: v3_2_0 carries nextInboxPosition, mel0 carries
// targetParentChainBlockHash. The zero value is v3_2_0. The decoder in
// bold/protocol/sol tags each log by its topic: the pre-MEL event as v3_2_0,
// the transitional and MEL0 events as mel0.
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
