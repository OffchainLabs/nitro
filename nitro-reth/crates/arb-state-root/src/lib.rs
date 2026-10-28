// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Computing a block's post-state root.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use alloy_primitives::{B256, map::B256Map};
use alloy_rlp::Decodable;
use alloy_trie::{EMPTY_ROOT_HASH, Nibbles};
use arb_chain_state::{PreimageResolver, TrieWalkError, read_proof_nodes};
use reth_primitives_traits::Account;
use reth_trie_common::{
    HashedPostState, HashedStorage, MultiProof, StorageMultiProof, TrieAccount,
};
use reth_trie_sparse::{
    SparseStateTrie,
    errors::{
        SparseStateTrieError, SparseStateTrieErrorKind, SparseStateTrieResult, SparseTrieErrorKind,
    },
};

/// Nothing the oracle serves settles the new root.
#[derive(Debug, thiserror::Error)]
pub enum StateRootError {
    #[error("cannot read the state trie at {path:?}: {source}")]
    StateUnreadable {
        path: Nibbles,
        #[source]
        source: Box<TrieWalkError>,
    },

    #[error("cannot read {account}'s storage trie at {path:?}: {source}")]
    StorageUnreadable {
        account: B256,
        path: Nibbles,
        #[source]
        source: Box<TrieWalkError>,
    },

    #[error("sparse trie: {0}")]
    SparseTrie(#[from] SparseStateTrieError),

    #[error("revealing {path:?} did not satisfy the trie that asked for it")]
    RevealMadeNoProgress { path: Nibbles },
}

/// The state root after `post_state` is applied to the trie under
/// `parent_state_root`, resolving the nodes it needs from `resolver`.
pub fn state_root<R: PreimageResolver>(
    resolver: &R,
    parent_state_root: B256,
    post_state: &HashedPostState,
) -> Result<B256, StateRootError> {
    let mut trie: SparseStateTrie = Default::default();
    trie.set_updates(false);
    let state = TrieRoot::State {
        root: parent_state_root,
    };
    reveal_path(&mut trie, resolver, &state, Nibbles::new())?;

    for account in touched_accounts(post_state) {
        let storage_root = reveal_account(&mut trie, resolver, parent_state_root, account)?;

        if let Some(storage) = post_state.storages.get(&account) {
            apply_storage(&mut trie, resolver, account, storage_root, storage)?;
        }

        let kept = match post_state.accounts.get(&account) {
            Some(Some(info)) => {
                keep_account(&mut trie, resolver, &state, account, info)?;
                true
            }
            Some(None) => false,
            None => with_reveal(&mut trie, resolver, &state, |trie| {
                trie.update_account_storage_root(account)
            })?,
        };
        if !kept {
            remove_account(&mut trie, resolver, &state, account)?;
        }
    }

    Ok(trie.root()?)
}

/// Writes `info`'s leaf, keeping it even when the account is empty.
fn keep_account<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    state: &TrieRoot,
    account: B256,
    info: &Account,
) -> Result<(), StateRootError> {
    let written = with_reveal(trie, resolver, state, |trie| {
        trie.update_account(account, *info)
    })?;
    if !written {
        let leaf = alloy_rlp::encode(info.into_trie_account(EMPTY_ROOT_HASH));
        with_reveal(trie, resolver, state, |trie| {
            trie.update_account_leaf(Nibbles::unpack(account), leaf.clone())
        })?;
    }
    Ok(())
}

/// Every account the change set names, whether its info moved, its storage
/// moved, or both.
fn touched_accounts(post_state: &HashedPostState) -> Vec<B256> {
    let mut accounts: Vec<B256> = post_state
        .accounts
        .keys()
        .chain(post_state.storages.keys())
        .copied()
        .collect();
    accounts.sort_unstable();
    accounts.dedup();
    accounts
}

/// Reveals `account`'s leaf in the state trie, returning the storage root it
/// names.
fn reveal_account<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    parent_state_root: B256,
    account: B256,
) -> Result<B256, StateRootError> {
    let target = TrieRoot::State {
        root: parent_state_root,
    };
    reveal_path(trie, resolver, &target, Nibbles::unpack(account))?;

    let Some(leaf) = trie.get_account_value(&account) else {
        return Ok(EMPTY_ROOT_HASH);
    };
    Ok(TrieAccount::decode(&mut &leaf[..])
        .map_err(|err| StateRootError::SparseTrie(err.into()))?
        .storage_root)
}

fn apply_storage<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    account: B256,
    storage_root: B256,
    storage: &HashedStorage,
) -> Result<(), StateRootError> {
    // A wipe discards the old trie, so its nodes are never read and never had
    // to be recorded.
    let root = if storage.wiped {
        EMPTY_ROOT_HASH
    } else {
        storage_root
    };
    let target = TrieRoot::Storage { account, root };

    // `Blind` is not retriable, so the trie exists before the first leaf op.
    reveal_path(trie, resolver, &target, Nibbles::new())?;

    for (slot, value) in &storage.storage {
        let path = Nibbles::unpack(slot);
        if value.is_zero() {
            with_reveal(trie, resolver, &target, |trie| {
                trie.remove_storage_leaf(account, &path)
            })?;
        } else {
            let encoded = alloy_rlp::encode(value);
            with_reveal(trie, resolver, &target, |trie| {
                trie.update_storage_leaf(account, path, encoded.clone())
            })?;
        }
    }

    Ok(())
}

fn remove_account<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    state: &TrieRoot,
    account: B256,
) -> Result<(), StateRootError> {
    with_reveal(trie, resolver, state, |trie| {
        trie.remove_account_leaf(&Nibbles::unpack(account))
    })
}

/// Which trie a reveal walks, and the root it walks from.
#[derive(Debug)]
enum TrieRoot {
    State { root: B256 },
    Storage { account: B256, root: B256 },
}

/// Runs `op`, revealing whatever node it asks for, until it stops asking.
fn with_reveal<R: PreimageResolver, T>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    target: &TrieRoot,
    mut op: impl FnMut(&mut SparseStateTrie) -> SparseStateTrieResult<T>,
) -> Result<T, StateRootError> {
    let mut last = None;
    loop {
        let err = match op(trie) {
            Ok(value) => return Ok(value),
            Err(err) => err,
        };
        let Some(path) = blinded_path(&err) else {
            return Err(StateRootError::SparseTrie(err));
        };
        if last == Some(path) {
            return Err(StateRootError::RevealMadeNoProgress { path });
        }
        reveal_path(trie, resolver, target, path)?;
        last = Some(path);
    }
}

/// The path of the node `err` waits on, if that is all that is wrong with it.
fn blinded_path(err: &SparseStateTrieError) -> Option<Nibbles> {
    let kind = match err.kind() {
        SparseStateTrieErrorKind::Sparse(kind) => kind,
        SparseStateTrieErrorKind::SparseStorageTrie(_, kind) => kind,
        _ => return None,
    };
    match kind {
        SparseTrieErrorKind::BlindedNode(path) => Some(*path),
        _ => None,
    }
}

fn reveal_path<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    target: &TrieRoot,
    path: Nibbles,
) -> Result<(), StateRootError> {
    match *target {
        TrieRoot::State { root } => {
            let account_subtree = read_proof_nodes(resolver, root, &path).map_err(|source| {
                StateRootError::StateUnreadable {
                    path,
                    source: Box::new(source),
                }
            })?;
            trie.reveal_multiproof(MultiProof {
                account_subtree,
                ..Default::default()
            })?;
        }
        TrieRoot::Storage { account, root } => {
            let subtree = read_proof_nodes(resolver, root, &path).map_err(|source| {
                StateRootError::StorageUnreadable {
                    account,
                    path,
                    source: Box::new(source),
                }
            })?;
            trie.reveal_multiproof(MultiProof {
                storages: B256Map::from_iter([(
                    account,
                    StorageMultiProof {
                        root,
                        subtree,
                        branch_node_masks: Default::default(),
                    },
                )]),
                ..Default::default()
            })?;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{Address, U256, keccak256};
    use arb_chain_state::{
        Preimages,
        test_utils::{AccountFixture, StateFixture},
    };
    use reth_primitives_traits::Account;

    use super::*;

    fn addr(byte: u8) -> Address {
        Address::repeat_byte(byte)
    }

    fn slot(byte: u8) -> B256 {
        B256::repeat_byte(byte)
    }

    fn storage_change(
        address: Address,
        wiped: bool,
        slots: impl IntoIterator<Item = (B256, U256)>,
    ) -> HashedPostState {
        HashedPostState {
            accounts: B256Map::default(),
            storages: B256Map::from_iter([(
                keccak256(address),
                HashedStorage {
                    wiped,
                    storage: slots
                        .into_iter()
                        .map(|(slot, value)| (keccak256(slot), value))
                        .collect(),
                },
            )]),
        }
    }

    #[test]
    fn an_empty_account_the_change_set_still_carries_keeps_its_leaf() {
        let zombie = addr(0xaa);
        let other = addr(0xbb);

        let before = StateFixture::build([
            AccountFixture::with_storage(zombie, []),
            AccountFixture::with_storage(other, []),
        ]);

        let mut emptied = AccountFixture::with_storage(zombie, []);
        emptied.nonce = 0;
        emptied.balance = U256::ZERO;
        let after = StateFixture::build([emptied, AccountFixture::with_storage(other, [])]);

        assert_root(
            before,
            HashedPostState {
                accounts: [(keccak256(zombie), Some(Account::default()))]
                    .into_iter()
                    .collect(),
                storages: Default::default(),
            },
            after,
        );
    }

    /// Applies `post` to `before` through the oracle, against a fixture built
    /// straight from the intended post-state.
    fn assert_root(before: StateFixture, post: HashedPostState, after: StateFixture) {
        let mut preimages = Preimages::new();
        before.record_all(&mut preimages);

        assert_eq!(
            state_root(&preimages, before.state_root(), &post).unwrap(),
            after.state_root()
        );
    }

    #[test]
    fn an_updated_balance_and_slot_reach_the_post_state_root() {
        let before = StateFixture::build([
            AccountFixture::with_storage(addr(0xaa), [(slot(1), U256::from(7))]),
            AccountFixture::with_storage(addr(0xbb), []),
        ]);
        let after = StateFixture::build([
            AccountFixture {
                balance: U256::from(99),
                ..AccountFixture::with_storage(addr(0xaa), [(slot(1), U256::from(8))])
            },
            AccountFixture::with_storage(addr(0xbb), []),
        ]);

        let mut post = storage_change(addr(0xaa), false, [(slot(1), U256::from(8))]);
        post.accounts.insert(
            keccak256(addr(0xaa)),
            Some(Account {
                nonce: 1,
                balance: U256::from(99),
                bytecode_hash: None,
            }),
        );

        assert_root(before, post, after);
    }

    #[test]
    fn a_deletion_that_collapses_a_branch_reaches_the_post_state_root() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7)), (slot(2), U256::from(9))],
        )]);
        let after = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7))],
        )]);

        let post = storage_change(addr(0xaa), false, [(slot(2), U256::ZERO)]);

        assert_root(before, post, after);
    }

    #[test]
    fn a_wiped_trie_keeps_only_what_was_written_after_it() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7)), (slot(2), U256::from(9))],
        )]);
        let after = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(3), U256::from(5))],
        )]);

        let post = storage_change(addr(0xaa), true, [(slot(3), U256::from(5))]);

        assert_root(before, post, after);
    }

    #[test]
    fn an_empty_change_set_keeps_the_parent_root() {
        assert_root(
            StateFixture::build([AccountFixture::with_storage(addr(0xaa), [])]),
            HashedPostState::default(),
            StateFixture::build([AccountFixture::with_storage(addr(0xaa), [])]),
        );
    }

    #[test]
    fn a_new_account_in_an_empty_trie() {
        let before = StateFixture::build([]);
        let after = StateFixture::build([AccountFixture::with_storage(addr(0xbb), [])]);

        let post = HashedPostState {
            accounts: B256Map::from_iter([(
                keccak256(addr(0xbb)),
                Some(Account {
                    nonce: 1,
                    balance: U256::ZERO,
                    bytecode_hash: None,
                }),
            )]),
            storages: B256Map::default(),
        };

        assert_root(before, post, after);
    }

    #[test]
    fn a_new_account_splits_the_existing_leaf() {
        let before = StateFixture::build([AccountFixture::with_storage(addr(0xaa), [])]);
        let after = StateFixture::build([
            AccountFixture::with_storage(addr(0xaa), []),
            AccountFixture::with_storage(addr(0xbb), []),
        ]);

        let post = HashedPostState {
            accounts: B256Map::from_iter([(
                keccak256(addr(0xbb)),
                Some(Account {
                    nonce: 1,
                    balance: U256::ZERO,
                    bytecode_hash: None,
                }),
            )]),
            storages: B256Map::default(),
        };

        assert_root(before, post, after);
    }

    // The hashes of slots 0x01.. and 0x26.. share the prefix `ceb`, so the
    // storage root is an extension.
    #[test]
    fn update_under_extension() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7)), (slot(38), U256::from(9))],
        )]);
        let after = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(8)), (slot(38), U256::from(9))],
        )]);

        let post = storage_change(addr(0xaa), false, [(slot(1), U256::from(8))]);

        assert_root(before, post, after);
    }

    #[test]
    fn collapse_onto_extension() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [
                (slot(1), U256::from(7)),
                (slot(2), U256::from(5)),
                (slot(38), U256::from(9)),
            ],
        )]);
        let after = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7)), (slot(38), U256::from(9))],
        )]);

        let post = storage_change(addr(0xaa), false, [(slot(2), U256::ZERO)]);

        assert_root(before, post, after);
    }
}
