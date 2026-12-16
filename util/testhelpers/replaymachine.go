// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package testhelpers

import (
	"fmt"
	"strings"
)

// WithStaleMachineHint adds the rebuild command to the block validator's error for a failed
// validation, because a stale target/machines/latest fails that way and looks like a recorder bug.
func WithStaleMachineHint(err error) error {
	// Keep in sync with the failed-entry error in staker/block_validator.go.
	if err == nil || !strings.Contains(err.Error(), "validation: failed entry") {
		return err
	}
	return fmt.Errorf("%w (if target/machines/latest predates the replay sources, run `make build-replay-env`)", err)
}
