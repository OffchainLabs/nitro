// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_consensus::Header;
use alloy_primitives::B256;
use arb_inbox::{DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, DaReaderRegistry, mux::InboxMultiplexer};
use arb_wavmio::WavmioOracle;
use arbos::header::{
    BlockDerivation, derive_next_block, extract_arbos_version_from_mix_hash, provisional_header,
};
use arbos_types::MessageWithMetadata;

use crate::{execute::ExecutedBlock, wavm_inbox::WavmInbox};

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

/// The next block's header, as far as the parent and the message decide it.
///
/// Everything execution settles — the roots, the gas used, the bloom — is left
/// at its zero value for [`arbos::header::finalize_header`] to fill in.
pub fn derive_new_block_header(
    parent_header: &Header,
    message: &MessageWithMetadata,
    l2_base_fee: Option<u64>,
) -> (BlockDerivation, Header) {
    let parent = parent_header.into();
    let derived = derive_next_block(parent, &message.message.header);
    let header = provisional_header(
        &parent,
        &derived,
        &message.message.header,
        message.delayed_messages_read,
        l2_base_fee,
    );
    (derived, header)
}

/// Reports the block replay just produced.
///
/// The inbox position is not written here — the multiplexer already advanced it
/// while popping the message, which is where Go advances it too.
pub fn write_global_state<O: WavmioOracle>(oracle: &mut O, executed: &ExecutedBlock) -> B256 {
    assert_ne!(
        extract_arbos_version_from_mix_hash(executed.header.mix_hash),
        0,
        "the finalized header carries no ArbOS version, so its send root cannot be trusted"
    );

    let block_hash = executed.header.hash_slow();
    oracle.set_last_block_hash(block_hash);
    oracle.set_send_root(executed.send_root);
    block_hash
}
