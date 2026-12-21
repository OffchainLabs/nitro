// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/offchainlabs/nitro/arbnode/db/schema"
)

func TestCheckNoMELState(t *testing.T) {
	t.Parallel()

	encodedBlockNum, err := rlp.EncodeToBytes(uint64(42))
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		seed    func(db ethdb.Database)
		wantErr error
	}{
		{
			name: "empty database is accepted",
			seed: func(ethdb.Database) {},
		},
		{
			name: "legacy inbox keys alone are accepted",
			seed: func(db ethdb.Database) {
				require.NoError(t, db.Put(schema.SequencerBatchCountKey, encodedBlockNum))
			},
		},
		{
			name: "head MEL state key is rejected",
			seed: func(db ethdb.Database) {
				require.NoError(t, db.Put(schema.HeadMelStateBlockNumKey, encodedBlockNum))
			},
			wantErr: ErrMELStateInDatabase,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := rawdb.NewMemoryDatabase()
			tc.seed(db)

			err := checkNoMELState(db)
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}
