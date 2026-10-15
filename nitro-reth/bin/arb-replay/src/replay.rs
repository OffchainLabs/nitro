// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use core::{
    future::Future,
    pin::pin,
    task::{Context, Poll, RawWaker, RawWakerVTable, Waker},
};

use alloy_consensus::Header;
use arb_chain_state::{BlockStateDb, OracleResolver};
use arb_da_provider::DaReaderRegistry;
use arb_inbox::{DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, mux::InboxMultiplexer};
use arb_wavmio::WavmioOracle;
use arbos::header::{BlockDerivation, ParentBlock, derive_next_block, provisional_header};
use arbos_types::MessageWithMetadata;

use crate::wavm_inbox::WavmInbox;

pub fn init_database_at_the_last_block<O: WavmioOracle>(oracle: O) -> BlockStateDb<OracleResolver<O>> {
    let last_block_hash = oracle.last_block_hash();
    BlockStateDb::open(OracleResolver::new(oracle), last_block_hash)
        .expect("the host must serve the block it pinned in register 0")
}

/// Temporary: everything the runner needs to see that the guest read the real chain.
pub fn report_last_block(header: &Header) {
    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        header.number, header.state_root, header.mix_hash,
    );
}

/// Temporary hack: drives `future` to completion without an executor. Waits
/// until multiplexer is not async.
fn drive<F: Future>(future: F) -> F::Output {
    const VTABLE: RawWakerVTable = RawWakerVTable::new(
        |_| RawWaker::new(core::ptr::null(), &VTABLE),
        |_| {},
        |_| {},
        |_| {},
    );
    // SAFETY: the vtable's operations are all no-ops over a null pointer that
    // is never dereferenced, so the waker upholds its contract trivially.
    let waker = unsafe { Waker::from_raw(RawWaker::new(core::ptr::null(), &VTABLE)) };

    match pin!(future).poll(&mut Context::from_waker(&waker)) {
        Poll::Ready(output) => output,
        Poll::Pending => panic!("a replay future suspended, but replay has nothing to wake it"),
    }
}

/// Reads the next message off the sequencer inbox.
pub fn next_message<O: WavmioOracle>(oracle: O, delayed_messages_read: u64) -> MessageWithMetadata {
    let readers = DaReaderRegistry::new();
    let mut inbox = InboxMultiplexer::new(
        WavmInbox::new(oracle),
        delayed_messages_read,
        &readers,
        DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE,
    );
    drive(inbox.pop()).expect("the host must serve a message the multiplexer accepts")
}

/// The next block's header, as far as the parent and the message decide it.
///
/// Everything execution settles — the roots, the gas used, the bloom — is left
/// at its zero value for [`arbos::header::finalize_header`] to fill in.
pub fn derive_new_block_header(
    parent_header: &Header,
    message: &MessageWithMetadata,
) -> (BlockDerivation, Header) {
    let parent = parent_header.into();
    let derived = derive_next_block(parent, &message.message.header);
    let header = provisional_header(
        &parent,
        &derived,
        &message.message.header,
        message.delayed_messages_read,
        None,
    );
    (derived, header)
}

/// Temporary: what the runner checks the derivation against.
pub fn report_derived_block(derived: &BlockDerivation, header: &Header) {
    println!(
        "arb-replay next block: ok (number {}, timestamp {}, l1 block {}, arbos {}, beneficiary {}, parent {})",
        derived.number,
        derived.timestamp,
        derived.l1_block_number,
        derived.arbos_version,
        header.beneficiary,
        header.parent_hash,
    );
}
