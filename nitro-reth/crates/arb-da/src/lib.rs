// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The data-availability providers a batch's header byte can select: each is an
//! [`arb_inbox::DaReader`] that recovers the batch payload from wherever the batch poster put it.

mod blobs;

#[cfg(any(test, feature = "test-utils"))]
pub use blobs::encode_blobs;
pub use blobs::{BlobDaReader, BlobLookupError};
