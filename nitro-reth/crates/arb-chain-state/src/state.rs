// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Header, account and storage reads over a [`PreimageResolver`].
//!
//! Mirrors Go `cmd/replay`'s `getBlockHeaderByHash` and the state reads after
//! it. The header's hash is the one that comes from outside the walk, so its
//! bytes are hashed before decoding; everything below is content-addressed.

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, U256, keccak256};
use alloy_trie::{EMPTY_ROOT_HASH, TrieAccount};
use arb_da_provider::PreimageType;

use crate::{
    resolver::{PreimageError, PreimageResolver},
    trie::{TrieWalkError, read_trie_value},
};

/// The preimages do not settle a read: an incomplete or malformed proof.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum StorageReadError {
    #[error("no header preimage for block {block_hash}: {source}")]
    HeaderUnresolved {
        block_hash: B256,
        source: PreimageError,
    },

    #[error("the bytes served for block {block_hash} hash to {computed}")]
    HeaderPreimageMismatch { block_hash: B256, computed: B256 },

    #[error("the header preimage for block {block_hash} is not a valid header: {source}")]
    MalformedHeader {
        block_hash: B256,
        #[source]
        source: alloy_rlp::Error,
    },

    #[error("cannot resolve account {address} under state root {state_root}: {source}")]
    AccountUnresolved {
        address: Address,
        state_root: B256,
        source: Box<TrieWalkError>,
    },

    #[error("cannot resolve {address} slot {slot} under storage root {storage_root}: {source}")]
    SlotUnresolved {
        address: Address,
        slot: B256,
        storage_root: B256,
        source: Box<TrieWalkError>,
    },

    #[error("account leaf for {address} is not a valid account: {source}")]
    MalformedAccountLeaf {
        address: Address,
        #[source]
        source: alloy_rlp::Error,
    },

    #[error("storage leaf for {address} slot {slot} is not a valid word: {source}")]
    MalformedStorageLeaf {
        address: Address,
        slot: B256,
        #[source]
        source: alloy_rlp::Error,
    },
}

/// The header whose hash is `block_hash`, hashed before it is decoded.
pub(crate) fn resolve_header<R: PreimageResolver>(
    resolver: &mut R,
    block_hash: B256,
) -> Result<Header, StorageReadError> {
    let bytes = resolver
        .resolve_typed_preimage(PreimageType::Keccak256, block_hash)
        .map_err(|source| StorageReadError::HeaderUnresolved { block_hash, source })?;
    let computed = keccak256(&bytes);
    if computed != block_hash {
        return Err(StorageReadError::HeaderPreimageMismatch {
            block_hash,
            computed,
        });
    }
    alloy_rlp::decode_exact::<Header>(&bytes).map_err(|err| StorageReadError::MalformedHeader {
        block_hash,
        source: err,
    })
}

/// `account`'s leaf under `state_root`; `None` if proven absent.
pub(crate) fn trie_account_of<R: PreimageResolver>(
    resolver: &mut R,
    state_root: B256,
    account: Address,
) -> Result<Option<TrieAccount>, StorageReadError> {
    let leaf = read_trie_value(resolver, state_root, keccak256(account)).map_err(|source| {
        StorageReadError::AccountUnresolved {
            address: account,
            state_root,
            source: Box::new(source),
        }
    })?;
    leaf.map(|bytes| {
        alloy_rlp::decode_exact::<TrieAccount>(&bytes).map_err(|err| {
            StorageReadError::MalformedAccountLeaf {
                address: account,
                source: err,
            }
        })
    })
    .transpose()
}

/// `account`'s storage root under `state_root`; the empty root if absent.
pub(crate) fn storage_root_of<R: PreimageResolver>(
    resolver: &mut R,
    state_root: B256,
    account: Address,
) -> Result<B256, StorageReadError> {
    Ok(trie_account_of(resolver, state_root, account)?
        .map_or(EMPTY_ROOT_HASH, |account| account.storage_root))
}

/// The word at `slot` under `storage_root`; zero if proven absent.
pub(crate) fn storage_word<R: PreimageResolver>(
    resolver: &mut R,
    account: Address,
    storage_root: B256,
    slot: B256,
) -> Result<U256, StorageReadError> {
    let leaf = read_trie_value(resolver, storage_root, keccak256(slot)).map_err(|source| {
        StorageReadError::SlotUnresolved {
            address: account,
            slot,
            storage_root,
            source: Box::new(source),
        }
    })?;
    match leaf {
        Some(bytes) => alloy_rlp::decode_exact::<U256>(&bytes).map_err(|err| {
            StorageReadError::MalformedStorageLeaf {
                address: account,
                slot,
                source: err,
            }
        }),
        None => Ok(U256::ZERO),
    }
}

#[cfg(test)]
mod tests {
    use alloy_rlp::EMPTY_LIST_CODE;
    use arb_da_provider::{Preimages, record_preimage};

    use super::*;
    use crate::test_utils::{header_at, leaf_trie, record_header_preimage};

    const ACCOUNT: Address = Address::repeat_byte(0xaa);

    #[test]
    fn resolve_header_returns_the_recorded_header() {
        let header = header_at(42, B256::repeat_byte(0x22));
        let mut preimages = Preimages::new();
        let block_hash = record_header_preimage(&mut preimages, &header);

        assert_eq!(
            resolve_header(&mut preimages, block_hash).unwrap(),
            header.inner
        );
    }

    #[test]
    fn resolve_header_reports_a_missing_preimage_rather_than_guessing() {
        let block_hash = B256::repeat_byte(0x42);

        let err = resolve_header(&mut Preimages::new(), block_hash).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::HeaderUnresolved { block_hash: h, .. } if h == block_hash
        ));
    }

    /// A perfectly valid header — just not the block's — must be refused.
    #[test]
    fn resolve_header_refuses_a_header_filed_under_another_blocks_hash() {
        let mut preimages = Preimages::new();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, B256::repeat_byte(0x22)));
        let other = header_at(43, B256::repeat_byte(0x33));
        preimages
            .get_mut(&PreimageType::Keccak256)
            .unwrap()
            .insert(block_hash, alloy_rlp::encode(&other.inner));

        let err = resolve_header(&mut preimages, block_hash).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::HeaderPreimageMismatch { block_hash: h, computed }
                if h == block_hash && computed == other.hash
        ));
    }

    /// Hash checked before decode: garbage is a mismatch, never a panic.
    #[test]
    fn resolve_header_returns_hash_mismatch_not_decode_error_for_garbage() {
        let block_hash = B256::repeat_byte(0x42);
        let mut preimages = Preimages::new();
        record_preimage(
            &mut preimages,
            PreimageType::Keccak256,
            block_hash,
            vec![0xff; 7],
        );

        let err = resolve_header(&mut preimages, block_hash).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::HeaderPreimageMismatch { .. }
        ));
    }

    #[test]
    fn resolve_header_returns_malformed_for_non_header_bytes_with_the_hash() {
        let garbage = vec![0xc0]; // an empty list
        let block_hash = keccak256(&garbage);
        let mut preimages = Preimages::new();
        record_preimage(&mut preimages, PreimageType::Keccak256, block_hash, garbage);

        let err = resolve_header(&mut preimages, block_hash).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedHeader { block_hash: h, .. } if h == block_hash
        ));
    }

    /// These strings reach logs through `ProofError::Read`, and every other
    /// error test matches the variant only, so a garbled message would pass.
    #[test]
    fn storage_read_error_displays_every_variant_as_intended() {
        let hash = B256::repeat_byte(0x11);
        let root = B256::repeat_byte(0x22);
        let slot_key = B256::repeat_byte(0x33);
        let missing = || TrieWalkError::MissingNode { hash };
        let missing_text = missing().to_string();

        let cases = [
            (
                StorageReadError::HeaderUnresolved {
                    block_hash: hash,
                    source: PreimageError::NotFound {
                        preimage_type: PreimageType::Keccak256,
                        hash,
                    },
                },
                format!(
                    "no header preimage for block {hash}: no Keccak256 preimage recorded for {hash}"
                ),
            ),
            (
                StorageReadError::HeaderPreimageMismatch {
                    block_hash: hash,
                    computed: root,
                },
                format!("the bytes served for block {hash} hash to {root}"),
            ),
            (
                StorageReadError::MalformedHeader {
                    block_hash: hash,
                    source: alloy_rlp::Error::InputTooShort,
                },
                format!(
                    "the header preimage for block {hash} is not a valid header: input too short"
                ),
            ),
            (
                StorageReadError::AccountUnresolved {
                    address: ACCOUNT,
                    state_root: root,
                    source: Box::new(missing()),
                },
                format!("cannot resolve account {ACCOUNT} under state root {root}: {missing_text}"),
            ),
            (
                StorageReadError::SlotUnresolved {
                    address: ACCOUNT,
                    slot: slot_key,
                    storage_root: root,
                    source: Box::new(missing()),
                },
                format!(
                    "cannot resolve {ACCOUNT} slot {slot_key} under storage root {root}: {missing_text}"
                ),
            ),
            (
                StorageReadError::MalformedAccountLeaf {
                    address: ACCOUNT,
                    source: alloy_rlp::Error::UnexpectedString,
                },
                format!("account leaf for {ACCOUNT} is not a valid account: unexpected string"),
            ),
            (
                StorageReadError::MalformedStorageLeaf {
                    address: ACCOUNT,
                    slot: slot_key,
                    source: alloy_rlp::Error::UnexpectedList,
                },
                format!(
                    "storage leaf for {ACCOUNT} slot {slot_key} is not a valid word: unexpected list"
                ),
            ),
        ];

        for (err, want) in cases {
            assert_eq!(err.to_string(), want);
        }
    }

    const SLOT: B256 = B256::repeat_byte(0x44);

    /// A one-leaf trie holding `value` at `hashed_key`, recorded; its root.
    fn one_leaf(preimages: &mut Preimages, hashed_key: B256, value: Vec<u8>) -> B256 {
        let (root, node) = leaf_trie(hashed_key, value);
        record_preimage(preimages, PreimageType::Keccak256, root, node);
        root
    }

    /// An undecodable account leaf must not read as an absent account, whose
    /// storage would then read as all zeros.
    #[test]
    fn trie_account_of_returns_error_for_malformed_account_leaf() {
        let mut preimages = Preimages::new();
        // An empty list is not an account.
        let state_root = one_leaf(&mut preimages, keccak256(ACCOUNT), vec![EMPTY_LIST_CODE]);

        let err = trie_account_of(&mut preimages, state_root, ACCOUNT).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedAccountLeaf { address, .. } if address == ACCOUNT
        ));
    }

    #[test]
    fn storage_word_returns_error_for_malformed_storage_leaf() {
        let mut preimages = Preimages::new();
        // A list is not a word.
        let storage_root = one_leaf(&mut preimages, keccak256(SLOT), vec![EMPTY_LIST_CODE]);

        let err = storage_word(&mut preimages, ACCOUNT, storage_root, SLOT).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedStorageLeaf { address, slot, .. }
                if address == ACCOUNT && slot == SLOT
        ));
    }

    /// Trailing bytes after a valid word are a place two replay implementations
    /// could disagree, so the decode consumes the leaf exactly.
    #[test]
    fn storage_word_returns_error_for_trailing_bytes_after_the_word() {
        let mut preimages = Preimages::new();
        let mut value = alloy_rlp::encode(U256::from(5));
        value.push(0xff);
        let storage_root = one_leaf(&mut preimages, keccak256(SLOT), value);

        let err = storage_word(&mut preimages, ACCOUNT, storage_root, SLOT).unwrap_err();

        assert!(matches!(
            err,
            StorageReadError::MalformedStorageLeaf { slot, .. } if slot == SLOT
        ));
    }
}
