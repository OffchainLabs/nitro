// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package data_streaming

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/offchainlabs/nitro/util/testhelpers"
)

func TestDataStreaming_StoreDropsMessageOneWindowAfterLastChunk(t *testing.T) {
	var expirations atomic.Int32
	store := newMessageStore(maxPendingMessages, messageCollectionExpiry, func(MessageId) { expirations.Add(1) })

	id, err := store.registerNewMessage(2, timeout, 1, 2)
	testhelpers.RequireImpl(t, err)
	// Chunk 0 follows the store's first expiry check, as it does over RPC.
	// Otherwise a re-arm timed from the check rather than the chunk would pass this test too.
	time.Sleep(messageCollectionExpiry / 10)
	testhelpers.RequireImpl(t, store.addNewChunk(id, 0, []byte{0}))

	time.Sleep(messageCollectionExpiry * 3 / 2)

	require.ErrorContains(t, store.addNewChunk(id, 1, []byte{1}), "unknown message")
	require.Equal(t, int32(1), expirations.Load())
}
