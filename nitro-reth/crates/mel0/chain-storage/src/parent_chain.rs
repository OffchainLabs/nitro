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

use crate::{config::bridge_address, error::ReadError};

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

    /// The word at `slot` of the Bridge's storage; zero when the slot is
    /// proven absent. The Bridge is the only contract the state lets callers
    /// read: the one the config names, checked at open.
    pub fn bridge_storage(&mut self, slot: B256) -> Result<B256, ReadError> {
        self.storage(self.bridge, slot)
    }

    /// The word at `slot` of `address`'s storage; zero when the slot or the
    /// whole account is proven absent.
    fn storage(&mut self, address: Address, slot: B256) -> Result<B256, ReadError> {
        Ok(B256::from(self.db.storage_at(address, slot)?))
    }
}

#[cfg(test)]
mod tests {
    use arb_chain_state::{PreimageType, Preimages};

    use super::*;
    use crate::{
        slots::{BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, MEL_CONFIG_BRIDGE_SLOT, slot},
        test_utils::{
            BRIDGE, DELAYED_ACCS, MEL_CONFIG, bridge_fixture, header_at, keccak_bucket,
            record_header_preimage, record_proof_node_preimages, word,
        },
    };

    /// Opening derives the Bridge from the config, and `bridge_storage` reads
    /// the recorded slots of the Bridge it names.
    #[test]
    fn opening_derives_the_bridge_from_the_config() {
        let fixture = bridge_fixture();
        let length_slot = slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT);
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(BRIDGE, &[length_slot]),
        );

        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert_eq!(state.config(), MEL_CONFIG);
        assert_eq!(state.bridge(), BRIDGE);
        assert_eq!(state.header().state_root, fixture.state_root());
        assert_eq!(
            state.bridge_storage(length_slot).unwrap(),
            word(DELAYED_ACCS.len() as u64)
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
}
