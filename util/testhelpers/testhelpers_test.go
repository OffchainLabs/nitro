// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package testhelpers

import (
	"testing"

	"github.com/ethereum/go-ethereum/log"
)

func TestInitTestLogRestoresRootLogger(t *testing.T) {
	prev := log.Root()
	t.Run("capture", func(t *testing.T) {
		InitTestLog(t, log.LvlTrace)
		if log.Root() == prev {
			t.Fatal("InitTestLog did not replace the root logger")
		}
	})
	if log.Root() != prev {
		t.Fatal("root logger was not restored after the test that called InitTestLog")
	}
}
