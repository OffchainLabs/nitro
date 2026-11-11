// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::borrow::Cow;

use alloy_primitives::{Address, Bytes, U256, address, keccak256};
use arb_storage_errors::{DatabaseError, DatabaseErrorInfo, StorageError};
use revm::{Database, database::State};
use revm_database::{PlainAccount, TransitionAccount};
use revm_state::{AccountInfo, Bytecode, EvmStorage, EvmStorageSlot, TransactionId};

pub(crate) fn db_read_error<E: core::fmt::Display>(err: E) -> StorageError {
    DatabaseError::Read(DatabaseErrorInfo::new(err.to_string())).into()
}

/// ArbOS state address — the fictional account that stores all ArbOS state.
pub const ARBOS_STATE_ADDRESS: Address = address!("A4B05FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF");

/// Filtered transactions state address — a separate account for tracking filtered tx hashes.
pub const FILTERED_TX_STATE_ADDRESS: Address = address!("a4b0500000000000000000000000000000000001");

fn change_account<D: Database>(
    state: &mut State<D>,
    address: Address,
    change: impl FnOnce(&mut PlainAccount),
) -> Result<TransitionAccount<Option<Cow<'static, EvmStorage>>>, StorageError> {
    let cached_account = state.load_cache_account(address).map_err(db_read_error)?;
    let previous_info = cached_account
        .account
        .as_ref()
        .map(|account| account.info.clone());
    let previous_status = cached_account.status;
    let account = cached_account.account.get_or_insert_with(|| PlainAccount {
        info: AccountInfo {
            balance: U256::ZERO,
            nonce: 0,
            code_hash: keccak256([]),
            code: None,
            account_id: None,
        },
        storage: Default::default(),
    });
    change(account);
    let info = account.info.clone();
    let had_no_nonce_and_code = previous_info
        .as_ref()
        .is_some_and(AccountInfo::has_no_code_and_nonce);
    cached_account.status = previous_status.on_changed(had_no_nonce_and_code);
    Ok(TransitionAccount {
        info: Some(info),
        status: cached_account.status,
        previous_info,
        previous_status,
        storage: None,
        storage_was_destroyed: false,
    })
}

/// Reads a storage slot from an arbitrary account, checking cache -> bundle -> database.
pub fn read_storage_at<D: Database>(
    state: &mut State<D>,
    account: Address,
    slot: U256,
) -> Result<U256, StorageError> {
    if let Some(cached_account) = state.cache.accounts.get(&account)
        && let Some(ref account) = cached_account.account
        && let Some(&value) = account.storage.get(&slot)
    {
        return Ok(value);
    }

    if let Some(bundle_account) = state.bundle_state.state.get(&account)
        && let Some(slot_entry) = bundle_account.storage.get(&slot)
    {
        return Ok(slot_entry.present_value);
    }

    state.database.storage(account, slot).map_err(db_read_error)
}

/// Writes a storage slot to the ArbOS account using the transition mechanism.
///
/// This ensures changes survive merge_transitions() and are properly journaled.
/// Skips no-op writes where value == current value.
pub fn write_arbos_storage<D: Database>(
    state: &mut State<D>,
    slot: U256,
    value: U256,
) -> Result<(), StorageError> {
    write_storage_at(state, ARBOS_STATE_ADDRESS, slot, value)
}

/// Writes a storage slot to an arbitrary account using the transition mechanism.
pub fn write_storage_at<D: Database>(
    state: &mut State<D>,
    account: Address,
    slot: U256,
    value: U256,
) -> Result<(), StorageError> {
    let current_value = state
        .load_cache_account(account)
        .map_err(db_read_error)?
        .account
        .as_ref()
        .and_then(|cached| cached.storage.get(&slot).copied())
        .or_else(|| {
            state
                .bundle_state
                .state
                .get(&account)
                .and_then(|bundle_account| bundle_account.storage.get(&slot))
                .map(|bundle_slot| bundle_slot.present_value)
        });

    let db_value = state
        .database
        .storage(account, slot)
        .map_err(db_read_error)?;

    let prev_value = current_value.unwrap_or(db_value);

    if value == prev_value {
        return Ok(());
    }

    let mut transition = change_account(state, account, |cached| {
        cached.storage.insert(slot, value);
    })?;

    if account == ARBOS_STATE_ADDRESS {
        tracing::trace!(
            target: "arb::storage",
            ?slot,
            ?value,
            ?prev_value,
            ?db_value,
            "write_storage_at applying transition"
        );
    }
    // Original must be the pre-write value; revm drops slots whose original equals present.
    let mut storage_changes = EvmStorage::default();
    storage_changes.insert(
        slot,
        EvmStorageSlot::new_changed(prev_value, value, TransactionId::ZERO),
    );
    transition.storage = Some(Cow::Owned(storage_changes));

    state.apply_transition([(account, transition)]);
    Ok(())
}

/// Reads the balance of an account from the state.
pub fn get_account_balance<D: Database>(
    state: &mut State<D>,
    address: Address,
) -> Result<U256, StorageError> {
    if let Some(cached_account) = state.cache.accounts.get(&address)
        && let Some(ref account) = cached_account.account
    {
        return Ok(account.info.balance);
    }

    let account = state.database.basic(address).map_err(db_read_error)?;
    Ok(account.map_or(U256::ZERO, |info| info.balance))
}

/// Sets the nonce of an account, loading it into cache if needed.
pub fn set_account_nonce<D: Database>(
    state: &mut State<D>,
    address: Address,
    nonce: u64,
) -> Result<(), StorageError> {
    let transition = change_account(state, address, |account| account.info.nonce = nonce)?;
    state.apply_transition([(address, transition)]);
    Ok(())
}

/// Sets the code of an account, loading it into cache if needed.
pub fn set_account_code<D: Database>(
    state: &mut State<D>,
    address: Address,
    code: Bytes,
) -> Result<(), StorageError> {
    let code_hash = keccak256(&code);
    let bytecode = Bytecode::new_raw(code);
    let transition = change_account(state, address, |account| {
        account.info.code_hash = code_hash;
        account.info.code = Some(bytecode);
    })?;
    state.apply_transition([(address, transition)]);
    Ok(())
}

#[cfg(test)]
mod tests {
    use revm_database::{
        StateBuilder,
        states::{bundle_state::BundleRetention, reverts::AccountInfoRevert},
    };

    use super::*;

    const CREATED: Address = Address::repeat_byte(0x4e);

    /// In-memory database that returns empty for everything.
    #[derive(Default)]
    struct EmptyDb;

    impl Database for EmptyDb {
        type Error = std::convert::Infallible;
        fn basic(
            &mut self,
            _address: Address,
        ) -> Result<Option<revm_state::AccountInfo>, Self::Error> {
            Ok(None)
        }
        fn code_by_hash(
            &mut self,
            _code_hash: alloy_primitives::B256,
        ) -> Result<revm_state::Bytecode, Self::Error> {
            Ok(revm_state::Bytecode::default())
        }
        fn storage(&mut self, _address: Address, _index: U256) -> Result<U256, Self::Error> {
            Ok(U256::ZERO)
        }
        fn block_hash(&mut self, _number: u64) -> Result<alloy_primitives::B256, Self::Error> {
            Ok(alloy_primitives::B256::ZERO)
        }
    }

    fn make_state() -> State<EmptyDb> {
        StateBuilder::new()
            .with_database(EmptyDb)
            .with_bundle_update()
            .build()
    }

    #[test]
    fn test_write_storage_at_creates_transition() {
        let mut state = make_state();
        let slot = U256::from(42);
        let value = U256::from(12345);

        write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot, value).unwrap();

        // Verify value is in cache.
        let cached = state.cache.accounts.get(&ARBOS_STATE_ADDRESS).unwrap();
        let stored = cached
            .account
            .as_ref()
            .unwrap()
            .storage
            .get(&slot)
            .copied()
            .unwrap();
        assert_eq!(stored, value, "Value should be in cache");

        // Merge transitions into bundle.
        state.merge_transitions(BundleRetention::Reverts);
        let bundle = state.take_bundle();

        // Verify value is in bundle.
        let bundle_acct = bundle
            .state
            .get(&ARBOS_STATE_ADDRESS)
            .expect("ArbOS account should be in bundle after merge");
        let bundle_slot = bundle_acct
            .storage
            .get(&slot)
            .expect("Slot should be in bundle storage");
        assert_eq!(
            bundle_slot.present_value, value,
            "Bundle present_value should match"
        );
    }

    #[test]
    fn test_write_zero_value_is_noop_for_new_slot() {
        let mut state = make_state();
        let slot = U256::from(42);

        // Writing 0 to a slot that doesn't exist (DB returns 0) should be a no-op.
        write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot, U256::ZERO).expect("write zero");

        // After merge, the slot should NOT be in the bundle.
        state.merge_transitions(BundleRetention::Reverts);
        let bundle = state.take_bundle();

        // Account might or might not be in bundle, but the slot should not.
        if let Some(acct) = bundle.state.get(&ARBOS_STATE_ADDRESS) {
            assert!(
                !acct.storage.contains_key(&slot),
                "Slot written with zero should not appear in bundle"
            );
        }
    }

    #[test]
    fn test_write_restoring_db_value_reaches_bundle() {
        let slot = U256::from(42);
        for merge_between in [false, true] {
            let mut state = make_state();
            write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot, U256::from(5)).unwrap();
            if merge_between {
                state.merge_transitions(BundleRetention::Reverts);
            }
            write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot, U256::ZERO).unwrap();

            state.merge_transitions(BundleRetention::Reverts);
            let bundle = state.take_bundle();
            let present = bundle
                .state
                .get(&ARBOS_STATE_ADDRESS)
                .and_then(|acct| acct.storage.get(&slot))
                .map_or(U256::ZERO, |slot| slot.present_value);
            assert_eq!(present, U256::ZERO, "merge_between={merge_between}");
        }
    }

    fn created_account_revert(write: impl FnOnce(&mut State<EmptyDb>)) {
        let mut state = make_state();
        write(&mut state);
        state.merge_transitions(BundleRetention::Reverts);
        let bundle = state.take_bundle();

        let account = bundle
            .state
            .get(&CREATED)
            .expect("created account in bundle");
        assert_eq!(account.original_info, None);
        let revert = bundle
            .reverts
            .iter()
            .flatten()
            .find(|(address, _)| *address == CREATED)
            .map(|(_, revert)| &revert.account);
        assert_eq!(revert, Some(&AccountInfoRevert::DeleteIt));
    }

    #[test]
    fn reverting_a_created_account_deletes_it() {
        created_account_revert(|state| set_account_nonce(state, CREATED, 1).expect("set nonce"));
        created_account_revert(|state| {
            set_account_code(state, CREATED, Bytes::from_static(&[0x60, 0x00])).expect("set code")
        });
        created_account_revert(|state| {
            write_storage_at(state, CREATED, U256::from(1), U256::from(2)).expect("write")
        });
        created_account_revert(|state| {
            set_account_nonce(state, CREATED, 1).expect("set nonce");
            set_account_code(state, CREATED, Bytes::from_static(&[0x60, 0x00])).expect("set code");
        });
    }

    #[test]
    fn noop_storage_write_does_not_create_the_account() {
        let mut state = make_state();
        write_storage_at(&mut state, CREATED, U256::from(1), U256::ZERO).expect("write zero");
        let cached = state.cache.accounts.get(&CREATED).expect("loaded account");
        assert!(cached.account.is_none());
    }

    #[test]
    fn test_write_survives_multiple_transitions() {
        let mut state = make_state();
        let slot_a = U256::from(10);
        let slot_b = U256::from(20);

        write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot_a, U256::from(100))
            .expect("write A");
        write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot_b, U256::from(200))
            .expect("write B");

        // Merge and check both survive.
        state.merge_transitions(BundleRetention::Reverts);
        let bundle = state.take_bundle();

        let acct = bundle
            .state
            .get(&ARBOS_STATE_ADDRESS)
            .expect("ArbOS account should be in bundle");
        assert_eq!(
            acct.storage.get(&slot_a).unwrap().present_value,
            U256::from(100),
            "Slot A should survive merge"
        );
        assert_eq!(
            acct.storage.get(&slot_b).unwrap().present_value,
            U256::from(200),
            "Slot B should survive merge"
        );
    }

    #[test]
    fn test_read_after_write_returns_written_value() {
        let mut state = make_state();
        let slot = U256::from(42);
        let value = U256::from(99999);

        write_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot, value).expect("write");

        let read_val = read_storage_at(&mut state, ARBOS_STATE_ADDRESS, slot).expect("read");
        assert_eq!(read_val, value, "Read should return written value");
    }

    /// Simulates the real block execution flow:
    /// 1. StartBlock internal tx writes slot A (baseFee) via write_storage_at
    /// 2. EVM commit for internal tx (empty state)
    /// 3. EVM commit for user tx (modifies different accounts)
    /// 4. Post-commit hook writes slot B (gasBacklog) via write_storage_at
    /// 5. Merge transitions Both slots should survive in the bundle.
    #[test]
    fn test_write_survives_evm_commit_flow() {
        let mut state = make_state();
        let slot_basefee = U256::from(10);
        let slot_backlog = U256::from(20);

        write_storage_at(
            &mut state,
            ARBOS_STATE_ADDRESS,
            slot_basefee,
            U256::from(100_000_000),
        )
        .expect("baseFee write");

        // Step 2: EVM commit for internal tx (empty state).
        use revm_database::DatabaseCommit;
        let empty_state = revm_state::EvmState::default();
        state.commit(empty_state);

        // Step 3: EVM commit for user tx (modifies a different account).
        let sender = address!("1111111111111111111111111111111111111111");
        let mut user_changes = revm_state::EvmState::default();
        // Load sender into cache first so commit doesn't panic.
        state.load_cache_account(sender).expect("load sender");
        let mut sender_acct = revm_state::Account::default();
        sender_acct.info.balance = U256::from(1_000_000);
        sender_acct.info.nonce = 1;
        sender_acct.mark_touch();
        user_changes.insert(sender, sender_acct);
        state.commit(user_changes);

        write_storage_at(
            &mut state,
            ARBOS_STATE_ADDRESS,
            slot_backlog,
            U256::from(540_000),
        )
        .expect("gasBacklog write");

        // Step 5: Merge transitions.
        state.merge_transitions(BundleRetention::Reverts);
        let bundle = state.take_bundle();

        // Both slots should be in the bundle.
        let acct = bundle
            .state
            .get(&ARBOS_STATE_ADDRESS)
            .expect("ArbOS account should be in bundle");
        assert_eq!(
            acct.storage.get(&slot_basefee).unwrap().present_value,
            U256::from(100_000_000),
            "baseFee slot should survive"
        );
        assert_eq!(
            acct.storage.get(&slot_backlog).unwrap().present_value,
            U256::from(540_000),
            "gasBacklog slot should survive"
        );
    }
}
