// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use arb_storage::StorageError;

use crate::address_set::AddressSetError;

/// Errors raised by the L1 pricing subsystem (batch poster table and update
/// model).
#[derive(Clone, thiserror::Error, Debug)]
pub enum L1PricingError {
    /// Underlying storage failure.
    #[error(transparent)]
    Storage(#[from] StorageError),

    /// The batch-poster table is backed by an [`AddressSet`], so its lookup
    /// failures surface here.
    #[error(transparent)]
    AddressSet(#[from] AddressSetError),

    /// `open_poster(create_if_not_exist=false)` was called with an unknown
    /// address.
    #[error("batch poster not found")]
    BatchPosterNotFound,

    /// `add_poster` was called with an address that is already a poster.
    #[error("batch poster already exists")]
    BatchPosterAlreadyExists,

    /// `set_parent_gas_floor_per_token` requires ArbOS v50 or later.
    #[error("parent gas floor is unsupported before ArbOS v50")]
    ParentGasFloorUnsupportedVersion,

    /// `update_for_batch_poster_spending` was called with a time outside the
    /// monotonic window `[last_update_time, current_time]`.
    #[error("invalid update time")]
    InvalidUpdateTime,

    /// The batch posting report update is not ported for ArbOS 0 and 1.
    #[error("L1 pricing update is not supported on ArbOS version {0}")]
    UnsupportedArbosVersion(u64),

    /// The adjusted price per unit does not fit in 256 bits. Go's
    /// `StorageBackedBigUint.SetChecked` rejects this too.
    #[error("overflow setting L1 pricing price per unit")]
    PricePerUnitOverflow,

    /// `adjust_price_per_unit` divides by inertia and equilibration units,
    /// which Go panics on when zero.
    #[error("division by zero in L1 pricing update")]
    DivisionByZero,

    /// A payout exceeded the tracked `l1_fees_available`.
    #[error("insufficient L1 fees available")]
    InsufficientL1FeesAvailable,

    /// A payment from the L1 pricer funds pool failed.
    #[error(transparent)]
    Balance(#[from] crate::util::BalanceError),
}
