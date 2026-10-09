// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! One parent-chain block's state, anchored where a replay is: the block hash
//! and the MEL config address.
//!
//! Block hash → header → state root → MEL config → Bridge address, every step
//! a hash lookup through `arb-chain-state`'s [`BlockStateDb`]. What to read
//! from the Bridge is the caller's business; see
//! [`AccumulatorRequest`](crate::AccumulatorRequest).

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, KECCAK256_EMPTY};
use arb_chain_state::{BlockStateDb, PreimageResolver};

use crate::{
    config::bridge_address,
    error::ReadError,
    messages::{self, MessageReadError},
    slots::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        array_element_slot,
    },
};

/// One parent-chain block's state, read from preimages alone.
///
/// Open over `&mut preimages` natively, or a host-io resolver in the machine.
#[derive(Debug)]
pub struct ParentChainState<R> {
    db: BlockStateDb<R>,
    config: Address,
    /// Derived from `config` at open, and checked to be a contract.
    bridge: Address,
}

impl<R: PreimageResolver> ParentChainState<R> {
    /// Opens on `block_hash` with the Bridge proven out of the MEL config
    /// contract at `config`. The block hash and config address are all a
    /// replay is given.
    ///
    /// The Bridge must be a contract: a config naming an address with no
    /// account, or one without code, would otherwise read as an empty inbox.
    /// Its account is walked here, so a recording without the Bridge's account
    /// proof fails to open rather than on the first read.
    pub fn open(resolver: R, block_hash: B256, config: Address) -> Result<Self, ReadError> {
        let mut db = BlockStateDb::open(resolver, block_hash)?;
        let bridge = bridge_address(&mut db, config)?;
        let is_contract = db
            .account(bridge)?
            .is_some_and(|account| account.code_hash != KECCAK256_EMPTY);
        if !is_contract {
            return Err(ReadError::BridgeNotAContract { config, bridge });
        }
        Ok(Self { db, config, bridge })
    }

    /// The resolver the state reads through, for preimages beyond the state
    /// trie, such as the messages the Bridge's accumulators commit to.
    pub fn resolver_mut(&mut self) -> &mut R {
        self.db.resolver_mut()
    }

    /// Gives the database back, so its oracle and walked roots outlive the
    /// state's reads.
    pub fn into_db(self) -> BlockStateDb<R> {
        self.db
    }

    /// The pinned block's header.
    pub fn header(&self) -> &Header {
        self.db.header()
    }

    /// The MEL config address the state was opened with.
    pub fn config(&self) -> Address {
        self.config
    }

    /// The Bridge the config names, a contract at the pinned block.
    pub fn bridge(&self) -> Address {
        self.bridge
    }

    /// The word at `slot` of `address`'s storage; zero when the slot or the
    /// whole account is proven absent.
    pub fn storage(&mut self, address: Address, slot: B256) -> Result<B256, ReadError> {
        Ok(B256::from(self.db.storage_at(address, slot)?))
    }

    /// Batch `index`'s posted bytes, as `wavmio.ReadInboxMessage` serves them.
    pub fn sequencer_message(&mut self, index: u64) -> Result<Vec<u8>, MessageReadError> {
        let slot = array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, index);
        let acc = self.storage(self.bridge, slot)?;
        messages::sequencer_message(self.db.resolver_mut(), index, acc)
    }

    /// Delayed message `index`'s bytes, as `wavmio.ReadDelayedInboxMessage` serves them.
    pub fn delayed_message(&mut self, index: u64) -> Result<Vec<u8>, MessageReadError> {
        let slot = array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, index);
        let acc = self.storage(self.bridge, slot)?;
        messages::delayed_message(self.db.resolver_mut(), index, acc)
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::U256;
    use arb_chain_state::{PreimageType, Preimages, StorageReadError};

    use super::*;
    use crate::{
        slots::{MEL_CONFIG_BRIDGE_SLOT, slot},
        test_utils::{
            BRIDGE, MEL_CONFIG, bridge_fixture, bridge_with_accs, header_at, keccak_bucket,
            record_header_preimage, record_proof_node_preimages, sample_inbox,
        },
    };

    /// Opening derives the Bridge from the config, and `storage` reads any
    /// recorded slot, the config's own included.
    #[test]
    fn opening_derives_the_bridge_from_the_config() {
        let fixture = bridge_fixture();
        let bridge_slot = slot(MEL_CONFIG_BRIDGE_SLOT);
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(MEL_CONFIG, &[bridge_slot]),
        );
        record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(BRIDGE, &[]));

        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert_eq!(state.config(), MEL_CONFIG);
        assert_eq!(state.bridge(), BRIDGE);
        assert_eq!(state.header().state_root, fixture.state_root());
        assert_eq!(
            state.storage(MEL_CONFIG, bridge_slot).unwrap(),
            B256::from(U256::from_be_slice(BRIDGE.as_slice()))
        );
    }

    /// The resolver lent out is the one the state was opened over.
    #[test]
    fn the_resolver_is_the_one_opened_over() {
        let fixture = bridge_fixture();
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(BRIDGE, &[]));
        let header = keccak_bucket(&preimages)[&block_hash].clone();

        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert_eq!(
            state
                .resolver_mut()
                .resolve_typed_preimage(PreimageType::Keccak256, block_hash)
                .unwrap(),
            header
        );
    }

    #[test]
    fn reads_every_batch_and_delayed_message_back() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        for (n, batch) in inbox.batches.iter().enumerate() {
            assert_eq!(&state.sequencer_message(n as u64).unwrap(), batch);
        }
        for (i, msg) in inbox.delayed_messages.iter().enumerate() {
            assert_eq!(&state.delayed_message(i as u64).unwrap(), msg);
        }
    }

    /// Past the end, the exclusion proof reads zero, and no message is there.
    #[test]
    fn a_message_past_the_end_is_not_found() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();
        let batches = inbox.batches.len() as u64;
        let delayed = inbox.delayed_messages.len() as u64;

        assert_eq!(
            state.sequencer_message(batches).unwrap_err(),
            MessageReadError::BatchNotFound { index: batches }
        );
        assert_eq!(
            state.delayed_message(delayed).unwrap_err(),
            MessageReadError::DelayedMessageNotFound { index: delayed }
        );
    }

    /// Only a proven absence is a missing message.
    #[test]
    fn a_message_under_an_unprovable_accumulator_is_a_storage_error() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let storage_root =
            bridge_with_accs(&inbox.delayed_accs, &inbox.sequencer_accs).storage_root(BRIDGE);
        let bucket = preimages.get_mut(&PreimageType::Keccak256).unwrap();
        assert!(bucket.remove(&storage_root).is_some());
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert!(matches!(
            state.sequencer_message(0),
            Err(MessageReadError::Read(ReadError::Storage(
                StorageReadError::SlotUnresolved { .. }
            )))
        ));
        assert!(matches!(
            state.delayed_message(0),
            Err(MessageReadError::Read(ReadError::Storage(
                StorageReadError::SlotUnresolved { .. }
            )))
        ));
    }
}
