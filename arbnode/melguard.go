// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/offchainlabs/nitro/arbnode/db/schema"
)

var ErrMELStateInDatabase = errors.New(
	"database was written with --node.message-extraction.enable, which is no longer supported")

// checkNoMELState refuses to start the inbox reader and tracker over a database written by a
// node running with message extraction enabled. Such a database holds messages the inbox tracker
// never recorded, so the tracker's view would silently diverge from the stored messages.
func checkNoMELState(db ethdb.KeyValueReader) error {
	hasHeadMelState, err := db.Has(schema.HeadMelStateBlockNumKey)
	if err != nil {
		return fmt.Errorf("checking for MEL state: %w", err)
	}
	if hasHeadMelState {
		return ErrMELStateInDatabase
	}
	return nil
}
