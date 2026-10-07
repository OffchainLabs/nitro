// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Resolving the MEL config address to the Bridge it names.
//!
//! A MEL0 replay is handed a target block hash and a config address, both
//! consensus inputs the OSP authenticates. Which Bridge to read is not handed
//! over; it is proven out of the config contract's storage at that block, so
//! one replay binary serves every chain:
//!
//! ```text
//! block hash -> header -> state root -> config account leaf -> storage root
//!            -> Bridge slot -> address
//! ```

use alloy_primitives::{Address, B256};
use arb_chain_state::{BlockStateDb, PreimageResolver, StorageReadError};

use crate::{
    accumulator::AccumulatorReader,
    slots::{MEL_CONFIG_BRIDGE_SLOT, slot},
};

/// The config contract does not settle a Bridge address.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum ConfigReadError {
    /// The walk to the Bridge slot could not be completed.
    #[error(transparent)]
    Storage(#[from] StorageReadError),

    /// No account at the config address: the state proves it absent.
    #[error("no MEL config contract at {config} under state root {state_root}")]
    ConfigAbsent { config: Address, state_root: B256 },

    /// The Bridge slot is proven zero, which a configured chain never has.
    #[error("MEL config {config} holds an empty Bridge address")]
    BridgeAddressIsEmpty { config: Address },

    /// The Bridge slot holds a word wider than an address.
    #[error("MEL config {config} Bridge slot holds {word}, which is not an address")]
    NotAnAddress { config: Address, word: B256 },
}

/// The Bridge address the config contract at `config` holds in `db`'s
/// block, proven from preimages alone.
pub fn bridge_address<R: PreimageResolver>(
    db: &mut BlockStateDb<R>,
    config: Address,
) -> Result<Address, ConfigReadError> {
    if db.account(config)?.is_none() {
        return Err(ConfigReadError::ConfigAbsent {
            config,
            state_root: db.state_root(),
        });
    }
    let word = db.storage_at(config, slot(MEL_CONFIG_BRIDGE_SLOT))?;
    if word.is_zero() {
        return Err(ConfigReadError::BridgeAddressIsEmpty { config });
    }
    if word.bit_len() > 160 {
        return Err(ConfigReadError::NotAnAddress {
            config,
            word: B256::from(word),
        });
    }
    Ok(Address::from_word(B256::from(word)))
}

impl<R: PreimageResolver> AccumulatorReader<R> {
    /// [`open`](Self::open), with the Bridge proven out of the MEL config
    /// contract at `config` rather than handed in: the shape a replay uses,
    /// given only the host's block hash and config address. One database
    /// serves both reads.
    pub fn open_via_config(
        resolver: R,
        block_hash: B256,
        config: Address,
    ) -> Result<Self, ConfigReadError> {
        let mut db = BlockStateDb::open(resolver, block_hash)?;
        let bridge = bridge_address(&mut db, config)?;
        Ok(Self::from_db(db, bridge)?)
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::U256;
    use arb_chain_state::{PreimageType, Preimages, TrieWalkError};

    use super::*;
    use crate::test_utils::{
        AccountFixture, BRIDGE, MEL_CONFIG, MISSING, StateFixture, config_fixture, header_at,
        record_header_preimage, record_proof_node_preimages,
    };

    /// [`bridge_address`] on a database opened at `block_hash`.
    fn bridge_at(
        preimages: &mut Preimages,
        block_hash: B256,
        config: Address,
    ) -> Result<Address, ConfigReadError> {
        bridge_address(&mut BlockStateDb::open(preimages, block_hash)?, config)
    }

    /// The oracle a recording of `config`'s Bridge slot leaves behind, and
    /// the block hash a replay would be given.
    fn record_config(fixture: &StateFixture, config: Address) -> (Preimages, B256) {
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(config, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        (preimages, block_hash)
    }

    /// A config account holding `storage`, alongside the fixture Bridge so the
    /// state trie branches.
    fn config_with_storage(storage: impl IntoIterator<Item = (B256, U256)>) -> StateFixture {
        StateFixture::build([
            AccountFixture::with_storage(MEL_CONFIG, storage),
            AccountFixture::with_storage(BRIDGE, [(B256::repeat_byte(0x01), U256::from(5))]),
        ])
    }

    #[test]
    fn recovers_the_bridge_the_config_points_at() {
        let fixture = config_fixture();
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);

        let bridge = bridge_at(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert_eq!(bridge, BRIDGE);
    }

    /// An absent config account proves an empty storage, but that is a
    /// misconfiguration, never a chain whose Bridge is the zero address.
    #[test]
    fn an_absent_config_account_is_an_error() {
        let fixture = config_fixture();
        let (mut preimages, block_hash) = record_config(&fixture, MISSING);

        let err = bridge_at(&mut preimages, block_hash, MISSING).unwrap_err();

        assert_eq!(
            err,
            ConfigReadError::ConfigAbsent {
                config: MISSING,
                state_root: fixture.state_root(),
            }
        );
    }

    /// A deployed but never-initialized config has an account leaf and an
    /// empty storage trie. That is an empty Bridge address, not a missing contract.
    #[test]
    fn a_config_account_without_storage_has_an_empty_bridge_not_an_absent_config() {
        let fixture = config_with_storage([]);
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);

        let err = bridge_at(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert_eq!(
            err,
            ConfigReadError::BridgeAddressIsEmpty { config: MEL_CONFIG }
        );
    }

    /// Zero is what an exclusion proof reads; for the Bridge slot it means the
    /// contract was never configured, so it is refused rather than returned.
    #[test]
    fn a_zero_bridge_slot_is_empty_not_the_zero_address() {
        // A config account that exists but holds only the slot next to the Bridge's.
        let fixture = config_with_storage([(slot(MEL_CONFIG_BRIDGE_SLOT + 1), U256::from(5))]);
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);

        let err = bridge_at(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert_eq!(
            err,
            ConfigReadError::BridgeAddressIsEmpty { config: MEL_CONFIG }
        );
    }

    /// The slot is `address`-typed on chain, so the upper twelve bytes are
    /// zero; anything else is not an address and must not be truncated into one.
    #[test]
    fn a_word_with_high_bytes_set_is_not_an_address() {
        let word = U256::from_be_slice(BRIDGE.as_slice()) | (U256::from(1) << 160);
        let fixture = config_with_storage([(slot(MEL_CONFIG_BRIDGE_SLOT), word)]);
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);

        let err = bridge_at(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert_eq!(
            err,
            ConfigReadError::NotAnAddress {
                config: MEL_CONFIG,
                word: B256::from(word),
            }
        );
    }

    /// The walk's own failures surface unchanged; none of them reads as an address.
    #[test]
    fn a_missing_header_preimage_is_an_error() {
        let block_hash = B256::repeat_byte(0x42);

        let err = bridge_at(&mut Preimages::new(), block_hash, MEL_CONFIG).unwrap_err();

        assert!(matches!(
            err,
            ConfigReadError::Storage(StorageReadError::HeaderUnresolved { block_hash: h, .. })
                if h == block_hash
        ));
    }

    #[test]
    fn a_missing_account_node_is_an_error_not_an_absent_config() {
        let fixture = config_fixture();
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);
        assert!(
            preimages
                .get_mut(&PreimageType::Keccak256)
                .unwrap()
                .remove(&fixture.state_root())
                .is_some(),
            "the state trie's root node was recorded"
        );

        let err = bridge_at(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert!(matches!(
            &err,
            ConfigReadError::Storage(StorageReadError::AccountUnresolved { address, source, .. })
                if *address == MEL_CONFIG
                    && **source == TrieWalkError::MissingNode { hash: fixture.state_root() }
        ));
    }

    #[test]
    fn a_missing_slot_node_is_an_error_not_an_empty_bridge() {
        let fixture = config_fixture();
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);
        let storage_root = fixture.storage_root(MEL_CONFIG);
        assert!(
            preimages
                .get_mut(&PreimageType::Keccak256)
                .unwrap()
                .remove(&storage_root)
                .is_some(),
            "the storage trie's root node was recorded"
        );

        let err = bridge_at(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert!(matches!(
            &err,
            ConfigReadError::Storage(StorageReadError::SlotUnresolved {
                storage_root: r,
                source,
                ..
            }) if *r == storage_root
                    && **source == TrieWalkError::MissingNode { hash: storage_root }
        ));
    }

    /// Each misconfiguration stops [`AccumulatorReader::open_via_config`]
    /// before a Bridge is read, exactly as it stops [`bridge_address`].
    #[test]
    fn opening_via_an_absent_config_is_an_error() {
        let fixture = config_fixture();
        let (mut preimages, block_hash) = record_config(&fixture, MISSING);

        let err =
            AccumulatorReader::open_via_config(&mut preimages, block_hash, MISSING).unwrap_err();

        assert_eq!(
            err,
            ConfigReadError::ConfigAbsent {
                config: MISSING,
                state_root: fixture.state_root(),
            }
        );
    }

    #[test]
    fn opening_via_a_config_with_an_empty_bridge_is_an_error() {
        let fixture = config_with_storage([]);
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);

        let err =
            AccumulatorReader::open_via_config(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert_eq!(
            err,
            ConfigReadError::BridgeAddressIsEmpty { config: MEL_CONFIG }
        );
    }

    #[test]
    fn opening_via_the_config_without_a_header_preimage_is_an_error() {
        let block_hash = B256::repeat_byte(0x42);

        let err = AccumulatorReader::open_via_config(&mut Preimages::new(), block_hash, MEL_CONFIG)
            .unwrap_err();

        assert!(matches!(
            err,
            ConfigReadError::Storage(StorageReadError::HeaderUnresolved { block_hash: h, .. })
                if h == block_hash
        ));
    }

    /// The config proof alone settles the Bridge address but not the Bridge's
    /// account, so opening on it fails rather than reading empty arrays.
    #[test]
    fn opening_via_the_config_without_the_bridge_account_proof_is_an_error() {
        let fixture = config_fixture();
        let (mut preimages, block_hash) = record_config(&fixture, MEL_CONFIG);

        let err =
            AccumulatorReader::open_via_config(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

        assert!(matches!(
            &err,
            ConfigReadError::Storage(StorageReadError::AccountUnresolved {
                address,
                state_root,
                ..
            }) if *address == BRIDGE && *state_root == fixture.state_root()
        ));
    }
}
