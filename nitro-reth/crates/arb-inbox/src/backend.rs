// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_primitives::B256;
use arbos_types::L1IncomingMessage;

/// Cursor over the sequencer and delayed inboxes, mirroring Go's
/// `arbstate.InboxBackend` (`arbstate/inbox.go`).
pub trait InboxBackend {
    type Error;

    /// Returns the current sequencer message and the hash of the parent-chain
    /// block that posted it, without advancing the cursor.
    fn peek_sequencer_inbox(&mut self) -> Result<(Vec<u8>, B256), Self::Error>;

    fn sequencer_inbox_position(&mut self) -> u64;
    fn advance_sequencer_inbox(&mut self);

    fn position_within_message(&mut self) -> u64;
    fn set_position_within_message(&mut self, position: u64);

    fn read_delayed_inbox(
        &mut self,
        sequence_number: u64,
    ) -> Result<L1IncomingMessage, Self::Error>;
}
