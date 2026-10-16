// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use core::{
    future::Future,
    pin::pin,
    task::{Context, Poll, RawWaker, RawWakerVTable, Waker},
};

use alloy_consensus::Header;
use arb_da_provider::DaReaderRegistry;
use arb_inbox::{DEFAULT_MAX_UNCOMPRESSED_BATCH_SIZE, mux::InboxMultiplexer};
use arb_wavmio::WavmioOracle;
use arbos::header::{BlockDerivation, derive_next_block, provisional_header};
use arbos_types::MessageWithMetadata;

use crate::wavm_inbox::WavmInbox;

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
        // TODO(NIT-6060): Go reads the L2 base fee out of ArbOS state here.
        // This step opens the state but does not read it, so the provisional
        // header falls back to the parent's fee; execution will supply it.
        None,
    );
    (derived, header)
}
