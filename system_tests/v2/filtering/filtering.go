// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package filtering holds the address and transaction filtering scenarios.
package filtering

import (
	"github.com/ethereum/go-ethereum/core/state"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

func requireFilteredError(env *systest.Env, err error, what string) {
	env.ErrorContains(err, state.ChainPolicyRejectionMessage, "%s should be filtered", what)
}
