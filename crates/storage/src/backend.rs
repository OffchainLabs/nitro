// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{Address, Bytes, U256};
use arb_storage_errors::{DatabaseError, StorageError};
use revm::Database;

use crate::{
    state_ops::{
        db_read_error, read_storage_at, set_account_code, set_account_nonce, write_storage_at,
    },
    storage::Storage,
};

/// Abstraction over the two backing stores `arb-storage` accessor types are
/// driven from: the block executor's `&mut State<D>` and the precompile
/// handler's `&mut EvmInternals<'_>`.
///
/// The trait sits beneath the typed accessor layer (`StorageBackedX`) so the
/// same descriptors serve both call paths without having to fork the
/// accessor API.
pub trait StorageBackend: SystemStateBackend {
    /// Reads the value at `(account, slot)`. Reads through `StorageBackend`
    /// follow the host's normal storage path (journaled when invoked on
    /// `EvmInternals`); for non-journaled reads see [`SystemStateBackend`].
    fn sload(
        &mut self,
        account: Address,
        slot: U256,
    ) -> Result<U256, <Self as SystemStateBackend>::Error>;

    /// Writes `value` to `(account, slot)`.
    fn sstore(
        &mut self,
        account: Address,
        slot: U256,
        value: U256,
    ) -> Result<(), <Self as SystemStateBackend>::Error>;
}

/// Non-journaled read access to system state.
///
/// Reads bypass the EVM journal: no access-list entry, no cold/warm gas
/// tracking, no account-touch propagation. Use for ArbOS state and other
/// system reads with no consensus relationship to user-visible EVM storage.
///
/// Writes are NOT in this trait. System-state mutations that happen inside
/// a user-callable precompile must remain journaled so they revert with
/// the outer tx on failure (matching geth's StateDB semantics).
/// Writes stay on [`StorageBackend`].
pub trait SystemStateBackend {
    /// Concrete failure type produced by the backend. Convertible into
    /// [`StorageError`] so callers can stay uniform.
    type Error: Into<StorageError>;

    /// Reads the value at `(account, slot)` without journaling.
    fn sload_system(&mut self, account: Address, slot: U256) -> Result<U256, Self::Error>;
}

impl<D: Database> StorageBackend for revm::database::State<D> {
    fn sload(&mut self, account: Address, slot: U256) -> Result<U256, StorageError> {
        read_storage_at(self, account, slot)
    }

    fn sstore(&mut self, account: Address, slot: U256, value: U256) -> Result<(), StorageError> {
        write_storage_at(self, account, slot, value)
    }
}

impl<D: Database> SystemStateBackend for revm::database::State<D> {
    type Error = StorageError;

    fn sload_system(&mut self, account: Address, slot: U256) -> Result<U256, Self::Error> {
        read_storage_at(self, account, slot)
    }
}

/// Account reads and writes that ArbOS upgrades make outside storage, such as deploying system
/// contracts.
pub trait AccountBackend {
    fn has_code(&mut self, address: Address) -> Result<bool, StorageError>;
    fn set_code(&mut self, address: Address, code: Bytes) -> Result<(), StorageError>;
    fn set_nonce(&mut self, address: Address, nonce: u64) -> Result<(), StorageError>;
}

impl<D: Database> AccountBackend for revm::database::State<D> {
    fn has_code(&mut self, address: Address) -> Result<bool, StorageError> {
        let account = Database::basic(self, address).map_err(db_read_error)?;
        Ok(account.is_some_and(|info| !info.is_empty_code_hash()))
    }

    fn set_code(&mut self, address: Address, code: Bytes) -> Result<(), StorageError> {
        // The setter skips the write when the account can't be loaded, so load it here first.
        self.load_cache_account(address).map_err(db_read_error)?;
        set_account_code(self, address, code);
        Ok(())
    }

    fn set_nonce(&mut self, address: Address, nonce: u64) -> Result<(), StorageError> {
        self.load_cache_account(address).map_err(db_read_error)?;
        set_account_nonce(self, address, nonce);
        Ok(())
    }
}

impl StorageBackend for alloy_evm::EvmInternals<'_> {
    fn sload(&mut self, account: Address, slot: U256) -> Result<U256, StorageError> {
        alloy_evm::EvmInternals::sload(self, account, slot)
            .map(|state_load| state_load.data)
            .map_err(|e| StorageError::Database(DatabaseError::custom(e)))
    }

    fn sstore(&mut self, account: Address, slot: U256, value: U256) -> Result<(), StorageError> {
        alloy_evm::EvmInternals::sstore(self, account, slot, value)
            .map(|_| ())
            .map_err(|e| StorageError::Database(DatabaseError::custom(e)))
    }
}

impl SystemStateBackend for alloy_evm::EvmInternals<'_> {
    type Error = StorageError;

    fn sload_system(&mut self, account: Address, slot: U256) -> Result<U256, Self::Error> {
        // Reads route through the journal so that in-flight writes within the
        // current tx are observed, matching geth-StateDB semantics. The
        // journal's access-list bookkeeping is unavoidable on this path; the
        // perf win comes from the per-block ArbosState cache reusing the
        // descriptor across calls instead of reconstructing it.
        alloy_evm::EvmInternals::sload(self, account, slot)
            .map(|state_load| state_load.data)
            .map_err(|e| StorageError::Database(DatabaseError::custom(e)))
    }
}

impl<D: Database> StorageBackend for Storage<'_, D> {
    fn sload(&mut self, account: Address, slot: U256) -> Result<U256, StorageError> {
        // SAFETY: see `Storage` struct-level invariant.
        let state = unsafe { self.state_mut() };
        read_storage_at(state, account, slot)
    }

    fn sstore(&mut self, account: Address, slot: U256, value: U256) -> Result<(), StorageError> {
        // SAFETY: see `Storage` struct-level invariant.
        let state = unsafe { self.state_mut() };
        write_storage_at(state, account, slot, value)
    }
}

impl<D: Database> SystemStateBackend for Storage<'_, D> {
    type Error = StorageError;

    fn sload_system(&mut self, account: Address, slot: U256) -> Result<U256, Self::Error> {
        // SAFETY: see `Storage` struct-level invariant.
        let state = unsafe { self.state_mut() };
        read_storage_at(state, account, slot)
    }
}

#[cfg(test)]
mod tests {
    use std::fmt;

    use alloy_primitives::{B256, keccak256};
    use revm::database::{CacheDB, EmptyDB, State};
    use revm_database_interface::DBErrorMarker;
    use revm_state::{AccountInfo, Bytecode};

    use super::*;

    const FACTORY: Address = Address::repeat_byte(0x4e);

    #[derive(Debug)]
    struct ReadError;

    impl fmt::Display for ReadError {
        fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
            formatter.write_str("account read failed")
        }
    }

    impl std::error::Error for ReadError {}
    impl DBErrorMarker for ReadError {}

    struct FailingDb;

    impl Database for FailingDb {
        type Error = ReadError;

        fn basic(&mut self, _address: Address) -> Result<Option<AccountInfo>, Self::Error> {
            Err(ReadError)
        }

        fn code_by_hash(&mut self, _code_hash: B256) -> Result<Bytecode, Self::Error> {
            Err(ReadError)
        }

        fn storage(&mut self, _address: Address, _index: U256) -> Result<U256, Self::Error> {
            Err(ReadError)
        }

        fn block_hash(&mut self, _number: u64) -> Result<B256, Self::Error> {
            Err(ReadError)
        }
    }

    #[test]
    fn has_code_reads_code_from_the_database() {
        let code = Bytes::from_static(&[0x60, 0x00, 0x60, 0x00, 0xf3]);
        let mut database = CacheDB::new(EmptyDB::default());
        database.insert_account_info(
            FACTORY,
            AccountInfo {
                nonce: 7,
                code_hash: keccak256(&code),
                code: Some(Bytecode::new_raw(code)),
                ..Default::default()
            },
        );
        let mut state = State::builder().with_database(database).build();

        assert!(state.has_code(FACTORY).expect("read factory"));
        assert!(
            !state
                .has_code(Address::repeat_byte(0x01))
                .expect("read missing account")
        );
    }

    #[test]
    fn account_backend_reports_database_errors() {
        let mut state = State::builder().with_database(FailingDb).build();

        assert!(state.has_code(FACTORY).is_err());
        assert!(state.set_nonce(FACTORY, 1).is_err());
        assert!(
            state
                .set_code(FACTORY, Bytes::from_static(&[0x00]))
                .is_err()
        );
    }
}
