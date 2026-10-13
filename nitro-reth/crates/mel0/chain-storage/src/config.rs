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
use arb_chain_state::{BlockStateDb, PreimageResolver};

use crate::{
    error::ReadError,
    slots::{MEL_CONFIG_BRIDGE_SLOT, slot},
};

/// The Bridge address the config contract at `config` holds in `db`'s
/// block, proven from preimages alone.
pub fn bridge_address<R: PreimageResolver>(
    db: &mut BlockStateDb<R>,
    config: Address,
) -> Result<Address, ReadError> {
    if db.account(config)?.is_none() {
        return Err(ReadError::ConfigAbsent {
            config,
            state_root: db.state_root(),
        });
    }
    let word = db.storage_at(config, slot(MEL_CONFIG_BRIDGE_SLOT))?;
    if word.is_zero() {
        return Err(ReadError::BridgeAddressIsEmpty { config });
    }
    if word.bit_len() > 160 {
        return Err(ReadError::NotAnAddress {
            config,
            word: B256::from(word),
        });
    }
    Ok(Address::from_word(B256::from(word)))
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{U256, keccak256};
    use arb_chain_state::{
        PreimageError, PreimageType, Preimages, StorageReadError, TrieWalkError,
    };

    use super::*;
    use crate::{
        ParentChainState,
        test_utils::{
            AccountFixture, BRIDGE, MEL_CONFIG, MISSING, StateFixture, bridge_fixture, header_at,
            record_header_preimage, record_proof_node_preimages,
        },
    };

    /// What a recording for a replay given `config` leaves behind: the
    /// header, `config`'s Bridge slot, and the accounts of both addresses a
    /// config here can name. Its block hash.
    fn record(fixture: &StateFixture, config: Address) -> (Preimages, B256) {
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(config, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        for bridge in [BRIDGE, MISSING] {
            record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(bridge, &[]));
        }
        (preimages, block_hash)
    }

    /// A config account holding `storage`, beside a Bridge-addressed account
    /// that has storage but no code.
    fn config_with_storage(storage: impl IntoIterator<Item = (B256, U256)>) -> StateFixture {
        StateFixture::build([
            AccountFixture::with_storage(MEL_CONFIG, storage),
            AccountFixture::with_storage(BRIDGE, [(B256::repeat_byte(0x01), U256::from(5))]),
        ])
    }

    fn address_word(address: Address) -> U256 {
        U256::from_be_slice(address.as_slice())
    }

    /// Every way a fully recorded config can fail to name a usable Bridge.
    /// Each is an error; none reads as an address or an empty inbox.
    #[test]
    fn a_config_that_names_no_usable_bridge_is_refused() {
        let no_config = bridge_fixture();
        let no_config_root = no_config.state_root();
        let wide = address_word(BRIDGE) | (U256::from(1) << 160);
        let bridge_slot = slot(MEL_CONFIG_BRIDGE_SLOT);
        let cases = [
            (
                // Proves an empty storage, but is a misconfiguration, never a
                // chain whose Bridge is the zero address.
                "no account at the config address",
                no_config,
                MISSING,
                ReadError::ConfigAbsent {
                    config: MISSING,
                    state_root: no_config_root,
                },
            ),
            (
                // An account leaf with an empty storage trie: unset, not absent.
                "a config deployed but never initialized",
                config_with_storage([]),
                MEL_CONFIG,
                ReadError::BridgeAddressIsEmpty { config: MEL_CONFIG },
            ),
            (
                // Zero is what an exclusion proof reads; it is refused.
                "a config with only the slot next to the Bridge's",
                config_with_storage([(slot(MEL_CONFIG_BRIDGE_SLOT + 1), U256::from(5))]),
                MEL_CONFIG,
                ReadError::BridgeAddressIsEmpty { config: MEL_CONFIG },
            ),
            (
                // The slot is `address`-typed, so its upper twelve bytes are
                // zero; anything else must not be truncated into an address.
                "a Bridge slot wider than an address",
                config_with_storage([(bridge_slot, wide)]),
                MEL_CONFIG,
                ReadError::NotAnAddress {
                    config: MEL_CONFIG,
                    word: B256::from(wide),
                },
            ),
            (
                // Its accumulators would read as exclusion-proven zeros.
                "a Bridge address with no account",
                config_with_storage([(bridge_slot, address_word(MISSING))]),
                MEL_CONFIG,
                ReadError::BridgeNotAContract {
                    config: MEL_CONFIG,
                    bridge: MISSING,
                },
            ),
            (
                // Storage, but no code: not a Bridge either.
                "a Bridge address holding no code",
                config_with_storage([(bridge_slot, address_word(BRIDGE))]),
                MEL_CONFIG,
                ReadError::BridgeNotAContract {
                    config: MEL_CONFIG,
                    bridge: BRIDGE,
                },
            ),
        ];

        for (name, fixture, config, want) in cases {
            let (mut preimages, block_hash) = record(&fixture, config);

            let err = ParentChainState::open(&mut preimages, block_hash, config).unwrap_err();

            assert_eq!(err, want, "{name}");
        }
    }

    /// A missing preimage is an error, never an authenticated absence: each
    /// node on the way to the Bridge surfaces as `Storage`, not as the
    /// misconfiguration its absence would otherwise prove.
    #[test]
    fn a_missing_node_is_a_storage_error_not_a_misconfiguration() {
        let fixture = bridge_fixture();
        let state_root = fixture.state_root();
        let config_root = fixture.storage_root(MEL_CONFIG);
        let bridge_leaf = keccak256(
            fixture
                .eip1186_response(BRIDGE, &[])
                .account_proof
                .last()
                .expect("the Bridge has an account proof"),
        );
        // `record` pins the fixture's state under this header.
        let block_hash = header_at(42, state_root).hash;
        let missing = |hash| Box::new(TrieWalkError::MissingNode { hash });
        let cases = [
            (
                "the header, so no state root to walk from",
                block_hash,
                StorageReadError::HeaderUnresolved {
                    block_hash,
                    source: PreimageError::NotFound {
                        preimage_type: PreimageType::Keccak256,
                        hash: block_hash,
                    },
                },
            ),
            (
                "the state root, so not an absent config",
                state_root,
                StorageReadError::AccountUnresolved {
                    address: MEL_CONFIG,
                    state_root,
                    source: missing(state_root),
                },
            ),
            (
                "the config's storage root, so not an empty Bridge address",
                config_root,
                StorageReadError::SlotUnresolved {
                    address: MEL_CONFIG,
                    slot: slot(MEL_CONFIG_BRIDGE_SLOT),
                    storage_root: config_root,
                    source: missing(config_root),
                },
            ),
            (
                "the Bridge's account leaf, so not a Bridge without a contract",
                bridge_leaf,
                StorageReadError::AccountUnresolved {
                    address: BRIDGE,
                    state_root,
                    source: missing(bridge_leaf),
                },
            ),
        ];

        for (name, dropped, want) in cases {
            let (mut preimages, recorded_block_hash) = record(&fixture, MEL_CONFIG);
            assert_eq!(recorded_block_hash, block_hash);
            assert!(
                preimages
                    .get_mut(&PreimageType::Keccak256)
                    .unwrap()
                    .remove(&dropped)
                    .is_some(),
                "{name}: the node was recorded"
            );

            let err = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap_err();

            assert_eq!(err, ReadError::Storage(want), "{name}");
        }
    }
}
