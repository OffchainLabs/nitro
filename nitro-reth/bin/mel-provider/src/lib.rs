// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The `mel` JSON-RPC namespace: the preimages a MEL replay needs
//! to read the Bridge's inbox accumulators, recorded from the parent chain.
//!
//! The wire contract mirrors nitro's `arbnode/mel` client. Any
//! change to a method name, argument, return shape, or error string must land
//! in both.

use std::{collections::HashMap, net::SocketAddr, time::Duration};

use alloy_primitives::{Address, B256, hex};
use alloy_provider::RootProvider;
use arb_chain_state::Preimages;
use jsonrpsee::{
    core::RpcResult,
    proc_macros::rpc,
    server::{Server, ServerHandle},
    types::{ErrorCode, ErrorObject, error::INVALID_PARAMS_CODE},
};
use mel_chain_storage::AccumulatorRequest;
use mel_recording::{
    ParentChainProofReader, ReadError, RecordingError, RpcProofReader, read_and_record,
};
use serde::{Deserialize, Serialize, Serializer};
use serde_with::{DefaultOnNull, serde_as};
use tracing::Instrument;

/// Serves `mel_*` on `addr`, recording from the parent chain node at
/// `parent_chain_rpc_url`. Returns the bound address; dropping the handle stops it.
pub async fn serve(
    parent_chain_rpc_url: &str,
    addr: SocketAddr,
    timeout: Duration,
) -> eyre::Result<(SocketAddr, ServerHandle)> {
    let parent_chain_rpc = RpcProofReader::from(RootProvider::connect(parent_chain_rpc_url).await?);
    let server = Server::builder().build(addr).await?;
    let addr = server.local_addr()?;
    let handler = MelApiHandler::new(parent_chain_rpc, timeout);
    Ok((addr, server.start(handler.into_rpc())))
}

/// `getProofDataV1`'s request: which accumulators to read, off the Bridge the
/// MEL config names, at which parent chain block. Go encodes a nil index list
/// as `null`. Exact: a key it does not know is refused, not read as empty.
#[serde_as]
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ProofDataRequest {
    pub block_hash: B256,
    pub mel_config_address: Address,
    /// Indices into `delayedInboxAccs`.
    #[serde_as(deserialize_as = "DefaultOnNull")]
    #[serde(default)]
    pub delayed_indices: Vec<u64>,
    /// Indices into `sequencerInboxAccs`.
    #[serde_as(deserialize_as = "DefaultOnNull")]
    #[serde(default)]
    pub batch_indices: Vec<u64>,
}

/// `getProofDataV1`'s response, in Ethereum JSON-RPC conventions like the
/// request: camelCase keys and 0x-hex bytes. Go reads it into `mel.ProofDataResult`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ProofData {
    #[serde(serialize_with = "serialize_preimages")]
    pub preimages: Preimages,
}

/// The version is in the method name, as in the Engine API: each version has
/// its own exact request type, and a provider without one answers `-32601`.
/// A later MEL version adds `getProofDataV2` here.
#[rpc(server, namespace = "mel")]
pub trait MelApi {
    /// The preimages a replay needs to read the requested accumulators.
    #[method(name = "getProofDataV1")]
    async fn get_proof_data_v1(&self, request: ProofDataRequest) -> RpcResult<ProofData>;
}

/// Serves `mel_*` by recording from the parent chain, giving up
/// on a recording after `timeout`.
#[derive(Debug)]
pub struct MelApiHandler<P> {
    parent_chain: P,
    timeout: Duration,
}

impl<P> MelApiHandler<P> {
    pub fn new(parent_chain: P, timeout: Duration) -> Self {
        Self {
            parent_chain,
            timeout,
        }
    }
}

#[async_trait::async_trait]
impl<P: ParentChainProofReader + 'static> MelApiServer for MelApiHandler<P> {
    async fn get_proof_data_v1(&self, request: ProofDataRequest) -> RpcResult<ProofData> {
        // Names the request in the warnings below; the transport spans nest under it.
        let span = tracing::info_span!(
            "get_proof_data_v1",
            block_hash = %request.block_hash,
            config = %request.mel_config_address,
            delayed = ?request.delayed_indices,
            batches = ?request.batch_indices,
        );
        self.record(request).instrument(span).await
    }
}

impl<P: ParentChainProofReader> MelApiHandler<P> {
    async fn record(&self, request: ProofDataRequest) -> RpcResult<ProofData> {
        let accumulators = AccumulatorRequest {
            delayed: &request.delayed_indices,
            sequencer: &request.batch_indices,
        };
        let mut preimages = Preimages::new();
        let recording = read_and_record(
            &self.parent_chain,
            request.block_hash,
            request.mel_config_address,
            accumulators,
            &mut preimages,
        );
        match tokio::time::timeout(self.timeout, recording).await {
            Ok(Ok(_)) => Ok(ProofData { preimages }),
            // Fixed by the request: the block hash pins the chain, and the config is
            // proven against that block's state. A block the node lacks may also just
            // not have reached it yet, or the node may be on another network.
            Ok(Err(err @ RecordingError::MissingHeader { .. })) => Err(invalid_params(err)),
            Ok(Err(RecordingError::ReadBack(
                err @ (ReadError::ConfigAbsent { .. }
                | ReadError::BridgeAddressIsEmpty { .. }
                | ReadError::NotAnAddress { .. }
                | ReadError::BridgeNotAContract { .. }),
            ))) => Err(invalid_params(err)),
            // May carry parent chain detail, such as its URL, so it is only logged.
            Ok(Err(err)) => {
                tracing::warn!(%err, "recording proof data failed");
                Err(ErrorCode::InternalError.into())
            }
            Err(_) => {
                tracing::warn!(timeout = ?self.timeout, "parent chain did not answer in time");
                Err(ErrorCode::InternalError.into())
            }
        }
    }
}

/// -32602 carrying `err`'s own text, which names no parent chain detail.
fn invalid_params(err: impl std::fmt::Display) -> jsonrpsee::types::ErrorObjectOwned {
    ErrorObject::owned(INVALID_PARAMS_CODE, err.to_string(), None::<()>)
}

/// Decimal type keys, 0x-hex hash keys and 0x-hex values.
fn serialize_preimages<S: Serializer>(
    preimages: &Preimages,
    serializer: S,
) -> Result<S::Ok, S::Error> {
    let encoded: HashMap<u8, HashMap<&B256, String>> = preimages
        .iter()
        .map(|(preimage_type, bucket)| {
            let bucket = bucket
                .iter()
                .map(|(hash, value)| (hash, hex::encode_prefixed(value)))
                .collect();
            (*preimage_type as u8, bucket)
        })
        .collect();
    encoded.serialize(serializer)
}

#[cfg(test)]
mod tests {
    use arb_chain_state::PreimageType;
    use serde_json::Value;

    use super::*;

    // Pinned in nitro's `arbnode/mel` client tests too, so both sides agree on the shape.
    const REQUEST_JSON: &str = r#"{"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","melConfigAddress":"0xcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcf","delayedIndices":[0,2],"batchIndices":[1]}"#;
    const PROOF_DATA_JSON: &str = r#"{"preimages":{"0":{"0x2222222222222222222222222222222222222222222222222222222222222222":"0xdeadbeef","0x3333333333333333333333333333333333333333333333333333333333333333":"0x"},"1":{"0x4444444444444444444444444444444444444444444444444444444444444444":"0x010203"}}}"#;

    #[test]
    fn reads_the_request_go_writes() {
        let request: ProofDataRequest = serde_json::from_str(REQUEST_JSON).unwrap();

        assert_eq!(
            request,
            ProofDataRequest {
                block_hash: B256::repeat_byte(0x11),
                mel_config_address: Address::repeat_byte(0xcf),
                delayed_indices: vec![0, 2],
                batch_indices: vec![1],
            }
        );
    }

    #[test]
    fn a_nil_index_list_reads_as_empty() {
        let request: ProofDataRequest = serde_json::from_str(
            &REQUEST_JSON
                .replace("[0,2]", "null")
                .replace(r#","batchIndices":[1]"#, ""),
        )
        .unwrap();

        assert!(request.delayed_indices.is_empty());
        assert!(request.batch_indices.is_empty());
    }

    #[test]
    fn writes_preimages_as_go_reads_a_proof_data_result() {
        let preimages = HashMap::from([
            (
                PreimageType::Keccak256,
                HashMap::from([
                    (B256::repeat_byte(0x33), vec![]),
                    (B256::repeat_byte(0x22), vec![0xde, 0xad, 0xbe, 0xef]),
                ]),
            ),
            (
                PreimageType::Sha2_256,
                HashMap::from([(B256::repeat_byte(0x44), vec![1, 2, 3])]),
            ),
        ]);

        // Key order is not part of the contract, so compare the parsed documents.
        let written: Value = serde_json::to_value(ProofData { preimages }).unwrap();
        let pinned: Value = serde_json::from_str(PROOF_DATA_JSON).unwrap();
        assert_eq!(written, pinned);
    }
}
