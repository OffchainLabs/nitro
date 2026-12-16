// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! ArbOS genesis state initialization.
//!
//! Initializes ArbOS system state from a Nitro initialization message.

use ::arbos::{
    arbos_state::{
        ArbosState, ArbosStateError, GENESIS_BLOCK_NUM_OFFSET, MAX_ARBOS_VERSION_SUPPORTED,
    },
    burn::SystemBurner,
    l1_pricing, l2_pricing,
    types::ParsedInitMessage,
};
use alloy_primitives::{Address, B256, Bytes, U256, address};
use arb_storage::{
    ARBOS_STATE_ADDRESS, Storage, StorageBackedBigUint, StorageBackedBytes,
    layout::{
        ADDRESS_TABLE_SUBSPACE, BLOCKHASHES_SUBSPACE, CHAIN_CONFIG_SUBSPACE, CHAIN_OWNER_SUBSPACE,
        FEATURES_SUBSPACE, L1_PRICING_SUBSPACE, L2_PRICING_SUBSPACE, RETRYABLES_SUBSPACE,
        SEND_MERKLE_SUBSPACE,
    },
    set_account_code, set_account_nonce,
};
use revm::{Database, database::State};
use tracing::{info, warn};

use crate::error::GenesisError;

/// Precompile addresses that exist at genesis (version 0).
/// Only these get the `[0xFE]` invalid code marker at init time.
/// Later precompiles (ArbWasm, ArbWasmCache, etc.) get code when their
/// ArbOS version is reached during the upgrade path.
const GENESIS_PRECOMPILE_ADDRESSES: [Address; 14] = [
    address!("0000000000000000000000000000000000000064"), // ArbSys
    address!("0000000000000000000000000000000000000065"), // ArbInfo
    address!("0000000000000000000000000000000000000066"), // ArbAddressTable
    address!("0000000000000000000000000000000000000067"), // ArbBLS
    address!("0000000000000000000000000000000000000068"), // ArbFunctionTable
    address!("0000000000000000000000000000000000000069"), // ArbosTest
    address!("000000000000000000000000000000000000006b"), // ArbOwnerPublic
    address!("000000000000000000000000000000000000006c"), // ArbGasInfo
    address!("000000000000000000000000000000000000006d"), // ArbAggregator
    address!("000000000000000000000000000000000000006e"), // ArbRetryableTx
    address!("000000000000000000000000000000000000006f"), // ArbStatistics
    address!("0000000000000000000000000000000000000070"), // ArbOwner
    address!("00000000000000000000000000000000000000ff"), // ArbDebug
    address!("00000000000000000000000000000000000a4b05"), // ArbosActs
];

/// The initial ArbOS version for Arbitrum Sepolia genesis.
/// The upgrade_arbos_version path handles stepping through all intermediate versions.
pub const INITIAL_ARBOS_VERSION: u64 = 10;

/// Default chain owner for Arbitrum Sepolia.
pub const DEFAULT_CHAIN_OWNER: Address = address!("0000000000000000000000000000000000000000");

/// Initialize ArbOS state in a freshly created database.
///
/// This sets up:
/// - ArbOS version (set to 1, then upgrade to target version)
/// - All precompile accounts with `[0xFE]` invalid code marker
/// - L1 pricing state (initial base fee, batch poster table)
/// - L2 pricing state (base fee, gas pool, speed limit)
/// - Retryable state, address table, merkle accumulator, blockhashes
/// - Chain owner and chain config
///
/// The `init_msg` comes from parsing the L1 Initialize message (Kind=11).
#[derive(Debug, Clone, Copy, Default)]
pub struct ArbOSInit {
    pub native_token_supply_management_enabled: bool,
    pub transaction_filtering_enabled: bool,
    pub additional_chain_owner: Option<Address>,
}

pub fn initialize_arbos_state<D: Database>(
    state: &mut State<D>,
    init_msg: &ParsedInitMessage,
    chain_id: u64,
    genesis_block_num: u64,
    target_arbos_version: u64,
    chain_owner: Address,
    arbos_init: ArbOSInit,
) -> Result<(), GenesisError> {
    // The upgrade steps go up to ArbOS 70, but a state above the supported version can't be opened.
    if target_arbos_version > MAX_ARBOS_VERSION_SUPPORTED {
        return Err(GenesisError::Upgrade {
            target: target_arbos_version,
            source: ArbosStateError::UnsupportedVersion(target_arbos_version),
        });
    }
    let mut backing = Storage::new(state, B256::ZERO);
    if backing.get_uint64_by_uint64(0).unwrap_or(0) != 0 {
        return Err(GenesisError::AlreadyInitialized);
    }

    info!(
        target: "arb::genesis",
        chain_id,
        target_arbos_version,
        initial_l1_base_fee = %init_msg.initial_l1_base_fee,
        "Initializing ArbOS state"
    );

    // SAFETY: genesis runs single-threaded; no two state_mut borrows are live
    // concurrently. `backing` is the only live Storage handle.
    set_account_nonce(unsafe { backing.state_mut() }, ARBOS_STATE_ADDRESS, 1).map_err(
        |source| GenesisError::StorageWrite {
            what: "ArbOS account nonce",
            source,
        },
    )?;

    // 1. Set version to 1 (base version before upgrades).
    backing
        .set_by_uint64(0, B256::from(U256::from(1u64)))
        .map_err(|source| GenesisError::StorageWrite {
            what: "initial version",
            source,
        })?;

    // 2. Set chain ID.
    // SAFETY: see initial state_mut() comment; no overlapping Storage handles.
    StorageBackedBigUint::new(B256::ZERO, 4)
        .set(unsafe { backing.state_mut() }, U256::from(chain_id))
        .map_err(|source| GenesisError::StorageWrite {
            what: "chain id",
            source,
        })?;
    backing
        .set_by_uint64(
            GENESIS_BLOCK_NUM_OFFSET,
            B256::from(U256::from(genesis_block_num)),
        )
        .map_err(|source| GenesisError::StorageWrite {
            what: "genesis block number",
            source,
        })?;

    // 3. Install precompile code markers for version-0 precompiles only.
    for addr in &GENESIS_PRECOMPILE_ADDRESSES {
        // SAFETY: see initial state_mut() comment.
        set_account_code(
            unsafe { backing.state_mut() },
            *addr,
            Bytes::from_static(&[0xFE]),
        )
        .map_err(|source| GenesisError::StorageWrite {
            what: "precompile code marker",
            source,
        })?;
    }

    // 3b. Set network fee account (chain owner for version >= 2).
    if target_arbos_version >= 2 {
        let mut hash = B256::ZERO;
        hash[12..32].copy_from_slice(chain_owner.as_slice());
        backing
            .set_by_uint64(3, hash)
            .map_err(|source| GenesisError::StorageWrite {
                what: "network fee account",
                source,
            })?;
    }

    // 3c. Store serialized chain config.
    if !init_msg.serialized_chain_config.is_empty() {
        let cc_sto = backing.open_sub_storage(CHAIN_CONFIG_SUBSPACE);
        let cc_bytes = StorageBackedBytes::new(cc_sto.base_key());
        // SAFETY: see initial state_mut() comment.
        cc_bytes
            .set(
                unsafe { backing.state_mut() },
                &init_msg.serialized_chain_config,
            )
            .map_err(|source| GenesisError::StorageWrite {
                what: "chain config",
                source,
            })?;
    }

    // 4. Initialize L1 pricing state.
    let l1_sto = backing.open_sub_storage(L1_PRICING_SUBSPACE);
    let rewards_recipient = if target_arbos_version >= 2 {
        chain_owner
    } else {
        Address::ZERO
    };
    // SAFETY: see initial state_mut() comment.
    l1_pricing::L1PricingState::initialize(
        &l1_sto,
        unsafe { backing.state_mut() },
        rewards_recipient,
        init_msg.initial_l1_base_fee,
    )
    .map_err(|e| GenesisError::InitSubsystem {
        subsystem: "L1 pricing",
        source: e.into(),
    })?;

    // 5. Initialize L2 pricing state.
    let l2_sto = backing.open_sub_storage(L2_PRICING_SUBSPACE);
    // SAFETY: see initial state_mut() comment.
    l2_pricing::L2PricingState::initialize(&l2_sto, unsafe { backing.state_mut() }).map_err(
        |e| GenesisError::InitSubsystem {
            subsystem: "L2 pricing",
            source: e.into(),
        },
    )?;

    // 6. Initialize retryable state.
    let ret_sto = backing.open_sub_storage(RETRYABLES_SUBSPACE);
    arbos::retryables::RetryableState::initialize(&ret_sto).map_err(|e| {
        GenesisError::InitSubsystem {
            subsystem: "retryables",
            source: e.into(),
        }
    })?;

    // 7. Initialize address table (no-op but call for consistency).
    let at_sto = backing.open_sub_storage(ADDRESS_TABLE_SUBSPACE);
    arbos::address_table::initialize_address_table(&at_sto);

    // 8. Initialize chain owners.
    let co_sto = backing.open_sub_storage(CHAIN_OWNER_SUBSPACE);
    arbos::address_set::initialize_address_set(&co_sto).map_err(|e| {
        GenesisError::InitSubsystem {
            subsystem: "chain owners",
            source: e.into(),
        }
    })?;

    // 9. Initialize merkle accumulator.
    let ma_sto = backing.open_sub_storage(SEND_MERKLE_SUBSPACE);
    arbos::merkle_accumulator::initialize_merkle_accumulator(&ma_sto);

    // 10. Initialize blockhashes.
    let bh_sto = backing.open_sub_storage(BLOCKHASHES_SUBSPACE);
    arbos::blockhash::initialize_blockhashes(&bh_sto);

    // 11. Initialize features.
    let _feat_sto = backing.open_sub_storage(FEATURES_SUBSPACE);

    // Open after persisting `version = 1` above. A failure here means the
    // freshly written version word is unreadable, which is unrecoverable
    // during genesis bring-up.
    // SAFETY: see initial state_mut() comment.
    let mut arb_state = ArbosState::open(
        unsafe { backing.state_mut() },
        SystemBurner::new(None, false),
    )
    .expect("open ArbOS state after genesis initial setup");

    // SAFETY: see initial state_mut() comment.
    arb_state
        .chain_owners
        .add(unsafe { backing.state_mut() }, chain_owner)
        .map_err(|e| GenesisError::InitSubsystem {
            subsystem: "chain owner",
            source: e.into(),
        })?;

    if arbos_init.native_token_supply_management_enabled {
        // SAFETY: see initial state_mut() comment.
        arb_state
            .set_native_token_management_from_time(unsafe { backing.state_mut() }, 1)
            .map_err(|source| GenesisError::InitSubsystem {
                subsystem: "native token management",
                source,
            })?;
    }
    if arbos_init.transaction_filtering_enabled {
        // SAFETY: see initial state_mut() comment.
        arb_state
            .set_transaction_filtering_from_time(unsafe { backing.state_mut() }, 1)
            .map_err(|source| GenesisError::InitSubsystem {
                subsystem: "transaction filtering",
                source,
            })?;
    }

    if target_arbos_version > 1 {
        // SAFETY: see initial state_mut() comment.
        arb_state
            .upgrade_arbos_version(unsafe { backing.state_mut() }, target_arbos_version, true)
            .map_err(|source| GenesisError::Upgrade {
                target: target_arbos_version,
                source,
            })?;
    }

    if let Some(additional_chain_owner) = arbos_init.additional_chain_owner {
        arb_state
            .chain_owners
            .add(&mut backing, additional_chain_owner)
            .map_err(|err| GenesisError::InitSubsystem {
                subsystem: "additional chain owner",
                source: err.into(),
            })?;
    }

    info!(
        target: "arb::genesis",
        final_version = arb_state.arbos_version(),
        "ArbOS state initialized"
    );

    Ok(())
}

/// Check if ArbOS state is already initialized in the given state database.
pub fn is_arbos_initialized<D: Database>(state: &mut State<D>) -> bool {
    let backing = Storage::new(state, B256::ZERO);
    backing.get_uint64_by_uint64(0).unwrap_or(0) != 0
}

/// Apply cached ArbOS Init during block 1.
/// Two cases:
///   - ArbOS not yet initialized (no chainspec alloc): full init from message.
///   - ArbOS already initialized (chainspec did it with placeholder L1 base fee): override the L1
///     price_per_unit slot with the value from the init message, since chainspec has no way to know
///     the real value.
pub fn apply_cached_init<D: Database>(
    state: &mut State<D>,
    initial_message: &ParsedInitMessage,
    chain_id: u64,
    parent_arbos_version: u64,
    l2_block_number: u64,
    genesis_block_number: u64,
) -> Result<(), GenesisError> {
    if !is_arbos_initialized(state) {
        // Honor the genesis-declared ArbOS version from the parent
        // header's mix_hash so chain specs that target a higher
        // initial version (e.g. v30 / v50 spec fixtures) get the
        // matching hardfork-equivalent EVM activation rather than
        // booting at the v10 default.
        let initial_version = std::env::var("ARB_INITIAL_ARBOS_VERSION")
            .ok()
            .and_then(|v| v.parse::<u64>().ok())
            .unwrap_or({
                if parent_arbos_version > 0 {
                    parent_arbos_version
                } else {
                    INITIAL_ARBOS_VERSION
                }
            });
        info!(
            target: "block_producer",
            initial_version,
            "Applying cached ArbOS Init during block {} execution",
            l2_block_number
        );
        return initialize_arbos_state(
            state,
            initial_message,
            chain_id,
            genesis_block_number,
            initial_version,
            DEFAULT_CHAIN_OWNER,
            ArbOSInit::default(),
        );
    }

    info!(
        target: "block_producer",
        initial_l1_base_fee = %initial_message.initial_l1_base_fee,
        "ArbOS already initialized; overriding L1 price_per_unit from Init message"
    );
    let mut arb_state =
        ArbosState::open(state, SystemBurner::new(None, false)).map_err(|source| {
            GenesisError::InitSubsystem {
                subsystem: "arbos state",
                source,
            }
        })?;
    // SAFETY: see `Storage::state_mut()` invariant. The returned reference
    // inherits the storage handle's `'a` lifetime, decoupled from `&arb_state`.
    let state_ref = unsafe { arb_state.backing_storage.state_mut() };
    arb_state
        .l1_pricing_state
        .set_price_per_unit(&mut *state_ref, initial_message.initial_l1_base_fee)
        .map_err(|e| GenesisError::InitSubsystem {
            subsystem: "L1 pricing",
            source: e.into(),
        })?;
    if let Ok(target) = std::env::var("ARB_INITIAL_ARBOS_VERSION")
        && let Ok(target_version) = target.parse::<u64>()
    {
        let current = arb_state.arbos_version();
        if target_version > MAX_ARBOS_VERSION_SUPPORTED {
            warn!(
                target: "block_producer",
                target_version,
                max = MAX_ARBOS_VERSION_SUPPORTED,
                "ARB_INITIAL_ARBOS_VERSION exceeds the supported ArbOS version, ignoring it"
            );
        } else if target_version > current {
            match arb_state.upgrade_arbos_version(&mut *state_ref, target_version, true) {
                Err(e) => {
                    info!(target: "block_producer", err = ?e, target_version, "ArbOS upgrade via env var failed");
                }
                _ => {
                    info!(
                        target: "block_producer",
                        from = current,
                        to = target_version,
                        "ArbOS upgraded via ARB_INITIAL_ARBOS_VERSION"
                    );
                }
            }
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use ::arbos::arbos_state::arbos_from_input;
    use arb_chainspec::ARBITRUM_ONE_NITRO_GENESIS_BLOCK;
    use revm::database::{EmptyDB, StateBuilder};

    use super::*;

    #[test]
    fn cached_init_uses_configured_genesis_block_number() {
        let mut state = StateBuilder::new()
            .with_database(EmptyDB::default())
            .with_bundle_update()
            .build();
        let genesis_block_number = ARBITRUM_ONE_NITRO_GENESIS_BLOCK;
        apply_cached_init(
            &mut state,
            &ParsedInitMessage {
                chain_id: U256::from(42_161),
                initial_l1_base_fee: U256::ZERO,
                serialized_chain_config: Vec::new(),
            },
            42_161,
            6,
            genesis_block_number,
            genesis_block_number,
        )
        .expect("apply cached init");

        let arbos =
            arbos_from_input(&mut state, SystemBurner::new(None, false)).expect("open ArbOS state");
        assert_eq!(
            arbos
                .genesis_block_num(&mut state)
                .expect("read genesis block number"),
            genesis_block_number
        );
    }

    #[test]
    fn initialize_rejects_unsupported_arbos_version() {
        let mut state = StateBuilder::new()
            .with_database(EmptyDB::default())
            .with_bundle_update()
            .build();
        let target = MAX_ARBOS_VERSION_SUPPORTED + 1;
        let result = initialize_arbos_state(
            &mut state,
            &ParsedInitMessage {
                chain_id: U256::from(42_161),
                initial_l1_base_fee: U256::ZERO,
                serialized_chain_config: Vec::new(),
            },
            42_161,
            0,
            target,
            DEFAULT_CHAIN_OWNER,
            ArbOSInit::default(),
        );

        let Err(GenesisError::Upgrade {
            target: rejected,
            source: ArbosStateError::UnsupportedVersion(version),
        }) = result
        else {
            panic!("expected an unsupported version error, got {result:?}");
        };
        assert_eq!(rejected, target);
        assert_eq!(version, target);
        assert!(!is_arbos_initialized(&mut state));
    }
}
