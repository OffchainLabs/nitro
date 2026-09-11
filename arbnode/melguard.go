// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import (
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/offchainlabs/nitro/arbnode/db/schema"
)

var ErrMELStateInDatabase = errors.New("database contains MEL state from a removed message-extraction build")

// checkNoMELState refuses to start the inbox reader and tracker over a database that a
// message-extraction build wrote. Such a database holds messages the inbox tracker did not
// record, so reading it as an empty legacy database would silently diverge.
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
