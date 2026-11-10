// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use core::fmt::Debug;

use alloy_consensus::Header;
use arb_chain_state::{BlockStateDb, CachingResolver, OracleResolver};
use arb_da::{BlobDaReader, BlobLookupError};
use arb_inbox::{BLOB_HASHES_HEADER_BYTE, DaReaderRegistry, mux::InboxMultiplexer};
use arb_wavmio::{PreimageType, WavmioOracle};
use arbos::header::{BlockDerivation, ParentBlock, derive_block};
use arbos_types::MessageWithMetadata;

use crate::{
    chain_spec::ReplayChainSpec,
    execute::{ExecutedBlock, execute_block, slot_reader},
    wavm_inbox::WavmInbox,
};

fn da_readers<O: WavmioOracle + 'static>(oracle: O) -> DaReaderRegistry {
    let blobs = BlobDaReader::new(move |hash| -> Result<Vec<u8>, BlobLookupError> {
        Ok(oracle.resolve_typed_preimage(PreimageType::EthVersionedHash, hash))
    });
    let mut readers = DaReaderRegistry::new();
    readers
        .register(BLOB_HASHES_HEADER_BYTE, blobs)
        .expect("a fresh registry has no reader under this byte");
    readers
}

/// Reads the next message off the sequencer inbox.
fn next_message<O: WavmioOracle + Clone + 'static>(
    oracle: O,
    delayed_messages_read: u64,
    max_uncompressed_batch_size: usize,
) -> MessageWithMetadata {
    let readers = da_readers(oracle.clone());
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
pub fn replay_block<O: WavmioOracle + Clone + Debug + 'static>(oracle: O) -> ReplayedBlock {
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

    use alloy_primitives::U256;
    use arb_primitives::signed_tx::ArbTypedTransaction;
    use arb_test_utils::ChainFixtureBuilder;
    use arbos::internal_tx::INTERNAL_TX_BATCH_POSTING_REPORT_METHOD_ID;
    use arbos_types::{get_data_stats, legacy_cost_for_stats};

    use super::*;

    #[test]
    fn preimages_are_cached() {
        let oracle = ChainFixtureBuilder::transfer().build().oracle();
        replay_block(oracle.clone());
        let requests = oracle.preimage_requests();
        let distinct: HashSet<_> = requests.iter().collect();
        assert_eq!(requests.len(), distinct.len());
    }

    #[test]
    fn a_block_that_never_asks_for_a_block_hash_reads_no_ancestor_header() {
        let oracle = ChainFixtureBuilder::transfer().build().oracle();
        let replayed = replay_block(oracle.clone());
        let grandparent = replayed.parent.parent_hash;
        assert!(
            oracle
                .preimage_requests()
                .iter()
                .all(|(_, hash)| *hash != grandparent)
        );
    }

    #[test]
    fn replays_a_blob_posted_batch() {
        let calldata = replay_block(ChainFixtureBuilder::transfer().build().oracle());
        let blobs = replay_block(
            ChainFixtureBuilder::transfer()
                .posted_as_blobs()
                .build()
                .oracle(),
        );
        assert_eq!(blobs.executed.header, calldata.executed.header);
    }

    #[test]
    fn a_blob_posted_report_charges_for_the_blob_form_batch() {
        let chain = ChainFixtureBuilder::batch_posting_report()
            .posted_as_blobs()
            .build();

        let replayed = replay_block(chain.oracle());

        let ArbTypedTransaction::Internal(report) = replayed.executed.transactions[1].inner()
        else {
            panic!("the block's second transaction is the report");
        };
        assert_eq!(report.data[..4], INTERNAL_TX_BATCH_POSTING_REPORT_METHOD_ID);
        let batch_data_gas = U256::from_be_slice(&report.data[4 + 32 * 3..4 + 32 * 4]);
        let blob_form_batch_gas = legacy_cost_for_stats(&get_data_stats(&chain.sequencer_batch));
        assert_eq!(batch_data_gas, U256::from(blob_form_batch_gas));
    }
}
