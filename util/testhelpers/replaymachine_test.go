// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package testhelpers

import (
	"errors"
	"strings"
	"testing"
)

func TestWithStaleMachineHint(t *testing.T) {
	if err := WithStaleMachineHint(nil); err != nil {
		t.Errorf("WithStaleMachineHint(nil) = %v, want nil", err)
	}
	other := errors.New("lost jit block validator process")
	//nolint:errorlint // the error must come back unwrapped
	if err := WithStaleMachineHint(other); err != other {
		t.Errorf("WithStaleMachineHint(%v) = %v, want it unchanged", other, err)
	}
	failed := errors.New("validation: failed entry pos 29, start BlockHash: 0xeddc, Batch: 14, PosInBatch: 0: validation failed: got 0x11bb")
	err := WithStaleMachineHint(failed)
	if !errors.Is(err, failed) || !strings.Contains(err.Error(), "make build-replay-env") {
		t.Errorf("WithStaleMachineHint(%v) = %v, want it wrapped with the rebuild command", failed, err)
	}
}
