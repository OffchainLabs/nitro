// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Test doubles shared by the replay's unit tests.

use std::{cell::RefCell, collections::HashMap};

use alloy_primitives::{Address, B256};
use arb_wavmio::{PreimageType, WavmioOracle};

/// Serves preimages and the MEL inputs it is given, holds the global-state
/// registers, and records what replay wrote. Anything the MEL run must not touch
/// is unreachable, mirroring a host trap.
#[derive(Debug, Default)]
pub(crate) struct MockOracle {
    // What the oracle serves.
    pub(crate) target_parent_chain_block_hash: B256,
    pub(crate) preimages: HashMap<B256, Vec<u8>>,
    pub(crate) config: Address,
    pub(crate) start: (u64, u64), // inbox position, position within message
    // What replay asked for and wrote.
    pub(crate) resolved: RefCell<Vec<B256>>,
    pub(crate) last_block_hash: Option<B256>,
    pub(crate) send_root: Option<B256>,
    pub(crate) inbox_position: Option<u64>,
    pub(crate) position_within_message: Option<u64>,
}

impl MockOracle {
    pub(crate) fn starting_at(mut self, batch: u64, pos_in_batch: u64) -> Self {
        self.start = (batch, pos_in_batch);
        self
    }

    pub(crate) fn wrote_nothing(&self) -> bool {
        self.last_block_hash.is_none()
            && self.send_root.is_none()
            && self.inbox_position.is_none()
            && self.position_within_message.is_none()
    }
}

impl WavmioOracle for MockOracle {
    fn last_block_hash(&self) -> B256 {
        unreachable!("the MEL run never reads the last block hash")
    }

    fn set_last_block_hash(&mut self, hash: B256) {
        self.last_block_hash = Some(hash);
    }

    fn set_send_root(&mut self, root: B256) {
        self.send_root = Some(root);
    }

    fn target_parent_chain_block_hash(&self) -> B256 {
        self.target_parent_chain_block_hash
    }

    fn mel_config_address(&self) -> Address {
        self.config
    }

    fn inbox_position(&self) -> u64 {
        self.inbox_position.unwrap_or(self.start.0)
    }

    fn set_inbox_position(&mut self, pos: u64) {
        self.inbox_position = Some(pos);
    }

    fn position_within_message(&self) -> u64 {
        self.position_within_message.unwrap_or(self.start.1)
    }

    fn set_position_within_message(&mut self, pos: u64) {
        self.position_within_message = Some(pos);
    }

    fn read_inbox_message(&self, _msg_num: u64) -> Vec<u8> {
        unreachable!("the MEL run never reads the inbox")
    }

    fn read_delayed_inbox_message(&self, _seq_num: u64) -> Vec<u8> {
        unreachable!("the MEL run never reads the inbox")
    }

    fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8> {
        assert!(
            matches!(ty, PreimageType::Keccak256),
            "the MEL run reads only keccak preimages"
        );
        self.resolved.borrow_mut().push(hash);
        self.preimages
            .get(&hash)
            .cloned()
            .unwrap_or_else(|| panic!("no preimage served for {hash}"))
    }

    fn validate_certificate(&self, _ty: PreimageType, _hash: B256) -> bool {
        unreachable!("the MEL run never validates a certificate")
    }
}
