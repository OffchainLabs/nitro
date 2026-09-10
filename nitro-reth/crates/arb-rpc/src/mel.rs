// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! `meldataprovider` JSON-RPC namespace: the surface a MEL provider serves to a
//! Nitro node.
//!
//! The wire contract mirrors nitro (`arbnode/mel/rpc_runner`, namespace const
//! `mel.RPCNamespace = "meldataprovider"`). Any change to a method name,
//! argument, return shape, or error string must land in BOTH repos.
//!
//! TODO(NIT-5724): replace the `getProofData` stub with the proof-data API.
//! Requests identify the target block, the `MELConfig` address, and the required
//! inbox inputs; responses carry preimages keyed by type and hash.

use jsonrpsee::{core::RpcResult, proc_macros::rpc};

pub type MelProviderResult<T> = Result<T, MelProviderError>;

#[derive(Debug, thiserror::Error)]
pub enum MelProviderError {
    /// A requested item was absent.
    #[error("not found: {0}")]
    NotFound(String),
    /// Anything the concrete backing failed at.
    #[error("mel backing error: {0}")]
    Backing(String),
    /// A surface that is not implemented yet. The message is a wire contract
    /// clients match on, so it reaches the wire with no added prefix.
    #[error("{0}")]
    Unsupported(String),
}

/// The seam a MEL provider backing implements.
#[async_trait::async_trait]
pub trait MelProvider: Send + Sync + 'static {
    async fn get_proof_data(&self) -> MelProviderResult<()>;
}

/// The `meldataprovider` JSON-RPC surface a Nitro node calls on this provider.
/// Method names/args/returns mirror nitro.
#[rpc(server, namespace = "meldataprovider")]
pub trait MelApi {
    #[method(name = "getProofData")]
    async fn get_proof_data(&self) -> RpcResult<()>;
}
