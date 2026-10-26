// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use arb_inbox::{DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, DaReaderRegistry, mux::InboxMultiplexer};
use arb_wavmio::WavmioOracle;
use arbos_types::MessageWithMetadata;

use crate::wavm_inbox::WavmInbox;

/// Reads the next message off the sequencer inbox.
pub fn next_message<O: WavmioOracle>(oracle: O, delayed_messages_read: u64) -> MessageWithMetadata {
    let readers = DaReaderRegistry::new();
    let mut inbox = InboxMultiplexer::new(
        WavmInbox::new(oracle),
        delayed_messages_read,
        &readers,
        DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
    );
    inbox
        .pop()
        .expect("the host must serve a message the multiplexer accepts")
}
