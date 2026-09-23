// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Handler for the `meldataprovider` RPC namespace.
//!
//! Adapts a [`MelProvider`] backing to the generated `MelApiServer` trait.

use std::sync::Arc;

use jsonrpsee::core::RpcResult;

use crate::mel::{MelApiServer, MelProvider};

/// RPC handler serving `meldataprovider_*` over a type-erased [`MelProvider`] backing.
pub struct MelApiHandler {
    query: Arc<dyn MelProvider>,
}

impl MelApiHandler {
    /// Build a handler over the given backing.
    pub fn new(query: Arc<dyn MelProvider>) -> Self {
        Self { query }
    }
}

#[async_trait::async_trait]
impl MelApiServer for MelApiHandler {
    async fn get_proof_data(&self) -> RpcResult<()> {
        Ok(self.query.get_proof_data().await?)
    }
}
