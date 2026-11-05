// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use core::fmt::Debug;

use alloy_consensus::Header;
use arb_chain_state::{BlockStateDb, CachingResolver, OracleResolver};
use arb_inbox::{DaReaderRegistry, mux::InboxMultiplexer};
use arb_wavmio::WavmioOracle;
use arbos::header::{BlockDerivation, ParentBlock, derive_block};
use arbos_types::MessageWithMetadata;

use crate::{
    chain_spec::ReplayChainSpec,
    execute::{ExecutedBlock, execute_block, slot_reader},
    wavm_inbox::WavmInbox,
};

/// Reads the next message off the sequencer inbox.
fn next_message<O: WavmioOracle>(
    oracle: O,
    delayed_messages_read: u64,
    max_uncompressed_batch_size: usize,
) -> MessageWithMetadata {
    let readers = DaReaderRegistry::new();
    let mut inbox = InboxMultiplexer::new(
        WavmInbox::new(oracle),
        delayed_messages_read,
        &readers,
        max_uncompressed_batch_size,
    );
    inbox
        .pop()
        .expect("the host must serve a message the multiplexer accepts")
}

/// The block replay produced, and the inputs worth reporting alongside it.
pub struct ReplayedBlock {
    pub parent: Header,
    pub derived: BlockDerivation,
    pub executed: ExecutedBlock,
}

/// Produces the block the host is asking about: opens the parent's state, reads
/// the message, derives the header it implies, and executes it.
pub fn replay_block<O: WavmioOracle + Clone + Debug>(oracle: O) -> ReplayedBlock {
    let last_block_hash = oracle.last_block_hash();
    let db = BlockStateDb::open(
        CachingResolver::new(OracleResolver::new(oracle.clone())),
        last_block_hash,
    )
    .expect("the host must serve the block it pinned in register 0");
    let parent = db.header().clone();
    let chain_spec = ReplayChainSpec::read(&db);

    let message = next_message(
        oracle,
        u64::from_be_bytes(parent.nonce.0),
        chain_spec.max_uncompressed_batch_size(),
    );
    let (derived, provisional) = derive_block(
        ParentBlock::with_hash(last_block_hash, &parent),
        &message.message.header,
        message.delayed_messages_read,
        &slot_reader(&db),
    )
    .expect("infallible reads");
    let executed = execute_block(db, &parent, provisional, &derived, &message, &chain_spec);

    ReplayedBlock {
        parent,
        derived,
        executed,
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashSet;

    use arb_test_utils::ChainFixtureBuilder;

    use super::*;

    #[test]
    fn preimages_are_cached() {
        let oracle = ChainFixtureBuilder::transfer().build().oracle();
        replay_block(oracle.clone());
        let requests = oracle.preimage_requests();
        let distinct: HashSet<_> = requests.iter().collect();
        assert_eq!(requests.len(), distinct.len());
    }
}
