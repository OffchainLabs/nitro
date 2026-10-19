// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The Arbitrum data availability (DA) reader abstraction.
//!
//! Provides [`DaReader`], the one call the inbox needs to turn a sequencer
//! batch whose header byte selects a DA provider back into its payload, plus
//! the [`DaReaderRegistry`] that picks a reader by that header byte.

use std::error::Error;

use alloy_primitives::B256;

mod mock;
mod registry;

pub use mock::MockDaReader;
pub use registry::{DaReaderRegistry, DuplicateHeaderByte};

/// Something went wrong while reading from the DA provider.
#[derive(Debug, thiserror::Error)]
pub enum DaError {
    /// The sequencer message isn't in the shape the DA provider registered for
    /// its header byte expects, so no payload can be recovered from it.
    ///
    /// Permanent: the batch data is fixed on the parent chain, so reading again
    /// yields the same bytes and fails the same way.
    #[error("malformed sequencer message: {0}")]
    MalformedSequencerMessage(String),
    /// A DA provider failed while recovering a batch payload, e.g. while
    /// fetching the underlying data.
    ///
    /// The source is the provider's own error, kept as a trait object because
    /// this crate sits below the providers that implement [`DaReader`].
    /// Callers needing more than the message can walk [`Error::source`] or
    /// downcast the boxed error to the provider's concrete type. Build one
    /// with [`DaError::provider`].
    #[error("data availability provider error: {0}")]
    Provider(#[source] Box<dyn Error + Send + Sync + 'static>),
}

impl DaError {
    /// Wraps a DA provider's own error as [`DaError::Provider`].
    pub fn provider<E>(err: E) -> Self
    where
        E: Error + Send + Sync + 'static,
    {
        Self::Provider(Box::new(err))
    }
}

/// Return type of [`DaReader`].
pub type Result<T, E = DaError> = std::result::Result<T, E>;

/// Recovers a batch's payload from its DA provider.
pub trait DaReader: Send + Sync {
    /// The payload behind `sequencer_msg`, the batch's full bytes including
    /// the 40-byte header; an empty payload is an empty batch.
    fn recover_payload(
        &self,
        batch_num: u64,
        batch_block_hash: B256,
        sequencer_msg: &[u8],
    ) -> Result<Vec<u8>>;
}
