// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Computing a block's post-state root.

#![cfg_attr(not(test), warn(unused_crate_dependencies))]

use alloy_primitives::{
    B256, keccak256,
    map::{B256Map, B256Set},
};
use alloy_rlp::Decodable;
use alloy_trie::{EMPTY_ROOT_HASH, Nibbles};
use arb_chain_state::{PreimageResolver, TrieWalkError, read_proof_nodes};
use reth_trie_common::{
    HashedPostState, HashedStorage, MultiProof, ProofV2TargetParent, StorageMultiProof, TrieAccount,
};
use reth_trie_sparse::{
    LeafUpdate, SparseStateTrie, TrieNodeEpoch,
    errors::{SparseStateTrieError, SparseStateTrieErrorKind},
};
use revm::database::BundleState;

// Epochs only drive pruning, which these one-shot tries never do.
const EPOCH: TrieNodeEpoch = TrieNodeEpoch::UNMODIFIED;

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

#[derive(Debug, Default)]
pub struct PostState {
    pub hashed: HashedPostState,
    pub wiped: B256Set,
}

/// The state root after `post_state` is applied to the trie under
/// `parent_state_root`, resolving the nodes it needs from `resolver`.
pub fn state_root<R: PreimageResolver>(
    resolver: &R,
    parent_state_root: B256,
    post_state: &PostState,
) -> Result<B256, StateRootError> {
    let mut trie: SparseStateTrie = Default::default();
    trie.set_updates(false);
    let state = TrieRoot::State {
        root: parent_state_root,
    };
    reveal_path(&mut trie, resolver, &state, Nibbles::new())?;

    for account in touched_accounts(post_state) {
        let leaf = reveal_account(&mut trie, resolver, parent_state_root, account)?;
        let mut storage_root = leaf.map_or(EMPTY_ROOT_HASH, |leaf| leaf.storage_root);
        // A wipe discards the old trie, so its nodes are never read and never had
        // to be recorded.
        if post_state.wiped.contains(&account) {
            storage_root = EMPTY_ROOT_HASH;
        }

        if let Some(storage) = post_state.hashed.storages.get(&account) {
            storage_root = apply_storage(&mut trie, resolver, account, storage_root, storage)?;
        }

        let leaf = match post_state.hashed.accounts.get(&account) {
            // An empty account the change set still carries keeps its leaf.
            Some(Some(info)) => Some(info.into_trie_account(storage_root)),
            Some(None) => None,
            // Only the storage moved, so an absent account stays absent.
            None => match leaf {
                Some(leaf) => {
                    let leaf = TrieAccount {
                        storage_root,
                        ..leaf
                    };
                    (leaf != TrieAccount::default()).then_some(leaf)
                }
                None => continue,
            },
        };
        let value = leaf.map_or_else(Vec::new, alloy_rlp::encode);
        update_leaves(
            &mut trie,
            resolver,
            &state,
            B256Map::from_iter([(account, LeafUpdate::Changed(value))]),
        )?;
    }

    Ok(trie.root(EPOCH)?)
}

/// Without a provider to zero a destroyed account's old slots, its storage is marked wiped.
pub fn post_state(bundle: &BundleState) -> PostState {
    let mut wiped = B256Set::default();
    let hashed = bundle
        .state()
        .iter()
        .map(|(address, account)| {
            let hashed_address = keccak256(address);
            if account.was_destroyed() {
                wiped.insert(hashed_address);
            }
            let storage = HashedStorage::from_plain_storage(
                account
                    .storage
                    .iter()
                    .map(|(slot, value)| (slot, &value.present_value)),
            );
            (
                hashed_address,
                account.info.as_ref().map(Into::into),
                (!storage.is_empty()).then_some(storage),
            )
        })
        .collect();
    PostState { hashed, wiped }
}

/// Every account the change set names, whether its info moved, its storage
/// moved or was wiped, or several of these.
fn touched_accounts(post_state: &PostState) -> Vec<B256> {
    let mut accounts: Vec<B256> = post_state
        .hashed
        .accounts
        .keys()
        .chain(post_state.hashed.storages.keys())
        .chain(&post_state.wiped)
        .copied()
        .collect();
    accounts.sort_unstable();
    accounts.dedup();
    accounts
}

fn reveal_account<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    parent_state_root: B256,
    account: B256,
) -> Result<Option<TrieAccount>, StateRootError> {
    let target = TrieRoot::State {
        root: parent_state_root,
    };
    reveal_path(trie, resolver, &target, Nibbles::unpack(account))?;

    trie.get_account_value(&account)
        .map(|leaf| {
            TrieAccount::decode(&mut &leaf[..])
                .map_err(|err| StateRootError::SparseTrie(err.into()))
        })
        .transpose()
}

fn apply_storage<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    account: B256,
    storage_root: B256,
    storage: &HashedStorage,
) -> Result<B256, StateRootError> {
    let target = TrieRoot::Storage {
        account,
        root: storage_root,
    };

    // A blind trie only asks for proofs, so reveal its root first.
    reveal_path(trie, resolver, &target, Nibbles::new())?;

    let updates = storage
        .storage
        .iter()
        .map(|(slot, value)| {
            let value = if value.is_zero() {
                Vec::new()
            } else {
                alloy_rlp::encode(value)
            };
            (*slot, LeafUpdate::Changed(value))
        })
        .collect();
    update_leaves(trie, resolver, &target, updates)?;

    trie.storage_root(&account, EPOCH)
        .ok_or_else(|| StateRootError::RevealMadeNoProgress {
            path: Nibbles::new(),
        })
}

/// Which trie a reveal walks, and the root it walks from.
#[derive(Debug)]
enum TrieRoot {
    State { root: B256 },
    Storage { account: B256, root: B256 },
}

fn update_leaves<R: PreimageResolver>(
    trie: &mut SparseStateTrie,
    resolver: &R,
    target: &TrieRoot,
    mut updates: B256Map<LeafUpdate>,
) -> Result<(), StateRootError> {
    let mut last = Vec::new();
    loop {
        let mut wanted = Vec::new();
        // The proof starts at the blinded child of `parent`, or at the root.
        let collect = |key: B256, parent: ProofV2TargetParent| {
            let len = parent.path_len().map_or(0, |len| len + 1);
            wanted.push(Nibbles::unpack(key).slice(..len));
        };
        match *target {
            TrieRoot::State { .. } => trie
                .trie_mut()
                .update_leaves(&mut updates, collect)
                .map_err(SparseStateTrieError::from)?,
            TrieRoot::Storage { account, .. } => trie
                .get_or_create_storage_trie_mut(account)
                .update_leaves(&mut updates, collect)
                .map_err(|err| {
                    SparseStateTrieError::from(SparseStateTrieErrorKind::SparseStorageTrie(
                        account,
                        err.into_kind(),
                    ))
                })?,
        }
        if updates.is_empty() {
            return Ok(());
        }
        wanted.sort_unstable();
        wanted.dedup();
        if wanted.is_empty() || wanted == last {
            let path = wanted.first().copied().unwrap_or_default();
            return Err(StateRootError::RevealMadeNoProgress { path });
        }
        for path in &wanted {
            reveal_path(trie, resolver, target, *path)?;
        }
        last = wanted;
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
    use revm::{
        database::{AccountStatus, BundleAccount},
        state::AccountInfo,
    };

    use super::*;

    fn addr(byte: u8) -> Address {
        Address::repeat_byte(byte)
    }

    fn slot(byte: u8) -> B256 {
        B256::repeat_byte(byte)
    }

    impl From<HashedPostState> for PostState {
        fn from(hashed: HashedPostState) -> Self {
            Self {
                hashed,
                wiped: B256Set::default(),
            }
        }
    }

    fn storage_change(
        address: Address,
        wiped: bool,
        slots: impl IntoIterator<Item = (B256, U256)>,
    ) -> PostState {
        let account = keccak256(address);
        PostState {
            hashed: HashedPostState {
                accounts: B256Map::default(),
                storages: B256Map::from_iter([(
                    account,
                    HashedStorage {
                        storage: slots
                            .into_iter()
                            .map(|(slot, value)| (keccak256(slot), value))
                            .collect(),
                    },
                )]),
            },
            wiped: if wiped {
                B256Set::from_iter([account])
            } else {
                B256Set::default()
            },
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
    fn assert_root(before: StateFixture, post: impl Into<PostState>, after: StateFixture) {
        let mut preimages = Preimages::new();
        before.record_all(&mut preimages);

        assert_eq!(
            state_root(&preimages, before.state_root(), &post.into()).unwrap(),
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
        post.hashed.accounts.insert(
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

    #[test]
    fn a_deleted_account_collapses_the_state_trie() {
        let before = StateFixture::build([
            AccountFixture::with_storage(addr(0xaa), []),
            AccountFixture::with_storage(addr(0xbb), []),
        ]);
        let after = StateFixture::build([AccountFixture::with_storage(addr(0xbb), [])]);

        let post = HashedPostState {
            accounts: B256Map::from_iter([(keccak256(addr(0xaa)), None)]),
            storages: B256Map::default(),
        };

        assert_root(before, post, after);
    }

    #[test]
    fn storage_keeps_an_account_with_empty_info() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7))],
        )]);
        let after = StateFixture::build([AccountFixture {
            nonce: 0,
            ..AccountFixture::with_storage(addr(0xaa), [(slot(1), U256::from(7))])
        }]);

        let mut post = HashedPostState::default();
        post.accounts
            .insert(keccak256(addr(0xaa)), Some(Account::default()));

        assert_root(before, post, after);
    }

    #[test]
    fn clearing_the_last_slot_of_an_empty_account_removes_it() {
        let before = StateFixture::build([
            AccountFixture {
                nonce: 0,
                ..AccountFixture::with_storage(addr(0xaa), [(slot(1), U256::from(7))])
            },
            AccountFixture::with_storage(addr(0xbb), []),
        ]);
        let after = StateFixture::build([AccountFixture::with_storage(addr(0xbb), [])]);

        let post = storage_change(addr(0xaa), false, [(slot(1), U256::ZERO)]);

        assert_root(before, post, after);
    }

    #[test]
    fn a_wipe_without_writes_empties_the_storage_trie() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7)), (slot(2), U256::from(9))],
        )]);
        let after = StateFixture::build([AccountFixture::with_storage(addr(0xaa), [])]);

        let post = storage_change(addr(0xaa), true, []);

        assert_root(before, post, after);
    }

    #[test]
    fn an_account_recreated_without_writes_drops_its_old_storage() {
        let before = StateFixture::build([AccountFixture::with_storage(
            addr(0xaa),
            [(slot(1), U256::from(7)), (slot(2), U256::from(9))],
        )]);
        let after = StateFixture::build([AccountFixture::with_storage(addr(0xaa), [])]);

        let info = AccountInfo {
            nonce: 1,
            ..Default::default()
        };
        let mut bundle = BundleState::default();
        bundle.state.insert(
            addr(0xaa),
            BundleAccount::new(
                Some(info.clone()),
                Some(info),
                Default::default(),
                AccountStatus::DestroyedChanged,
            ),
        );

        let post = post_state(&bundle);
        assert!(!post.hashed.storages.contains_key(&keccak256(addr(0xaa))));

        assert_root(before, post, after);
    }

    #[test]
    fn a_destroyed_account_wipes_its_storage() {
        let mut bundle = BundleState::default();
        bundle.state.insert(
            addr(0xaa),
            BundleAccount::new(
                Some(AccountInfo::default()),
                None,
                Default::default(),
                AccountStatus::Destroyed,
            ),
        );

        assert!(post_state(&bundle).wiped.contains(&keccak256(addr(0xaa))));
    }
}
