// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod error;
pub mod initialize;

use std::sync::OnceLock;

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
pub use arb_chainspec::arbos_version::MAX_ARBOS_VERSION_SUPPORTED;
use arb_primitives::arbos_versions::{
    DETERMINISTIC_FACTORY_ADDRESS, DETERMINISTIC_FACTORY_CODE, HISTORY_STORAGE_ADDRESS,
    HISTORY_STORAGE_CODE_ARBITRUM, PRECOMPILE_MIN_ARBOS_VERSIONS,
};
// Root-level field offsets and subspace IDs are defined once in the storage
// layout module; re-export the offsets that callers reference by name.
use arb_storage::layout::{
    ADDRESS_TABLE_SUBSPACE, BLOCKHASHES_SUBSPACE, CHAIN_CONFIG_SUBSPACE, CHAIN_OWNER_SUBSPACE,
    FEATURES_SUBSPACE, L1_PRICING_SUBSPACE, L2_PRICING_SUBSPACE, NATIVE_TOKEN_SUBSPACE,
    PROGRAMS_SUBSPACE, RETRYABLES_SUBSPACE, SEND_MERKLE_SUBSPACE, TRANSACTION_FILTERER_SUBSPACE,
};
pub use arb_storage::layout::{
    BROTLI_COMPRESSION_LEVEL_OFFSET, CHAIN_ID_OFFSET, COLLECT_TIPS_OFFSET,
    FILTERED_FUNDS_RECIPIENT_OFFSET, GENESIS_BLOCK_NUM_OFFSET, INFRA_FEE_ACCOUNT_OFFSET,
    NATIVE_TOKEN_ENABLED_FROM_TIME_OFFSET, NETWORK_FEE_ACCOUNT_OFFSET,
    TRANSACTION_FILTERING_ENABLED_FROM_TIME_OFFSET, UPGRADE_TIMESTAMP_OFFSET,
    UPGRADE_VERSION_OFFSET, VERSION_OFFSET,
};
use arb_storage::{
    ARBOS_STATE_ADDRESS, AccountBackend, Detached, FILTERED_TX_STATE_ADDRESS, Storage,
    StorageBackedAddress, StorageBackedBigUint, StorageBackedBytes, StorageBackedUint64,
    StorageBackend, SystemStateBackend, get_account_balance, set_account_code, set_account_nonce,
    storage_key_map,
};
use arbos_types::GLAMSTERDAM_BATCH_POSTING_GAS_INCREASE;
pub use error::ArbosStateError;
use revm::Database;

use crate::{
    address_set::{self, AddressSet},
    address_table::{self, AddressTable},
    blockhash::{self, Blockhashes},
    burn::Burner,
    features::{self, Features},
    filtered_transactions::FilteredTransactionsState,
    l1_pricing::{
        self, INITIAL_PER_BATCH_GAS_COST_V70, L1PricingState, TX_COST_FLOOR_PER_TOKEN_EIP7623,
        TX_COST_FLOOR_PER_TOKEN_EIP7976,
    },
    l2_pricing::{self, L2PricingState},
    merkle_accumulator::{self, MerkleAccumulator},
    programs::Programs,
    retryables::RetryableState,
};

/// Cached root→subspace derivations: `keccak256(sub_key)` for each static child.
macro_rules! cached_root_key {
    ($name:ident, $sub:expr_2021) => {
        fn $name() -> B256 {
            static KEY: OnceLock<B256> = OnceLock::new();
            *KEY.get_or_init(|| keccak256($sub))
        }
    };
}

cached_root_key!(l1_pricing_root_key, L1_PRICING_SUBSPACE);
cached_root_key!(l2_pricing_root_key, L2_PRICING_SUBSPACE);
cached_root_key!(retryables_root_key, RETRYABLES_SUBSPACE);
cached_root_key!(address_table_root_key, ADDRESS_TABLE_SUBSPACE);
cached_root_key!(chain_owner_root_key, CHAIN_OWNER_SUBSPACE);
cached_root_key!(send_merkle_root_key, SEND_MERKLE_SUBSPACE);
cached_root_key!(blockhashes_root_key, BLOCKHASHES_SUBSPACE);
cached_root_key!(chain_config_root_key, CHAIN_CONFIG_SUBSPACE);
cached_root_key!(programs_root_key, PROGRAMS_SUBSPACE);
cached_root_key!(features_root_key, FEATURES_SUBSPACE);
cached_root_key!(native_token_owner_root_key, NATIVE_TOKEN_SUBSPACE);
cached_root_key!(
    transaction_filtering_root_key,
    TRANSACTION_FILTERER_SUBSPACE
);

/// Central ArbOS state aggregating all subsystem states.
pub struct ArbosState<'a, D, B: Burner> {
    pub arbos_version: u64,
    pub max_arbos_version_supported: u64,
    pub upgrade_version: StorageBackedUint64,
    pub upgrade_timestamp: StorageBackedUint64,
    pub network_fee_account: StorageBackedAddress,
    pub l1_pricing_state: L1PricingState<'a, D>,
    pub l2_pricing_state: L2PricingState<'a, D>,
    pub retryable_state: RetryableState<'a, D>,
    pub address_table: AddressTable<'a, D>,
    pub chain_owners: AddressSet<'a, D>,
    pub send_merkle_accumulator: MerkleAccumulator<'a, D>,
    pub programs: Programs<'a, D>,
    pub blockhashes: Blockhashes<'a, D>,
    pub chain_id: StorageBackedBigUint,
    pub chain_config: StorageBackedBytes,
    pub genesis_block_num: StorageBackedUint64,
    pub infra_fee_account: StorageBackedAddress,
    pub brotli_compression_level: StorageBackedUint64,
    pub backing_storage: Storage<'a, D>,
    pub burner: B,
    pub native_token_enabled_from_time: StorageBackedUint64,
    pub native_token_owners: AddressSet<'a, D>,
    pub transaction_filtering_enabled_from_time: StorageBackedUint64,
    pub transaction_filterers: AddressSet<'a, D>,
    pub features: Features,
    pub filtered_funds_recipient: StorageBackedAddress,
    pub filtered_transactions: FilteredTransactionsState<'a, D>,
    pub collect_tips: StorageBackedUint64,
}

impl<'a, D, B: Burner> ArbosState<'a, D, B> {
    // --- Accessor methods ---

    pub fn arbos_version(&self) -> u64 {
        self.arbos_version
    }

    pub fn backing_storage(&self) -> &Storage<'a, D> {
        &self.backing_storage
    }

    pub fn brotli_compression_level<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<u64, ArbosStateError> {
        Ok(self.brotli_compression_level.get(backend)?)
    }

    pub fn set_brotli_compression_level<C: StorageBackend>(
        &self,
        backend: &mut C,
        level: u64,
    ) -> Result<(), ArbosStateError> {
        const LEVEL_WELL: u64 = 11;
        if level > LEVEL_WELL {
            return Err(ArbosStateError::InvalidBrotliCompressionLevel);
        }
        Ok(self.brotli_compression_level.set(backend, level)?)
    }

    /// Whether tip collection is enabled. Always false before ArbOS 60.
    pub fn collect_tips<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<bool, ArbosStateError> {
        if self.arbos_version < 60 {
            return Ok(false);
        }
        Ok(self.collect_tips.get(backend)? != 0)
    }

    pub fn set_collect_tips<C: StorageBackend>(
        &self,
        backend: &mut C,
        enabled: bool,
    ) -> Result<(), ArbosStateError> {
        Ok(self.collect_tips.set(backend, u64::from(enabled))?)
    }

    pub fn chain_id<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<U256, ArbosStateError> {
        Ok(self.chain_id.get(backend)?)
    }

    pub fn chain_config<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<Vec<u8>, ArbosStateError> {
        Ok(self.chain_config.get(backend)?)
    }

    pub fn set_chain_config<C: StorageBackend>(
        &self,
        backend: &mut C,
        config: &[u8],
    ) -> Result<(), ArbosStateError> {
        Ok(self.chain_config.set(backend, config)?)
    }

    pub fn genesis_block_num<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<u64, ArbosStateError> {
        Ok(self.genesis_block_num.get(backend)?)
    }

    pub fn network_fee_account<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<Address, ArbosStateError> {
        Ok(self.network_fee_account.get(backend)?)
    }

    pub fn set_network_fee_account<C: StorageBackend>(
        &self,
        backend: &mut C,
        account: Address,
    ) -> Result<(), ArbosStateError> {
        Ok(self.network_fee_account.set(backend, account)?)
    }

    pub fn infra_fee_account<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<Address, ArbosStateError> {
        Ok(self.infra_fee_account.get(backend)?)
    }

    pub fn set_infra_fee_account<C: StorageBackend>(
        &self,
        backend: &mut C,
        account: Address,
    ) -> Result<(), ArbosStateError> {
        Ok(self.infra_fee_account.set(backend, account)?)
    }

    pub fn filtered_funds_recipient<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<Address, ArbosStateError> {
        Ok(self.filtered_funds_recipient.get(backend)?)
    }

    pub fn filtered_funds_recipient_or_default<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<Address, ArbosStateError> {
        let addr = self.filtered_funds_recipient.get(backend)?;
        if addr == Address::ZERO {
            self.network_fee_account(backend)
        } else {
            Ok(addr)
        }
    }

    pub fn set_filtered_funds_recipient<C: StorageBackend>(
        &self,
        backend: &mut C,
        addr: Address,
    ) -> Result<(), ArbosStateError> {
        Ok(self.filtered_funds_recipient.set(backend, addr)?)
    }

    pub fn native_token_management_from_time<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<u64, ArbosStateError> {
        Ok(self.native_token_enabled_from_time.get(backend)?)
    }

    pub fn set_native_token_management_from_time<C: StorageBackend>(
        &self,
        backend: &mut C,
        time: u64,
    ) -> Result<(), ArbosStateError> {
        Ok(self.native_token_enabled_from_time.set(backend, time)?)
    }

    pub fn transaction_filtering_from_time<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<u64, ArbosStateError> {
        Ok(self.transaction_filtering_enabled_from_time.get(backend)?)
    }

    pub fn set_transaction_filtering_from_time<C: StorageBackend>(
        &self,
        backend: &mut C,
        time: u64,
    ) -> Result<(), ArbosStateError> {
        Ok(self
            .transaction_filtering_enabled_from_time
            .set(backend, time)?)
    }

    pub fn get_scheduled_upgrade<C: SystemStateBackend>(
        &self,
        backend: &mut C,
    ) -> Result<(u64, u64), ArbosStateError> {
        let version = self.upgrade_version.get(backend)?;
        let timestamp = self.upgrade_timestamp.get(backend)?;
        Ok((version, timestamp))
    }

    pub fn schedule_arbos_upgrade<C: StorageBackend>(
        &self,
        backend: &mut C,
        version: u64,
        timestamp: u64,
    ) -> Result<(), ArbosStateError> {
        self.upgrade_version.set(backend, version)?;
        Ok(self.upgrade_timestamp.set(backend, timestamp)?)
    }
}

impl<'a, D: Database, B: Burner> ArbosState<'a, D, B> {
    pub fn set_format_version(&mut self, version: u64) -> Result<(), ArbosStateError> {
        self.arbos_version = version;
        Ok(self
            .backing_storage
            .set_by_uint64(VERSION_OFFSET, B256::from(U256::from(version)))?)
    }

    /// Open existing ArbOS state from storage.
    ///
    /// Returns [`ArbosStateError::Uninitialised`] when the version slot reads
    /// back as zero (expected only at genesis), [`ArbosStateError::Storage`]
    /// when the backing storage layer fails, and
    /// [`ArbosStateError::UnsupportedVersion`] when the stored version is
    /// outside the range this build recognises.
    pub fn open(
        state: &'a mut revm::database::State<D>,
        burner: B,
    ) -> Result<Self, ArbosStateError> {
        let backing_storage = Storage::new(state, B256::ZERO);

        let arbos_version = backing_storage.get_uint64_by_uint64(VERSION_OFFSET)?;
        if arbos_version == 0 {
            return Err(ArbosStateError::Uninitialised);
        }
        if arbos_version > MAX_ARBOS_VERSION_SUPPORTED {
            return Err(ArbosStateError::UnsupportedVersion(arbos_version));
        }

        if arbos_version >= 60 {
            // SAFETY: see `Storage` struct-level invariant. The transient
            // `&mut State` produced by `state_mut()` is dropped at end of
            // statement before any live borrow into `backing_storage` is used
            // again.
            let state_ref = unsafe { backing_storage.state_mut() };
            set_account_nonce(state_ref, FILTERED_TX_STATE_ADDRESS, 1)?;
        }

        let chain_config_key = chain_config_root_key();
        let features_sto = backing_storage.open_sub_storage_with_key(features_root_key());

        Ok(Self {
            arbos_version,
            max_arbos_version_supported: MAX_ARBOS_VERSION_SUPPORTED,
            upgrade_version: StorageBackedUint64::new(B256::ZERO, UPGRADE_VERSION_OFFSET),
            upgrade_timestamp: StorageBackedUint64::new(B256::ZERO, UPGRADE_TIMESTAMP_OFFSET),
            network_fee_account: StorageBackedAddress::new(B256::ZERO, NETWORK_FEE_ACCOUNT_OFFSET),
            l1_pricing_state: L1PricingState::open(
                backing_storage.open_sub_storage_with_key(l1_pricing_root_key()),
                arbos_version,
            ),
            l2_pricing_state: L2PricingState::open(
                backing_storage.open_sub_storage_with_key(l2_pricing_root_key()),
                arbos_version,
            ),
            retryable_state: RetryableState::open(
                backing_storage.open_sub_storage_with_key(retryables_root_key()),
                arbos_version,
            ),
            address_table: address_table::open_address_table(
                backing_storage.open_sub_storage_with_key(address_table_root_key()),
            ),
            chain_owners: address_set::open_address_set(
                backing_storage.open_sub_storage_with_key(chain_owner_root_key()),
            ),
            send_merkle_accumulator: merkle_accumulator::open_merkle_accumulator(
                backing_storage.open_sub_storage_with_key(send_merkle_root_key()),
            ),
            programs: Programs::open(
                arbos_version,
                backing_storage.open_sub_storage_with_key(programs_root_key()),
            ),
            blockhashes: blockhash::open_blockhashes(
                backing_storage.open_sub_storage_with_key(blockhashes_root_key()),
            ),
            chain_id: StorageBackedBigUint::new(B256::ZERO, CHAIN_ID_OFFSET),
            chain_config: StorageBackedBytes::new(chain_config_key),
            genesis_block_num: StorageBackedUint64::new(B256::ZERO, GENESIS_BLOCK_NUM_OFFSET),
            infra_fee_account: StorageBackedAddress::new(B256::ZERO, INFRA_FEE_ACCOUNT_OFFSET),
            brotli_compression_level: StorageBackedUint64::new(
                B256::ZERO,
                BROTLI_COMPRESSION_LEVEL_OFFSET,
            ),
            native_token_enabled_from_time: StorageBackedUint64::new(
                B256::ZERO,
                NATIVE_TOKEN_ENABLED_FROM_TIME_OFFSET,
            ),
            native_token_owners: address_set::open_address_set(
                backing_storage.open_sub_storage_with_key(native_token_owner_root_key()),
            ),
            transaction_filtering_enabled_from_time: StorageBackedUint64::new(
                B256::ZERO,
                TRANSACTION_FILTERING_ENABLED_FROM_TIME_OFFSET,
            ),
            transaction_filterers: address_set::open_address_set(
                backing_storage.open_sub_storage_with_key(transaction_filtering_root_key()),
            ),
            features: features::open_features(features_sto.base_key(), 0),
            filtered_funds_recipient: StorageBackedAddress::new(
                B256::ZERO,
                FILTERED_FUNDS_RECIPIENT_OFFSET,
            ),
            filtered_transactions: FilteredTransactionsState::open(
                backing_storage.open_account(FILTERED_TX_STATE_ADDRESS, B256::ZERO),
                arbos_version,
            ),
            collect_tips: StorageBackedUint64::new(B256::ZERO, COLLECT_TIPS_OFFSET),
            backing_storage,
            burner,
        })
    }

    /// Checks and performs a scheduled ArbOS version upgrade if due.
    pub fn upgrade_arbos_version_if_necessary<C: StorageBackend + AccountBackend>(
        &mut self,
        backend: &mut C,
        current_timestamp: u64,
    ) -> Result<(), ArbosStateError> {
        let scheduled_version = self.upgrade_version.get(backend)?;
        let scheduled_timestamp = self.upgrade_timestamp.get(backend)?;

        if scheduled_version == 0
            || self.arbos_version >= scheduled_version
            || current_timestamp < scheduled_timestamp
        {
            return Ok(());
        }

        if scheduled_version > MAX_ARBOS_VERSION_SUPPORTED {
            return Err(ArbosStateError::UnsupportedScheduledVersion {
                version: scheduled_version,
                max: MAX_ARBOS_VERSION_SUPPORTED,
            });
        }

        let old_version = self.arbos_version;
        self.upgrade_arbos_version(backend, scheduled_version, false)?;

        if old_version != self.arbos_version {
            tracing::info!(
                old_version,
                new_version = self.arbos_version,
                "ArbOS version upgraded"
            );
        }

        Ok(())
    }

    /// Performs version upgrade steps from current version up to `upgrade_to`.
    pub fn upgrade_arbos_version<C: StorageBackend + AccountBackend>(
        &mut self,
        backend: &mut C,
        upgrade_to: u64,
        first_time: bool,
    ) -> Result<(), ArbosStateError> {
        while self.arbos_version < upgrade_to {
            let next = self.arbos_version + 1;

            match next {
                2 => {
                    self.l1_pricing_state
                        .set_last_surplus(backend, U256::ZERO, false)?;
                }
                3 => {
                    self.l1_pricing_state.set_per_batch_gas_cost(backend, 0)?;
                    self.l1_pricing_state
                        .set_amortized_cost_cap_bips(backend, u64::MAX)?;
                }
                4..=9 => {}
                10 => {
                    // SAFETY: see `Storage` struct-level invariant.
                    let state = unsafe { self.backing_storage.state_mut() };
                    let pool_balance =
                        get_account_balance(state, l1_pricing::L1_PRICER_FUNDS_POOL_ADDRESS)?;
                    self.l1_pricing_state
                        .set_l1_fees_available(backend, pool_balance)?;
                }
                11 => {
                    self.l1_pricing_state.set_per_batch_gas_cost(
                        backend,
                        l1_pricing::INITIAL_PER_BATCH_GAS_COST_V12,
                    )?;

                    let old_cap = self.l1_pricing_state.amortized_cost_cap_bips(backend)?;
                    if old_cap == u64::MAX {
                        self.l1_pricing_state
                            .set_amortized_cost_cap_bips(backend, 0)?;
                    }

                    if !first_time {
                        self.chain_owners.clear_list(backend)?;
                    }
                }
                12..=19 => {}
                20 => {
                    self.set_brotli_compression_level(backend, 1)?;
                }
                21..=29 => {}
                30 => {
                    Programs::initialize(
                        next,
                        &self.backing_storage.open_sub_storage(PROGRAMS_SUBSPACE),
                        backend,
                    )?;
                }
                31 => {
                    let mut params = self.programs.params(backend)?;
                    params.upgrade_to_version(2)?;
                    params.save(
                        &self.programs.backing_storage.open_sub_storage(&[0]),
                        backend,
                    )?;
                }
                32 => {}
                33..=39 => {}
                40 => {
                    // SAFETY: see `Storage` struct-level invariant.
                    let state = unsafe { self.backing_storage.state_mut() };
                    set_account_nonce(state, HISTORY_STORAGE_ADDRESS, 1)?;
                    set_account_code(
                        state,
                        HISTORY_STORAGE_ADDRESS,
                        HISTORY_STORAGE_CODE_ARBITRUM.clone(),
                    )?;
                    let mut params = self.programs.params(backend)?;
                    params.upgrade_to_arbos_version(next)?;
                    params.save(
                        &self.programs.backing_storage.open_sub_storage(&[0]),
                        backend,
                    )?;
                }
                41 => {}
                42..=49 => {}
                50 => {
                    let mut params = self.programs.params(backend)?;
                    params.upgrade_to_arbos_version(next)?;
                    params.save(
                        &self.programs.backing_storage.open_sub_storage(&[0]),
                        backend,
                    )?;
                    self.l2_pricing_state.set_max_per_tx_gas_limit(
                        backend,
                        l2_pricing::INITIAL_PER_TX_GAS_LIMIT_V50,
                    )?;
                }
                51 => {}
                52..=58 => {}
                59 => {
                    let mut params = self.programs.params(backend)?;
                    params.upgrade_to_version(3)?;
                    params.save(
                        &self.programs.backing_storage.open_sub_storage(&[0]),
                        backend,
                    )?;
                }
                60 => {
                    let mut params = self.programs.params(backend)?;
                    params.upgrade_to_arbos_version(next)?;
                    params.save(
                        &self.programs.backing_storage.open_sub_storage(&[0]),
                        backend,
                    )?;
                    crate::address_set::initialize_address_set(
                        &self
                            .backing_storage
                            .open_sub_storage(TRANSACTION_FILTERER_SUBSPACE),
                    )?;
                }
                61 => {}
                // Left to Orbit chains for custom upgrades.
                62..=69 => {}
                70 => {
                    let mut params = self.programs.params(backend)?;
                    params.upgrade_to_version(4)?;
                    params.save(
                        &self.programs.backing_storage.open_sub_storage(&[0]),
                        backend,
                    )?;
                    if !backend.has_code(DETERMINISTIC_FACTORY_ADDRESS)? {
                        backend.set_nonce(DETERMINISTIC_FACTORY_ADDRESS, 1)?;
                        backend
                            .set_code(DETERMINISTIC_FACTORY_ADDRESS, DETERMINISTIC_FACTORY_CODE)?;
                    }
                    if first_time {
                        self.l1_pricing_state
                            .set_per_batch_gas_cost(backend, INITIAL_PER_BATCH_GAS_COST_V70)?;
                    } else {
                        // Chains raised this before the fork to cover the storage costs that the
                        // batch cost now includes, so keeping it would charge them twice.
                        let increase = GLAMSTERDAM_BATCH_POSTING_GAS_INCREASE as i64;
                        let per_batch_gas_cost =
                            self.l1_pricing_state.per_batch_gas_cost(backend)?;
                        self.l1_pricing_state.set_per_batch_gas_cost(
                            backend,
                            per_batch_gas_cost.saturating_sub(increase).max(0),
                        )?;
                    }
                    let gas_floor_per_token =
                        self.l1_pricing_state.parent_gas_floor_per_token(backend)?;
                    if gas_floor_per_token == TX_COST_FLOOR_PER_TOKEN_EIP7623 {
                        self.l1_pricing_state.set_parent_gas_floor_per_token(
                            backend,
                            TX_COST_FLOOR_PER_TOKEN_EIP7976,
                        )?;
                    }
                }
                _ => {
                    tracing::error!(version = next, "unsupported ArbOS version");
                    return Err(ArbosStateError::UnsupportedRunningVersion(next));
                }
            }

            for &(address, version) in PRECOMPILE_MIN_ARBOS_VERSIONS {
                if version == next {
                    // SAFETY: see `Storage` struct-level invariant.
                    let state = unsafe { self.backing_storage.state_mut() };
                    set_account_code(state, address, Bytes::from_static(&[0xFE]))?;
                }
            }

            self.arbos_version = next;
            self.programs.arbos_version = next;
            self.l1_pricing_state.arbos_version = next;
            self.l2_pricing_state.arbos_version = next;
            self.retryable_state.arbos_version = next;
        }

        if first_time && upgrade_to >= 6 {
            if upgrade_to < 11 {
                self.l1_pricing_state
                    .set_per_batch_gas_cost(backend, l1_pricing::INITIAL_PER_BATCH_GAS_COST_V6)?;
            }
            self.l1_pricing_state.set_equilibration_units(
                backend,
                U256::from(l1_pricing::INITIAL_EQUILIBRATION_UNITS_V6),
            )?;
            self.l2_pricing_state.set_speed_limit_per_second(
                backend,
                l2_pricing::INITIAL_SPEED_LIMIT_PER_SECOND_V6,
            )?;
            self.l2_pricing_state
                .set_max_per_block_gas_limit(backend, l2_pricing::INITIAL_PER_BLOCK_GAS_LIMIT_V6)?;
        }

        self.set_format_version(self.arbos_version)?;

        Ok(())
    }
}

/// Open a detached [`ArbosState`] backed by any [`StorageBackend`].
///
/// Reads only the version slot up front; all subsequent access goes through
/// `backend`. Intended for callers that have a storage view but no executor
/// state pointer — precompile handlers via `EvmInternals`, RPC tools reading
/// historical state through a `StateProvider`, etc. The version slot is read
/// up front so a mismatch between the pinned build and the stored ArbOS
/// version surfaces as [`ArbosStateError::UnsupportedVersion`] instead of
/// silently reading the wrong slot.
pub fn arbos_from_input<S: StorageBackend, B: Burner>(
    backend: &mut S,
    burner: B,
) -> Result<ArbosState<'static, Detached, B>, ArbosStateError> {
    let version_slot = storage_key_map(&[], VERSION_OFFSET);
    let raw_version =
        StorageBackend::sload(backend, ARBOS_STATE_ADDRESS, version_slot).map_err(Into::into)?;
    open_detached(raw_version, burner)
}

/// Open a detached [`ArbosState`] backed by any [`SystemStateBackend`].
///
/// Behaviourally identical to [`arbos_from_input`] but reads the version slot
/// via the non-journaled [`SystemStateBackend::sload_system`] path. Intended
/// for callers that want to skip the EVM journal — typically precompile
/// handlers caching the ArbosState across calls within a single block.
pub fn arbos_from_input_system<S: SystemStateBackend, B: Burner>(
    backend: &mut S,
    burner: B,
) -> Result<ArbosState<'static, Detached, B>, ArbosStateError> {
    let version_slot = storage_key_map(&[], VERSION_OFFSET);
    let raw_version = SystemStateBackend::sload_system(backend, ARBOS_STATE_ADDRESS, version_slot)
        .map_err(Into::into)?;
    open_detached(raw_version, burner)
}

fn open_detached<B: Burner>(
    raw_version: U256,
    burner: B,
) -> Result<ArbosState<'static, Detached, B>, ArbosStateError> {
    let arbos_version = u64::try_from(raw_version).unwrap_or(0);
    if arbos_version == 0 {
        return Err(ArbosStateError::Uninitialised);
    }
    if arbos_version > MAX_ARBOS_VERSION_SUPPORTED {
        return Err(ArbosStateError::UnsupportedVersion(arbos_version));
    }

    let backing_storage = Storage::<Detached>::detached(ARBOS_STATE_ADDRESS, B256::ZERO);
    let chain_config_key = chain_config_root_key();
    let features_sto = backing_storage.open_sub_storage_with_key(features_root_key());

    Ok(ArbosState {
        arbos_version,
        max_arbos_version_supported: MAX_ARBOS_VERSION_SUPPORTED,
        upgrade_version: StorageBackedUint64::new(B256::ZERO, UPGRADE_VERSION_OFFSET),
        upgrade_timestamp: StorageBackedUint64::new(B256::ZERO, UPGRADE_TIMESTAMP_OFFSET),
        network_fee_account: StorageBackedAddress::new(B256::ZERO, NETWORK_FEE_ACCOUNT_OFFSET),
        l1_pricing_state: L1PricingState::open(
            backing_storage.open_sub_storage_with_key(l1_pricing_root_key()),
            arbos_version,
        ),
        l2_pricing_state: L2PricingState::open(
            backing_storage.open_sub_storage_with_key(l2_pricing_root_key()),
            arbos_version,
        ),
        retryable_state: RetryableState::open(
            backing_storage.open_sub_storage_with_key(retryables_root_key()),
            arbos_version,
        ),
        address_table: address_table::open_address_table(
            backing_storage.open_sub_storage_with_key(address_table_root_key()),
        ),
        chain_owners: address_set::open_address_set(
            backing_storage.open_sub_storage_with_key(chain_owner_root_key()),
        ),
        send_merkle_accumulator: merkle_accumulator::open_merkle_accumulator(
            backing_storage.open_sub_storage_with_key(send_merkle_root_key()),
        ),
        programs: Programs::open(
            arbos_version,
            backing_storage.open_sub_storage_with_key(programs_root_key()),
        ),
        blockhashes: blockhash::open_blockhashes(
            backing_storage.open_sub_storage_with_key(blockhashes_root_key()),
        ),
        chain_id: StorageBackedBigUint::new(B256::ZERO, CHAIN_ID_OFFSET),
        chain_config: StorageBackedBytes::new(chain_config_key),
        genesis_block_num: StorageBackedUint64::new(B256::ZERO, GENESIS_BLOCK_NUM_OFFSET),
        infra_fee_account: StorageBackedAddress::new(B256::ZERO, INFRA_FEE_ACCOUNT_OFFSET),
        brotli_compression_level: StorageBackedUint64::new(
            B256::ZERO,
            BROTLI_COMPRESSION_LEVEL_OFFSET,
        ),
        native_token_enabled_from_time: StorageBackedUint64::new(
            B256::ZERO,
            NATIVE_TOKEN_ENABLED_FROM_TIME_OFFSET,
        ),
        native_token_owners: address_set::open_address_set(
            backing_storage.open_sub_storage_with_key(native_token_owner_root_key()),
        ),
        transaction_filtering_enabled_from_time: StorageBackedUint64::new(
            B256::ZERO,
            TRANSACTION_FILTERING_ENABLED_FROM_TIME_OFFSET,
        ),
        transaction_filterers: address_set::open_address_set(
            backing_storage.open_sub_storage_with_key(transaction_filtering_root_key()),
        ),
        features: features::open_features(features_sto.base_key(), 0),
        filtered_funds_recipient: StorageBackedAddress::new(
            B256::ZERO,
            FILTERED_FUNDS_RECIPIENT_OFFSET,
        ),
        filtered_transactions: FilteredTransactionsState::open(
            Storage::<Detached>::detached(FILTERED_TX_STATE_ADDRESS, B256::ZERO),
            arbos_version,
        ),
        collect_tips: StorageBackedUint64::new(B256::ZERO, COLLECT_TIPS_OFFSET),
        backing_storage,
        burner,
    })
}

#[cfg(test)]
mod tests {
    use alloy_primitives::keccak256;
    use arb_chainspec::arbos_version::ARBOS_VERSION_70;
    use revm::{
        database::{CacheDB, EmptyDB, State},
        state::{AccountInfo, Bytecode},
    };

    use super::*;
    use crate::burn::SystemBurner;

    fn bootstrap_at<D: Database>(
        state: &mut State<D>,
        version: u64,
    ) -> Result<ArbosState<'_, D, SystemBurner>, ArbosStateError> {
        initialize::bootstrap(
            state,
            412_346,
            Address::ZERO,
            Address::ZERO,
            U256::ZERO,
            version,
            SystemBurner::new(None, false),
        )
    }

    fn factory<D: Database>(state: &mut State<D>) -> AccountInfo {
        state
            .basic(DETERMINISTIC_FACTORY_ADDRESS)
            .expect("read factory")
            .expect("factory account exists")
    }

    #[test]
    fn new_chain_at_arbos_70() {
        let mut state = State::builder().with_bundle_update().build();
        {
            let arbos_state = bootstrap_at(&mut state, ARBOS_VERSION_70).expect("bootstrap");
            let mut backend = arbos_state.backing_storage.clone();
            assert_eq!(arbos_state.arbos_version(), ARBOS_VERSION_70);
            assert_eq!(
                arbos_state
                    .l1_pricing_state
                    .per_batch_gas_cost(&mut backend)
                    .expect("per batch gas cost"),
                304_160
            );
            assert_eq!(
                arbos_state
                    .l1_pricing_state
                    .parent_gas_floor_per_token(&mut backend)
                    .expect("parent gas floor per token"),
                0
            );
        }

        let factory = factory(&mut state);
        assert_eq!(factory.code_hash, keccak256(&DETERMINISTIC_FACTORY_CODE));
        assert_eq!(factory.nonce, 1);
    }

    #[test]
    fn arbos_70_keeps_a_factory_already_in_the_database() {
        let existing = Bytes::from_static(&[0x60, 0x00, 0x60, 0x00, 0xf3]);
        let mut database = CacheDB::new(EmptyDB::default());
        database.insert_account_info(
            DETERMINISTIC_FACTORY_ADDRESS,
            AccountInfo {
                balance: U256::from(5),
                nonce: 7,
                code_hash: keccak256(&existing),
                code: Some(Bytecode::new_raw(existing.clone())),
                ..Default::default()
            },
        );
        let mut state = State::builder()
            .with_database(database)
            .with_bundle_update()
            .build();
        bootstrap_at(&mut state, ARBOS_VERSION_70).expect("bootstrap");

        let factory = factory(&mut state);
        assert_eq!(factory.code_hash, keccak256(&existing));
        assert_eq!(factory.nonce, 7);
        assert_eq!(factory.balance, U256::from(5));
    }

    #[test]
    fn upgrade_past_arbos_70_fails() {
        let mut state = State::builder().with_bundle_update().build();
        let result = bootstrap_at(&mut state, ARBOS_VERSION_70 + 1);
        assert!(
            matches!(result, Err(ArbosStateError::UnsupportedRunningVersion(version)) if version == ARBOS_VERSION_70 + 1)
        );
    }
}
