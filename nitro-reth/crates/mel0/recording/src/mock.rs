// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! An in-memory parent chain, for tests.

use std::{collections::HashMap, sync::Mutex};

use alloy_primitives::{Address, B256};
use alloy_rpc_types_eth::{EIP1186AccountProofResponse, Header};
use alloy_transport::RpcError;
use mel0_chain_storage::test_utils::StateFixture;

use crate::parent_chain::{ParentChainError, ParentChainProofReader, Result};

/// One recorded [`ParentChainProofReader::account_proof`] call.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProofCall {
    pub address: Address,
    pub keys: Vec<B256>,
    pub block_hash: B256,
}

/// A [`ParentChainProofReader`] serving canned data.
///
/// Data goes in through the `with_*` builders and comes back out through the
/// trait. Every call is logged, so tests can assert what was asked for — above
/// all which block it was pinned to.
#[derive(Debug, Default)]
pub struct MockProofReader {
    headers: HashMap<B256, Header>,
    proofs: HashMap<(Address, B256), EIP1186AccountProofResponse>,
    fixtures: HashMap<B256, StateFixture>,
    proof_calls: Mutex<Vec<ProofCall>>,
    error: Mutex<Option<String>>,
}

impl MockProofReader {
    pub fn new() -> Self {
        Self::default()
    }

    /// Registers a header, indexed by its hash.
    pub fn with_header(&mut self, header: Header) -> &mut Self {
        self.headers.insert(header.hash, header);
        self
    }

    /// Registers an `eth_getProof` response for `(resp.address, block_hash)`.
    pub fn with_proof(&mut self, block_hash: B256, resp: EIP1186AccountProofResponse) -> &mut Self {
        self.proofs.insert((resp.address, block_hash), resp);
        self
    }

    /// Answers proofs for `block_hash` from `fixture`, computed per request.
    ///
    /// Unlike [`Self::with_proof`] a test need not enumerate the slots it will
    /// ask for, and a slot the fixture does not hold comes back as an exclusion
    /// proof — what a real node does, where [`Self::with_proof`] would error.
    pub fn with_state_fixture(&mut self, block_hash: B256, fixture: StateFixture) -> &mut Self {
        self.fixtures.insert(block_hash, fixture);
        self
    }

    /// The proof calls made so far, in order.
    ///
    /// Like [`Self::set_error`] this takes `&self`, so it can be read through a
    /// shared handle while the reader is in use.
    pub fn proof_calls(&self) -> Vec<ProofCall> {
        self.proof_calls.lock().unwrap().clone()
    }

    /// Injects (or clears) an error returned by every read.
    pub fn set_error(&self, err: Option<impl Into<String>>) {
        *self.error.lock().unwrap() = err.map(Into::into);
    }

    fn check_error(&self) -> Result<()> {
        match self.error.lock().unwrap().clone() {
            Some(msg) => Err(transport(&msg)),
            None => Ok(()),
        }
    }
}

#[async_trait::async_trait]
impl ParentChainProofReader for MockProofReader {
    async fn header_by_hash(&self, hash: B256) -> Result<Option<Header>> {
        self.check_error()?;
        Ok(self.headers.get(&hash).cloned())
    }

    async fn account_proof(
        &self,
        address: Address,
        keys: Vec<B256>,
        block_hash: B256,
    ) -> Result<EIP1186AccountProofResponse> {
        self.proof_calls.lock().unwrap().push(ProofCall {
            address,
            keys: keys.clone(),
            block_hash,
        });
        self.check_error()?;

        if let Some(fixture) = self.fixtures.get(&block_hash) {
            return Ok(fixture.eip1186_response(address, &keys));
        }

        let Some(stored) = self.proofs.get(&(address, block_hash)) else {
            return Err(transport(&format!(
                "no proof registered for {address} at block {block_hash}"
            )));
        };

        // A real node echoes one storage proof per requested key, in request
        // order. Reproduce that, so callers' alignment checks are exercised.
        let mut storage_proof = Vec::with_capacity(keys.len());
        for key in &keys {
            let Some(sp) = stored
                .storage_proof
                .iter()
                .find(|sp| sp.key.as_b256() == *key)
            else {
                return Err(transport(&format!(
                    "no storage proof registered for {address} slot {key} at block {block_hash}"
                )));
            };
            storage_proof.push(sp.clone());
        }

        Ok(EIP1186AccountProofResponse {
            storage_proof,
            ..stored.clone()
        })
    }
}

fn transport(msg: &str) -> ParentChainError {
    ParentChainError::Transport(RpcError::local_usage_str(msg))
}

#[cfg(test)]
mod tests {
    use alloy_rpc_types_eth::EIP1186StorageProof;

    use super::*;

    const BRIDGE: Address = Address::repeat_byte(0xb0);

    fn proof_with_slots(slots: &[u8]) -> EIP1186AccountProofResponse {
        EIP1186AccountProofResponse {
            address: BRIDGE,
            storage_proof: slots
                .iter()
                .map(|s| EIP1186StorageProof {
                    key: B256::repeat_byte(*s).into(),
                    ..Default::default()
                })
                .collect(),
            ..Default::default()
        }
    }

    #[tokio::test]
    async fn returns_storage_proofs_in_the_order_they_were_requested() {
        let mut mock = MockProofReader::new();
        mock.with_proof(B256::repeat_byte(9), proof_with_slots(&[1, 2]));

        let got = mock
            .account_proof(
                BRIDGE,
                vec![B256::repeat_byte(2), B256::repeat_byte(1)],
                B256::repeat_byte(9),
            )
            .await
            .unwrap();

        let keys: Vec<_> = got
            .storage_proof
            .iter()
            .map(|sp| sp.key.as_b256())
            .collect();
        assert_eq!(keys, vec![B256::repeat_byte(2), B256::repeat_byte(1)]);
    }

    #[tokio::test]
    async fn an_unregistered_proof_is_an_error() {
        let mock = MockProofReader::new();

        let err = mock
            .account_proof(BRIDGE, vec![], B256::repeat_byte(9))
            .await
            .unwrap_err();

        assert!(err.to_string().contains("no proof registered"));
    }

    #[tokio::test]
    async fn logs_every_call_with_its_keys_and_block() {
        let mut mock = MockProofReader::new();
        mock.with_proof(B256::repeat_byte(9), proof_with_slots(&[1]));

        mock.account_proof(BRIDGE, vec![B256::repeat_byte(1)], B256::repeat_byte(9))
            .await
            .unwrap();

        assert_eq!(
            mock.proof_calls(),
            vec![ProofCall {
                address: BRIDGE,
                keys: vec![B256::repeat_byte(1)],
                block_hash: B256::repeat_byte(9),
            }]
        );
    }

    #[tokio::test]
    async fn an_injected_error_fails_reads_then_clears() {
        let mut mock = MockProofReader::new();
        mock.with_proof(B256::repeat_byte(9), proof_with_slots(&[]));

        mock.set_error(Some("boom"));
        let err = mock
            .account_proof(BRIDGE, vec![], B256::repeat_byte(9))
            .await
            .unwrap_err();
        assert!(err.to_string().contains("boom"));

        mock.set_error(None::<String>);
        assert!(
            mock.account_proof(BRIDGE, vec![], B256::repeat_byte(9))
                .await
                .is_ok()
        );
    }
}
