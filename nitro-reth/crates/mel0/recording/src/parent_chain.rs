// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Reading the parent chain for the sake of recording proofs.
//!
//! Deliberately narrow: a recorder needs a pinned header and the proofs rooted
//! in it, and nothing else.

use alloy_primitives::{Address, B256};
use alloy_provider::{Provider, RootProvider};
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, Header};
use alloy_transport::{RpcError, TransportErrorKind};

/// Something went wrong while reading the parent chain.
#[derive(Debug, thiserror::Error)]
pub enum ParentChainError {
    /// RPC call failure.
    #[error(transparent)]
    Transport(#[from] RpcError<TransportErrorKind>),
}

/// Return type for [`ParentChainProofReader`].
pub type Result<T, E = ParentChainError> = std::result::Result<T, E>;

/// Reads headers and EIP-1186 proofs from the parent chain.
///
/// A lookup that finds nothing returns `Ok(None)`; an `Err(_)` means the
/// request itself failed.
#[async_trait::async_trait]
pub trait ParentChainProofReader: Send + Sync {
    /// Returns the header of the block with the given hash.
    async fn header_by_hash(&self, hash: B256) -> Result<Option<Header>>;

    /// Returns the account and storage proofs for `address` as of the block
    /// with the given hash, one storage proof per entry of `keys`.
    ///
    /// Blocks are named by hash, never by height or a tag, because that is how
    /// a replay names them: it is handed a block hash and resolves the header
    /// from it. A height would also be ambiguous across a reorg — two blocks
    /// can share one — so proofs could arrive from a different block than the
    /// header they are checked against.
    async fn account_proof(
        &self,
        address: Address,
        keys: Vec<B256>,
        block_hash: B256,
    ) -> Result<EIP1186AccountProofResponse>;
}

/// A [`ParentChainProofReader`] that talks to a node over JSON-RPC.
#[derive(Debug)]
pub struct RpcProofReader {
    provider: RootProvider,
}

impl From<RootProvider> for RpcProofReader {
    fn from(provider: RootProvider) -> Self {
        Self { provider }
    }
}

#[async_trait::async_trait]
impl ParentChainProofReader for RpcProofReader {
    async fn header_by_hash(&self, hash: B256) -> Result<Option<Header>> {
        Ok(self
            .provider
            .get_block_by_hash(hash)
            .await?
            .map(|block| block.header))
    }

    async fn account_proof(
        &self,
        address: Address,
        keys: Vec<B256>,
        block_hash: B256,
    ) -> Result<EIP1186AccountProofResponse> {
        // `.hash()` is load-bearing: an unpinned `get_proof` defaults to
        // `latest`, which would prove against a state root nobody recorded.
        Ok(self
            .provider
            .get_proof(address, keys)
            .hash(block_hash)
            .await?)
    }
}

#[cfg(test)]
mod tests {
    use alloy_provider::mock::Asserter;
    use alloy_rpc_client::RpcClient;

    use super::*;

    fn reader(asserter: Asserter) -> RpcProofReader {
        RootProvider::new(RpcClient::mocked(asserter)).into()
    }

    fn proof() -> EIP1186AccountProofResponse {
        EIP1186AccountProofResponse {
            address: Address::repeat_byte(0xb0),
            account_proof: vec![vec![1, 2, 3].into()],
            ..Default::default()
        }
    }

    #[tokio::test]
    async fn account_proof_deserializes_the_response() {
        let expected = proof();
        let asserter = Asserter::new();
        asserter.push_success(&expected);

        let got = reader(asserter)
            .account_proof(
                expected.address,
                vec![B256::repeat_byte(7)],
                B256::repeat_byte(9),
            )
            .await
            .unwrap();

        assert_eq!(got, expected);
    }

    #[tokio::test]
    async fn account_proof_propagates_a_transport_error() {
        let asserter = Asserter::new();
        asserter.push_failure_msg("boom");

        let err = reader(asserter)
            .account_proof(Address::ZERO, vec![], B256::repeat_byte(9))
            .await
            .unwrap_err();

        assert!(matches!(err, ParentChainError::Transport(_)));
        assert!(err.to_string().contains("boom"));
    }

    #[tokio::test]
    async fn header_by_hash_returns_the_block_header() {
        let inner = alloy_consensus::Header {
            number: 42,
            ..Default::default()
        };
        let header = Header {
            hash: inner.hash_slow(),
            inner,
            ..Default::default()
        };
        let block: alloy_rpc_types_eth::Block = alloy_rpc_types_eth::Block::new(
            header.clone(),
            alloy_rpc_types_eth::BlockTransactions::Hashes(vec![]),
        );
        let asserter = Asserter::new();
        asserter.push_success(&block);

        let got = reader(asserter).header_by_hash(header.hash).await.unwrap();

        assert_eq!(got, Some(header));
    }

    #[tokio::test]
    async fn header_by_hash_returns_none_when_the_block_is_missing() {
        let asserter = Asserter::new();
        asserter.push_success(&Option::<alloy_rpc_types_eth::Block>::None);

        let got = reader(asserter)
            .header_by_hash(B256::repeat_byte(9))
            .await
            .unwrap();

        assert!(got.is_none());
    }

    /// The request that actually goes out must name the pinned block. An
    /// unpinned `get_proof` silently defaults to `latest`, which compiles and
    /// works and proves against the wrong state — so assert the wire form,
    /// which [`Asserter`] alone cannot see (it only replays queued responses
    /// and never inspects the request).
    #[tokio::test]
    async fn account_proof_asks_for_the_pinned_block_hash_and_slots() {
        use std::sync::{Arc, Mutex};

        use alloy_json_rpc::{RequestPacket, ResponsePacket};
        use alloy_transport::{TransportError, TransportFut};

        #[derive(Clone)]
        struct Capture {
            seen: Arc<Mutex<Vec<serde_json::Value>>>,
            asserter: Asserter,
        }

        impl tower::Service<RequestPacket> for Capture {
            type Response = ResponsePacket;
            type Error = TransportError;
            type Future = TransportFut<'static>;

            fn poll_ready(
                &mut self,
                _cx: &mut std::task::Context<'_>,
            ) -> std::task::Poll<Result<(), Self::Error>> {
                std::task::Poll::Ready(Ok(()))
            }

            fn call(&mut self, req: RequestPacket) -> Self::Future {
                if let RequestPacket::Single(ref single) = req {
                    let params = single
                        .params()
                        .map(|raw| serde_json::from_str(raw.get()).unwrap())
                        .unwrap_or(serde_json::Value::Null);
                    self.seen.lock().unwrap().push(serde_json::json!({
                        "method": single.method(),
                        "params": params,
                    }));
                }
                let mut inner = alloy_transport::mock::MockTransport::new(self.asserter.clone());
                tower::Service::call(&mut inner, req)
            }
        }

        let seen = Arc::new(Mutex::new(Vec::new()));
        let asserter = Asserter::new();
        asserter.push_success(&proof());
        let transport = Capture {
            seen: seen.clone(),
            asserter,
        };
        let reader: RpcProofReader = RootProvider::new(RpcClient::new(transport, true)).into();

        let slot = B256::repeat_byte(7);
        let block = B256::repeat_byte(0x9a);
        reader
            .account_proof(Address::repeat_byte(0xb0), vec![slot], block)
            .await
            .unwrap();

        let calls = seen.lock().unwrap().clone();
        assert_eq!(calls.len(), 1);
        assert_eq!(calls[0]["method"], "eth_getProof");
        let params = &calls[0]["params"];
        assert_eq!(params[0], format!("{:?}", Address::repeat_byte(0xb0)));
        assert_eq!(params[1][0], format!("{slot:?}"));
        assert_eq!(
            params[2]["blockHash"],
            format!("{block:?}"),
            "the block must be named by hash, never by height or a tag such as \"latest\""
        );
    }
}
