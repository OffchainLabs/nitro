// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Integration tests for the `meldataprovider` surface: drive `MelApiHandler`
//! over a `MockMelProvider`, asserting the JSON wire shapes.
//!
//! TODO(NIT-5724): the proof-data API replaces `getProofData`'s stub body with a
//! real request/response. Extend this harness rather than rebuilding it.

use std::sync::Arc;

use arb_rpc::{MelApiHandler, MelApiServer, MelProvider, MelProviderError, MelProviderResult};

/// Backing that reports whatever the test wants from `get_proof_data`.
struct MockMelProvider {
    result: fn() -> MelProviderResult<()>,
}

#[async_trait::async_trait]
impl MelProvider for MockMelProvider {
    async fn get_proof_data(&self) -> MelProviderResult<()> {
        (self.result)()
    }
}

fn handler(result: fn() -> MelProviderResult<()>) -> MelApiHandler {
    MelApiHandler::new(Arc::new(MockMelProvider { result }))
}

#[tokio::test]
async fn get_proof_data_surfaces_the_backing_not_supported_error() {
    let h = handler(|| {
        Err(MelProviderError::Unsupported(
            "getProofData not yet supported".into(),
        ))
    });

    let err = MelApiServer::get_proof_data(&h)
        .await
        .expect_err("stub backing must fail");

    // The string is the Go/Rust wire contract: nitro's client re-inflates its
    // sentinel by matching it. It must reach the wire verbatim.
    assert!(
        err.message().contains("getProofData not yet supported"),
        "error message lost the wire contract: {}",
        err.message()
    );
}

#[tokio::test]
async fn get_proof_data_passes_through_a_successful_backing() {
    let h = handler(|| Ok(()));
    MelApiServer::get_proof_data(&h)
        .await
        .expect("a succeeding backing must round-trip");
}
