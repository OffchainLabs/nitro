// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! What a caller adds around the shared block sequence.

use alloy_primitives::B256;
use arb_primitives::signed_tx::ArbTransactionSigned;

use super::types::BlockProducerError;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Phase {
    PreExecution,
    Transaction(B256),
    PostExecution,
    Bundle,
}

pub trait BlockHooks {
    fn phase<T>(&mut self, _phase: Phase, run: impl FnOnce() -> T) -> T {
        run()
    }

    fn recover_senders(&mut self, _transactions: &[ArbTransactionSigned]) {}

    fn transaction_included(&mut self, _transaction: &ArbTransactionSigned) {}

    fn transaction_dropped(
        &mut self,
        _transaction: &ArbTransactionSigned,
        _err: &BlockProducerError,
    ) {
    }
}

impl BlockHooks for () {}
