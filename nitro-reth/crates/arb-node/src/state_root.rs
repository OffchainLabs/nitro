// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::sync::{Arc, OnceLock};

use alloy_primitives::B256;
use eyre::eyre;
use reth_db::{tables, transaction::DbTx};
use reth_provider::{
    DBProvider, DatabaseProviderFactory, DatabaseProviderROFactory, DbTxProvider, ProviderFactory,
    ProviderResult, StorageSettingsCache, providers::ProviderNodeTypes,
};
use reth_storage_errors::db::DatabaseError;
use reth_trie::{
    HashedPostStateSorted, StateRoot,
    hashed_cursor::{HashedCursorFactory, HashedPostStateCursorFactory},
    trie_cursor::{InMemoryTrieCursor, TrieCursor, TrieCursorFactory, TrieStorageCursor},
};
use reth_trie_common::{TrieInputSorted, prefix_set::TriePrefixSets, updates::TrieUpdates};
use reth_trie_db::{
    DatabaseAccountTrieCursor, DatabaseHashedCursorFactory, DatabaseStorageTrieCursor,
    LegacyKeyAdapter, PackedAccountsTrie, PackedKeyAdapter, PackedStoragesTrie,
};

use crate::error::LauncherError;

static SERIAL_STATE_ROOT: OnceLock<StateRootFn> = OnceLock::new();

type StateRootFn = Box<
    dyn Fn(Arc<TrieInputSorted>, TriePrefixSets) -> Result<(B256, TrieUpdates), LauncherError>
        + Send
        + Sync,
>;

pub fn install_serial_state_root<N: ProviderNodeTypes>(
    provider_factory: ProviderFactory<N>,
) -> eyre::Result<()> {
    let compute: StateRootFn = Box::new(move |overlay, prefix_sets| {
        let provider = DbTipOverlayFactory {
            factory: provider_factory.clone(),
            overlay,
        }
        .database_provider_ro()?;
        StateRoot::new(&provider, &provider)
            .with_prefix_sets(prefix_sets)
            .root_with_updates()
            .map_err(|err| LauncherError::Provider(err.into()))
    });
    SERIAL_STATE_ROOT
        .set(compute)
        .map_err(|_| eyre!("state root already initialized"))
}

pub fn compute_serial_state_root(
    overlay: Arc<TrieInputSorted>,
    prefix_sets: TriePrefixSets,
) -> Result<(B256, TrieUpdates), LauncherError> {
    let compute = SERIAL_STATE_ROOT
        .get()
        .ok_or(LauncherError::StateRootNotInitialized)?;
    compute(overlay, prefix_sets)
}

#[derive(Clone)]
struct DbTipOverlayFactory<F> {
    factory: F,
    overlay: Arc<TrieInputSorted>,
}

impl<F> DatabaseProviderROFactory for DbTipOverlayFactory<F>
where
    F: DatabaseProviderFactory<Provider: DBProvider + StorageSettingsCache>,
{
    type Provider = DbTipOverlayProvider<F::Provider>;

    fn database_provider_ro(&self) -> ProviderResult<Self::Provider> {
        let provider = self.factory.database_provider_ro()?;
        let is_v2 = provider.cached_storage_settings().is_v2();
        Ok(DbTipOverlayProvider {
            provider,
            overlay: Arc::clone(&self.overlay),
            is_v2,
        })
    }
}

/// The overlay is relative to whatever block the DB is at.
struct DbTipOverlayProvider<P> {
    provider: P,
    overlay: Arc<TrieInputSorted>,
    is_v2: bool,
}

impl<P: DBProvider> TrieCursorFactory for DbTipOverlayProvider<P> {
    type AccountTrieCursor<'a>
        = InMemoryTrieCursor<'a, Box<dyn TrieCursor + Send + 'a>>
    where
        Self: 'a;

    type StorageTrieCursor<'a>
        = InMemoryTrieCursor<'a, Box<dyn TrieStorageCursor + Send + 'a>>
    where
        Self: 'a;

    fn account_trie_cursor(&self) -> Result<Self::AccountTrieCursor<'_>, DatabaseError> {
        let tx = self.provider.tx();
        let cursor: Box<dyn TrieCursor + Send> = if self.is_v2 {
            Box::new(DatabaseAccountTrieCursor::<_, PackedKeyAdapter>::new(
                tx.cursor_read::<PackedAccountsTrie>()?,
            ))
        } else {
            Box::new(DatabaseAccountTrieCursor::<_, LegacyKeyAdapter>::new(
                tx.cursor_read::<tables::AccountsTrie>()?,
            ))
        };
        Ok(InMemoryTrieCursor::new_account(cursor, &self.overlay.nodes))
    }

    fn storage_trie_cursor(
        &self,
        hashed_address: B256,
    ) -> Result<Self::StorageTrieCursor<'_>, DatabaseError> {
        let tx = self.provider.tx();
        let cursor: Box<dyn TrieStorageCursor + Send> = if self.is_v2 {
            Box::new(DatabaseStorageTrieCursor::<_, PackedKeyAdapter>::new(
                tx.cursor_dup_read::<PackedStoragesTrie>()?,
                hashed_address,
            ))
        } else {
            Box::new(DatabaseStorageTrieCursor::<_, LegacyKeyAdapter>::new(
                tx.cursor_dup_read::<tables::StoragesTrie>()?,
                hashed_address,
            ))
        };
        Ok(InMemoryTrieCursor::new_storage(
            cursor,
            &self.overlay.nodes,
            hashed_address,
        ))
    }
}

impl<P: DBProvider> HashedCursorFactory for DbTipOverlayProvider<P> {
    type AccountCursor<'a>
        = <HashedPostStateCursorFactory<
        DatabaseHashedCursorFactory<&'a <P as DbTxProvider>::Tx>,
        &'a Arc<HashedPostStateSorted>,
    > as HashedCursorFactory>::AccountCursor<'a>
    where
        Self: 'a;

    type StorageCursor<'a>
        = <HashedPostStateCursorFactory<
        DatabaseHashedCursorFactory<&'a <P as DbTxProvider>::Tx>,
        &'a Arc<HashedPostStateSorted>,
    > as HashedCursorFactory>::StorageCursor<'a>
    where
        Self: 'a;

    fn hashed_account_cursor(&self) -> Result<Self::AccountCursor<'_>, DatabaseError> {
        HashedPostStateCursorFactory::new(
            DatabaseHashedCursorFactory::new(self.provider.tx()),
            &self.overlay.state,
        )
        .hashed_account_cursor()
    }

    fn hashed_storage_cursor(
        &self,
        hashed_address: B256,
    ) -> Result<Self::StorageCursor<'_>, DatabaseError> {
        HashedPostStateCursorFactory::new(
            DatabaseHashedCursorFactory::new(self.provider.tx()),
            &self.overlay.state,
        )
        .hashed_storage_cursor(hashed_address)
    }
}
