// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod batch_poster;
mod error;

use alloy_primitives::{Address, U256};
use arb_storage::{
    Storage, StorageBackedAddress, StorageBackedBigInt, StorageBackedBigUint, StorageBackedInt64,
    StorageBackedUint64, StorageBackend, SystemStateBackend,
};
pub use arbos_types::BATCH_POSTER_ADDRESS;
use arbos_types::GLAMSTERDAM_BATCH_POSTING_GAS_INCREASE;
pub use batch_poster::*;
pub use error::L1PricingError;

use crate::util::BalanceError;

// Storage offsets for L1 pricing state.
pub const PAY_REWARDS_TO_OFFSET: u64 = 0;
pub const EQUILIBRATION_UNITS_OFFSET: u64 = 1;
pub const INERTIA_OFFSET: u64 = 2;
pub const PER_UNIT_REWARD_OFFSET: u64 = 3;
pub const LAST_UPDATE_TIME_OFFSET: u64 = 4;
pub const FUNDS_DUE_FOR_REWARDS_OFFSET: u64 = 5;
pub const UNITS_SINCE_OFFSET: u64 = 6;
pub const PRICE_PER_UNIT_OFFSET: u64 = 7;
pub const LAST_SURPLUS_OFFSET: u64 = 8;
pub const PER_BATCH_GAS_COST_OFFSET: u64 = 9;
pub const AMORTIZED_COST_CAP_BIPS_OFFSET: u64 = 10;
pub const L1_FEES_AVAILABLE_OFFSET: u64 = 11;
pub const GAS_FLOOR_PER_TOKEN_OFFSET: u64 = 12;

// Well-known addresses.
pub const BATCH_POSTER_PAY_TO_ADDRESS: Address = BATCH_POSTER_ADDRESS;

pub const L1_PRICER_FUNDS_POOL_ADDRESS: Address = Address::new([
    0xa4, 0xb0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
    0x00, 0x00, 0x00, 0xf6,
]);

// Initial values.
pub const INITIAL_INERTIA: u64 = 10;
pub const INITIAL_PER_UNIT_REWARD: u64 = 10;
pub const INITIAL_EQUILIBRATION_UNITS_V0: u64 = 60 * 16 * 100_000;
pub const INITIAL_EQUILIBRATION_UNITS_V6: u64 = 16 * 10_000_000;
pub const INITIAL_PER_BATCH_GAS_COST_V6: i64 = 100_000;
pub const INITIAL_PER_BATCH_GAS_COST_V12: i64 = 210_000;
/// The value Arbitrum One and Nova set before the Glamsterdam fork.
pub const GLAMSTERDAM_COMPENSATED_PER_BATCH_GAS_COST: i64 = 480_000;
pub const INITIAL_PER_BATCH_GAS_COST_V70: i64 =
    GLAMSTERDAM_COMPENSATED_PER_BATCH_GAS_COST - GLAMSTERDAM_BATCH_POSTING_GAS_INCREASE as i64;

pub const TX_COST_FLOOR_PER_TOKEN_EIP7623: u64 = 10;
pub const TX_COST_FLOOR_PER_TOKEN_EIP7976: u64 = 16;

// EIP-2028 gas cost per non-zero byte of calldata.
pub const TX_DATA_NON_ZERO_GAS_EIP2028: u64 = 16;

// Estimation padding constants.
pub const ESTIMATION_PADDING_UNITS: u64 = TX_DATA_NON_ZERO_GAS_EIP2028 * 16;
pub const ESTIMATION_PADDING_BASIS_POINTS: u64 = 100;
const ONE_IN_BIPS: u64 = 10000;

/// L1 pricing state manages the cost model for L1 data posting.
pub struct L1PricingState<'a, D> {
    pub backing_storage: Storage<'a, D>,
    pay_rewards_to: StorageBackedAddress,
    equilibration_units: StorageBackedBigUint,
    inertia: StorageBackedUint64,
    per_unit_reward: StorageBackedUint64,
    last_update_time: StorageBackedUint64,
    funds_due_for_rewards: StorageBackedBigInt,
    units_since_update: StorageBackedUint64,
    price_per_unit: StorageBackedBigUint,
    last_surplus: StorageBackedBigInt,
    per_batch_gas_cost: StorageBackedInt64,
    amortized_cost_cap_bips: StorageBackedUint64,
    l1_fees_available: StorageBackedBigUint,
    gas_floor_per_token: StorageBackedUint64,
    pub arbos_version: u64,
}

pub fn initialize_l1_pricing_state<D: revm::Database, B: StorageBackend>(
    sto: &Storage<'_, D>,
    backend: &mut B,
    rewards_recipient: Address,
    initial_l1_base_fee: U256,
) -> Result<(), L1PricingError> {
    let base_key = sto.base_key();

    StorageBackedAddress::new(base_key, PAY_REWARDS_TO_OFFSET).set(backend, rewards_recipient)?;
    StorageBackedBigUint::new(base_key, EQUILIBRATION_UNITS_OFFSET)
        .set(backend, U256::from(INITIAL_EQUILIBRATION_UNITS_V0))?;
    StorageBackedUint64::new(base_key, INERTIA_OFFSET).set(backend, INITIAL_INERTIA)?;
    StorageBackedUint64::new(base_key, PER_UNIT_REWARD_OFFSET)
        .set(backend, INITIAL_PER_UNIT_REWARD)?;
    StorageBackedUint64::new(base_key, LAST_UPDATE_TIME_OFFSET).set(backend, 0)?;
    StorageBackedBigInt::new(base_key, FUNDS_DUE_FOR_REWARDS_OFFSET).set(backend, U256::ZERO)?;
    StorageBackedUint64::new(base_key, UNITS_SINCE_OFFSET).set(backend, 0)?;
    StorageBackedBigUint::new(base_key, PRICE_PER_UNIT_OFFSET).set(backend, initial_l1_base_fee)?;

    initialize_batch_posters_table(sto, backend, BATCH_POSTER_ADDRESS)?;
    Ok(())
}

pub fn open_l1_pricing_state<D>(sto: Storage<'_, D>, arbos_version: u64) -> L1PricingState<'_, D> {
    let base_key = sto.base_key();

    L1PricingState {
        pay_rewards_to: StorageBackedAddress::new(base_key, PAY_REWARDS_TO_OFFSET),
        equilibration_units: StorageBackedBigUint::new(base_key, EQUILIBRATION_UNITS_OFFSET),
        inertia: StorageBackedUint64::new(base_key, INERTIA_OFFSET),
        per_unit_reward: StorageBackedUint64::new(base_key, PER_UNIT_REWARD_OFFSET),
        last_update_time: StorageBackedUint64::new(base_key, LAST_UPDATE_TIME_OFFSET),
        funds_due_for_rewards: StorageBackedBigInt::new(base_key, FUNDS_DUE_FOR_REWARDS_OFFSET),
        units_since_update: StorageBackedUint64::new(base_key, UNITS_SINCE_OFFSET),
        price_per_unit: StorageBackedBigUint::new(base_key, PRICE_PER_UNIT_OFFSET),
        last_surplus: StorageBackedBigInt::new(base_key, LAST_SURPLUS_OFFSET),
        per_batch_gas_cost: StorageBackedInt64::new(base_key, PER_BATCH_GAS_COST_OFFSET),
        amortized_cost_cap_bips: StorageBackedUint64::new(base_key, AMORTIZED_COST_CAP_BIPS_OFFSET),
        l1_fees_available: StorageBackedBigUint::new(base_key, L1_FEES_AVAILABLE_OFFSET),
        gas_floor_per_token: StorageBackedUint64::new(base_key, GAS_FLOOR_PER_TOKEN_OFFSET),
        backing_storage: sto,
        arbos_version,
    }
}

impl<'a, D> L1PricingState<'a, D> {
    pub fn open(sto: Storage<'a, D>, arbos_version: u64) -> Self {
        open_l1_pricing_state(sto, arbos_version)
    }

    pub fn batch_poster_table(&self) -> BatchPostersTable<'a, D> {
        BatchPostersTable::open(&self.backing_storage)
    }

    // --- Getters/Setters ---

    pub fn pay_rewards_to<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<Address, L1PricingError> {
        Ok(self.pay_rewards_to.get(backend)?)
    }

    pub fn set_pay_rewards_to<B: StorageBackend>(
        &self,
        backend: &mut B,
        addr: Address,
    ) -> Result<(), L1PricingError> {
        Ok(self.pay_rewards_to.set(backend, addr)?)
    }

    pub fn equilibration_units<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<U256, L1PricingError> {
        Ok(self.equilibration_units.get(backend)?)
    }

    pub fn set_equilibration_units<B: StorageBackend>(
        &self,
        backend: &mut B,
        units: U256,
    ) -> Result<(), L1PricingError> {
        Ok(self.equilibration_units.set(backend, units)?)
    }

    pub fn inertia<B: SystemStateBackend>(&self, backend: &mut B) -> Result<u64, L1PricingError> {
        Ok(self.inertia.get(backend)?)
    }

    pub fn set_inertia<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: u64,
    ) -> Result<(), L1PricingError> {
        Ok(self.inertia.set(backend, val)?)
    }

    pub fn per_unit_reward<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, L1PricingError> {
        Ok(self.per_unit_reward.get(backend)?)
    }

    pub fn set_per_unit_reward<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: u64,
    ) -> Result<(), L1PricingError> {
        Ok(self.per_unit_reward.set(backend, val)?)
    }

    pub fn last_update_time<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, L1PricingError> {
        Ok(self.last_update_time.get(backend)?)
    }

    pub fn set_last_update_time<B: StorageBackend>(
        &self,
        backend: &mut B,
        time: u64,
    ) -> Result<(), L1PricingError> {
        Ok(self.last_update_time.set(backend, time)?)
    }

    pub fn funds_due_for_rewards<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<U256, L1PricingError> {
        Ok(self.funds_due_for_rewards.get_raw(backend)?)
    }

    pub fn set_funds_due_for_rewards<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: U256,
    ) -> Result<(), L1PricingError> {
        Ok(self.funds_due_for_rewards.set(backend, val)?)
    }

    pub fn units_since_update<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, L1PricingError> {
        Ok(self.units_since_update.get(backend)?)
    }

    pub fn set_units_since_update<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: u64,
    ) -> Result<(), L1PricingError> {
        Ok(self.units_since_update.set(backend, val)?)
    }

    pub fn add_to_units_since_update<B: StorageBackend>(
        &self,
        backend: &mut B,
        units: u64,
    ) -> Result<(), L1PricingError> {
        let current = self.units_since_update.get(backend)?;
        Ok(self
            .units_since_update
            .set(backend, current.saturating_add(units))?)
    }

    pub fn subtract_from_units_since_update<B: StorageBackend>(
        &self,
        backend: &mut B,
        units: u64,
    ) -> Result<(), L1PricingError> {
        let current = self.units_since_update.get(backend)?;
        Ok(self
            .units_since_update
            .set(backend, current.saturating_sub(units))?)
    }

    pub fn price_per_unit<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<U256, L1PricingError> {
        Ok(self.price_per_unit.get(backend)?)
    }

    pub fn set_price_per_unit<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: U256,
    ) -> Result<(), L1PricingError> {
        Ok(self.price_per_unit.set(backend, val)?)
    }

    pub fn last_surplus<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<(U256, bool), L1PricingError> {
        Ok(self.last_surplus.get_signed(backend)?)
    }

    pub fn set_last_surplus<B: StorageBackend>(
        &self,
        backend: &mut B,
        magnitude: U256,
        negative: bool,
    ) -> Result<(), L1PricingError> {
        if self.arbos_version < 7 {
            // Go's `Set_preVersion7` stores `big.Int.Bytes()`, which drops the sign.
            return Ok(self.last_surplus.set(backend, magnitude)?);
        }
        if negative {
            Ok(self.last_surplus.set_negative(backend, magnitude)?)
        } else {
            Ok(self.last_surplus.set(backend, magnitude)?)
        }
    }

    pub fn per_batch_gas_cost<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<i64, L1PricingError> {
        Ok(self.per_batch_gas_cost.get(backend)?)
    }

    pub fn set_per_batch_gas_cost<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: i64,
    ) -> Result<(), L1PricingError> {
        Ok(self.per_batch_gas_cost.set(backend, val)?)
    }

    pub fn amortized_cost_cap_bips<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, L1PricingError> {
        Ok(self.amortized_cost_cap_bips.get(backend)?)
    }

    pub fn set_amortized_cost_cap_bips<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: u64,
    ) -> Result<(), L1PricingError> {
        Ok(self.amortized_cost_cap_bips.set(backend, val)?)
    }

    pub fn l1_fees_available<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<U256, L1PricingError> {
        Ok(self.l1_fees_available.get(backend)?)
    }

    pub fn set_l1_fees_available<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: U256,
    ) -> Result<(), L1PricingError> {
        Ok(self.l1_fees_available.set(backend, val)?)
    }

    pub fn add_to_l1_fees_available<B: StorageBackend>(
        &self,
        backend: &mut B,
        amount: U256,
    ) -> Result<(), L1PricingError> {
        let current = self.l1_fees_available.get(backend)?;
        Ok(self
            .l1_fees_available
            .set(backend, current.saturating_add(amount))?)
    }

    pub fn parent_gas_floor_per_token<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, L1PricingError> {
        if self.arbos_version < arb_chainspec::arbos_version::ARBOS_VERSION_50 {
            return Ok(0);
        }
        Ok(self.gas_floor_per_token.get(backend)?)
    }

    pub fn set_parent_gas_floor_per_token<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: u64,
    ) -> Result<(), L1PricingError> {
        if self.arbos_version < arb_chainspec::arbos_version::ARBOS_VERSION_50 {
            return Err(L1PricingError::ParentGasFloorUnsupportedVersion);
        }
        Ok(self.gas_floor_per_token.set(backend, val)?)
    }

    // --- Pricing logic ---

    pub fn get_l1_pricing_surplus<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<(U256, bool), L1PricingError> {
        let l1_fees_available = self.l1_fees_available.get(backend)?;
        let bpt = self.batch_poster_table();
        let total_funds_due = bpt.total_funds_due(backend)?;
        let funds_due_for_rewards = self.funds_due_for_rewards(backend)?;

        let need = total_funds_due.saturating_add(funds_due_for_rewards);
        if l1_fees_available >= need {
            Ok((l1_fees_available.saturating_sub(need), false))
        } else {
            Ok((need.saturating_sub(l1_fees_available), true))
        }
    }

    pub fn poster_data_cost<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        calldata_units: u64,
    ) -> Result<U256, L1PricingError> {
        let price = self.price_per_unit(backend)?;
        let batch_cost = self.per_batch_gas_cost(backend)?;

        let calldata_cost = price.saturating_mul(U256::from(calldata_units));
        if batch_cost >= 0 {
            Ok(calldata_cost.saturating_add(U256::from(batch_cost as u64)))
        } else {
            Ok(calldata_cost.saturating_sub(U256::from((-batch_cost) as u64)))
        }
    }

    /// Compute poster cost and units for a transaction on-chain.
    pub fn compute_poster_cost<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        poster: Address,
        tx_bytes: &[u8],
        brotli_compression_level: u64,
    ) -> Result<(U256, u64), L1PricingError> {
        if poster != BATCH_POSTER_ADDRESS {
            return Ok((U256::ZERO, 0));
        }
        let units = self.get_poster_units_without_cache(tx_bytes, brotli_compression_level);
        let price = self.price_per_unit(backend)?;
        Ok((price.saturating_mul(U256::from(units)), units))
    }

    /// Compute poster data cost for gas estimation (with padding).
    pub fn poster_data_cost_for_estimation<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        tx_bytes: &[u8],
        brotli_compression_level: u64,
    ) -> Result<(U256, u64), L1PricingError> {
        let raw_units = self.get_poster_units_without_cache(tx_bytes, brotli_compression_level);
        let padded = (raw_units.saturating_add(ESTIMATION_PADDING_UNITS))
            .saturating_mul(ONE_IN_BIPS + ESTIMATION_PADDING_BASIS_POINTS)
            / ONE_IN_BIPS;
        let price = self.price_per_unit(backend)?;
        Ok((price.saturating_mul(U256::from(padded)), padded))
    }

    /// Compute the L1 calldata units for a transaction.
    pub fn get_poster_units_without_cache(
        &self,
        tx_bytes: &[u8],
        brotli_compression_level: u64,
    ) -> u64 {
        let l1_bytes = byte_count_after_brotli_level(tx_bytes, brotli_compression_level);
        TX_DATA_NON_ZERO_GAS_EIP2028.saturating_mul(l1_bytes)
    }
}

impl<D: revm::Database> L1PricingState<'_, D> {
    pub fn initialize<B: StorageBackend>(
        sto: &Storage<'_, D>,
        backend: &mut B,
        rewards_recipient: Address,
        initial_l1_base_fee: U256,
    ) -> Result<(), L1PricingError> {
        initialize_l1_pricing_state(sto, backend, rewards_recipient, initial_l1_base_fee)
    }

    pub fn get_poster_info<B: StorageBackend>(
        &self,
        backend: &mut B,
        poster: Address,
    ) -> Result<(U256, Address), L1PricingError> {
        let bpt = self.batch_poster_table();
        let state = bpt.open_poster(backend, poster, false)?;
        let due = state.funds_due(backend)?;
        let pay_to = state.pay_to(backend)?;
        Ok((due, pay_to))
    }

    /// Update pricing based on a batch poster spending report.
    pub fn update_for_batch_poster_spending<F, G, B>(
        &self,
        backend: &mut B,
        update_time: u64,
        current_time: u64,
        batch_poster: Address,
        wei_spent: U256,
        l1_basefee: U256,
        mut transfer_fn: F,
        mut balance_of: G,
    ) -> Result<(), L1PricingError>
    where
        F: FnMut(Address, Address, U256) -> Result<(), BalanceError>,
        G: FnMut(Address) -> U256,
        B: StorageBackend,
    {
        if self.arbos_version < 10 {
            return self.preversion10_update(
                backend,
                update_time,
                current_time,
                batch_poster,
                wei_spent,
                l1_basefee,
                &mut transfer_fn,
                &mut balance_of,
            );
        }

        let batch_posters = self.batch_poster_table();
        let poster_state = batch_posters.open_poster(backend, batch_poster, true)?;
        let funds_due_for_rewards = self.funds_due_for_rewards(backend)?;
        let mut l1_fees_available = self.l1_fees_available(backend)?;
        let units_allocated = self.allocate_units(backend, update_time, current_time)?;
        let wei_spent = self.cap_amortized_cost(backend, wei_spent, l1_basefee, units_allocated)?;

        let due_to_poster = poster_state.funds_due(backend)?;
        poster_state.set_funds_due(
            backend,
            due_to_poster.saturating_add(wei_spent),
            &batch_posters.total_funds_due,
        )?;
        let per_unit_reward = self.per_unit_reward(backend)?;
        let reward_amount = U256::from(units_allocated).saturating_mul(U256::from(per_unit_reward));
        let funds_due_for_rewards = funds_due_for_rewards.saturating_add(reward_amount);
        self.set_funds_due_for_rewards(backend, funds_due_for_rewards)?;

        let payment_for_rewards = reward_amount.min(l1_fees_available);
        self.set_funds_due_for_rewards(
            backend,
            funds_due_for_rewards.saturating_sub(payment_for_rewards),
        )?;
        let pay_rewards_to = self.pay_rewards_to(backend)?;
        l1_fees_available = self.pay_from_l1_fees_available(
            backend,
            pay_rewards_to,
            payment_for_rewards,
            &mut transfer_fn,
        )?;

        let balance_due = poster_state.funds_due(backend)?;
        let transfer_amount = balance_due.min(l1_fees_available);
        if transfer_amount > U256::ZERO {
            let addr_to_pay = poster_state.pay_to(backend)?;
            l1_fees_available = self.pay_from_l1_fees_available(
                backend,
                addr_to_pay,
                transfer_amount,
                &mut transfer_fn,
            )?;
            poster_state.set_funds_due(
                backend,
                balance_due - transfer_amount,
                &batch_posters.total_funds_due,
            )?;
        }

        self.set_last_update_time(backend, update_time)?;

        if units_allocated > 0 {
            self.adjust_price_per_unit(backend, l1_fees_available, units_allocated)?;
        }

        Ok(())
    }

    /// Go's TransferFromL1FeesAvailable, moves amount out of the pool and returns the remaining
    /// l1_fees_available
    fn pay_from_l1_fees_available<F, B>(
        &self,
        backend: &mut B,
        recipient: Address,
        amount: U256,
        transfer_fn: &mut F,
    ) -> Result<U256, L1PricingError>
    where
        F: FnMut(Address, Address, U256) -> Result<(), BalanceError>,
        B: StorageBackend,
    {
        transfer_fn(L1_PRICER_FUNDS_POOL_ADDRESS, recipient, amount)?;
        let updated = self
            .l1_fees_available(backend)?
            .checked_sub(amount)
            .ok_or(L1PricingError::InsufficientL1FeesAvailable)?;
        self.set_l1_fees_available(backend, updated)?;
        Ok(updated)
    }

    fn adjust_price_per_unit<B: StorageBackend>(
        &self,
        backend: &mut B,
        available_funds: U256,
        units_allocated: u64,
    ) -> Result<(), L1PricingError> {
        let batch_posters = self.batch_poster_table();
        let total_funds_due = batch_posters.total_funds_due(backend)?;
        let funds_due_for_rewards = self.funds_due_for_rewards(backend)?;

        let funds_needed = total_funds_due.saturating_add(funds_due_for_rewards);
        let (surplus_magnitude, surplus_positive) = if available_funds >= funds_needed {
            (available_funds - funds_needed, true)
        } else {
            (funds_needed - available_funds, false)
        };

        let inertia = self.inertia(backend)?;
        let equil_units = self.equilibration_units(backend)?;
        if inertia == 0 || equil_units.is_zero() {
            return Err(L1PricingError::DivisionByZero);
        }
        let inertia_units = equil_units / U256::from(inertia);
        let price = self.price_per_unit(backend)?;

        let alloc_plus_inert = inertia_units.saturating_add(U256::from(units_allocated));
        let (old_surplus_magnitude, old_surplus_negative) =
            self.last_surplus.get_signed(backend)?;

        let units_allocated_u256 = U256::from(units_allocated);

        let (desired_magnitude, desired_positive) =
            signed_div(surplus_magnitude, !surplus_positive, equil_units);

        let (difference_magnitude, difference_positive) = signed_sub(
            surplus_magnitude,
            surplus_positive,
            old_surplus_magnitude,
            !old_surplus_negative,
        );
        let (actual_magnitude, actual_positive) = signed_div(
            difference_magnitude,
            difference_positive,
            units_allocated_u256,
        );

        let (change_magnitude, change_positive) = signed_sub(
            desired_magnitude,
            desired_positive,
            actual_magnitude,
            actual_positive,
        );

        let change_times_units = change_magnitude.saturating_mul(units_allocated_u256);
        let (price_change, price_change_positive) =
            signed_div(change_times_units, change_positive, alloc_plus_inert);

        let new_price = if price_change_positive {
            price
                .checked_add(price_change)
                .ok_or(L1PricingError::PricePerUnitOverflow)?
        } else {
            price.saturating_sub(price_change)
        };

        self.set_last_surplus(backend, surplus_magnitude, !surplus_positive)?;
        self.set_price_per_unit(backend, new_price)?;
        Ok(())
    }

    /// Go's `_preversion10_UpdateForBatchPosterSpending`, which pays from the pool balance.
    #[allow(clippy::too_many_arguments)]
    fn preversion10_update<F, G, B>(
        &self,
        backend: &mut B,
        update_time: u64,
        current_time: u64,
        batch_poster: Address,
        wei_spent: U256,
        l1_basefee: U256,
        transfer_fn: &mut F,
        balance_of: &mut G,
    ) -> Result<(), L1PricingError>
    where
        F: FnMut(Address, Address, U256) -> Result<(), BalanceError>,
        G: FnMut(Address) -> U256,
        B: StorageBackend,
    {
        if self.arbos_version < 2 {
            return self.preversion2_update();
        }

        let batch_posters = self.batch_poster_table();
        let poster_state = batch_posters.open_poster(backend, batch_poster, true)?;
        let funds_due_for_rewards = self.funds_due_for_rewards(backend)?;
        let units_allocated = self.allocate_units(backend, update_time, current_time)?;
        let wei_spent = self.cap_amortized_cost(backend, wei_spent, l1_basefee, units_allocated)?;

        let due_to_poster = poster_state.funds_due(backend)?;
        poster_state.set_funds_due(
            backend,
            due_to_poster.saturating_add(wei_spent),
            &batch_posters.total_funds_due,
        )?;
        let per_unit_reward = self.per_unit_reward(backend)?;
        let reward_amount = U256::from(units_allocated).saturating_mul(U256::from(per_unit_reward));
        let funds_due_for_rewards = funds_due_for_rewards.saturating_add(reward_amount);
        self.set_funds_due_for_rewards(backend, funds_due_for_rewards)?;

        let payment_for_rewards = reward_amount.min(balance_of(L1_PRICER_FUNDS_POOL_ADDRESS));
        self.set_funds_due_for_rewards(
            backend,
            funds_due_for_rewards.saturating_sub(payment_for_rewards),
        )?;
        transfer_fn(
            L1_PRICER_FUNDS_POOL_ADDRESS,
            self.pay_rewards_to(backend)?,
            payment_for_rewards,
        )?;

        let funds_due = poster_state.funds_due(backend)?;
        let poster_payment = funds_due.min(balance_of(L1_PRICER_FUNDS_POOL_ADDRESS));
        if poster_payment > U256::ZERO {
            transfer_fn(
                L1_PRICER_FUNDS_POOL_ADDRESS,
                poster_state.pay_to(backend)?,
                poster_payment,
            )?;
            poster_state.set_funds_due(
                backend,
                funds_due - poster_payment,
                &batch_posters.total_funds_due,
            )?;
        }

        self.set_last_update_time(backend, update_time)?;
        if units_allocated > 0 {
            self.adjust_price_per_unit(
                backend,
                balance_of(L1_PRICER_FUNDS_POOL_ADDRESS),
                units_allocated,
            )?;
        }
        Ok(())
    }

    /// Go's `_preVersion2_UpdateForBatchPosterSpending` is not ported. Arbitrum One never ran it,
    /// only a from genesis replay of Arbitrum Nova, which launched on ArbOS 1, would need it.
    fn preversion2_update(&self) -> Result<(), L1PricingError> {
        Err(L1PricingError::UnsupportedArbosVersion(self.arbos_version))
    }

    fn allocate_units<B: StorageBackend>(
        &self,
        backend: &mut B,
        update_time: u64,
        current_time: u64,
    ) -> Result<u64, L1PricingError> {
        let mut last_update_time = self.last_update_time(backend)?;
        if last_update_time == 0 && update_time > 0 {
            last_update_time = update_time - 1;
        }
        if update_time > current_time || update_time < last_update_time {
            return Err(L1PricingError::InvalidUpdateTime);
        }
        let (numerator, denominator) = match current_time - last_update_time {
            0 => (1, 1),
            elapsed => (update_time - last_update_time, elapsed),
        };

        let units_since_update = self.units_since_update(backend)?;
        let units_allocated = units_since_update.saturating_mul(numerator) / denominator;
        self.set_units_since_update(backend, units_since_update - units_allocated)?;
        Ok(units_allocated)
    }

    fn cap_amortized_cost<B: StorageBackend>(
        &self,
        backend: &mut B,
        wei_spent: U256,
        l1_basefee: U256,
        units_allocated: u64,
    ) -> Result<U256, L1PricingError> {
        if self.arbos_version < 3 {
            return Ok(wei_spent);
        }
        let cap_bips = self.amortized_cost_cap_bips(backend)?.min(i64::MAX as u64);
        if cap_bips == 0 {
            return Ok(wei_spent);
        }
        let cap = l1_basefee
            .saturating_mul(U256::from(units_allocated))
            .saturating_mul(U256::from(cap_bips))
            / U256::from(10_000u64);
        Ok(wei_spent.min(cap))
    }
}

/// Euclidean division (remainder is always non-negative).
///
/// For a negative dividend with a positive divisor, this rounds toward negative
/// infinity rather than toward zero: -7 / 2 = -4 (not -3), -3 / 10 = -1 (not 0).
fn signed_div(mag: U256, positive: bool, divisor: U256) -> (U256, bool) {
    if divisor.is_zero() {
        return (U256::ZERO, true);
    }

    if positive {
        // Positive / positive: truncation and Euclidean are the same.
        return (mag / divisor, true);
    }

    // Negative dividend: Euclidean division (matching Go's big.Int.Div).
    // Go's big.Int.Div rounds toward negative infinity with non-negative remainder.
    // -7 / 2 = -4 (since -7 = 2*(-4) + 1, remainder 1 >= 0)
    let quotient = mag / divisor;
    let remainder = mag % divisor;
    if remainder.is_zero() {
        if quotient.is_zero() {
            (U256::ZERO, true) // -0 = +0
        } else {
            (quotient, false)
        }
    } else {
        // Non-zero remainder: round toward negative infinity.
        (quotient + U256::from(1), false)
    }
}

/// Signed subtraction: (a_mag, a_pos) - (b_mag, b_pos)
fn signed_sub(a_mag: U256, a_pos: bool, b_mag: U256, b_pos: bool) -> (U256, bool) {
    // a - b = a + (-b)
    let (neg_b_mag, neg_b_pos) = (b_mag, !b_pos);
    signed_add(a_mag, a_pos, neg_b_mag, neg_b_pos)
}

/// Signed addition: (a_mag, a_pos) + (b_mag, b_pos)
fn signed_add(a_mag: U256, a_pos: bool, b_mag: U256, b_pos: bool) -> (U256, bool) {
    if a_pos == b_pos {
        (a_mag.saturating_add(b_mag), a_pos)
    } else if a_mag >= b_mag {
        (a_mag.saturating_sub(b_mag), a_pos)
    } else {
        (b_mag.saturating_sub(a_mag), b_pos)
    }
}

/// Compute poster cost and calldata units from pre-loaded pricing parameters.
///
/// This is the standalone version used by the block executor which has already
/// extracted L1 pricing state values into the execution context.
pub fn compute_poster_cost_standalone(
    tx_bytes: &[u8],
    poster: Address,
    price_per_unit: U256,
    brotli_compression_level: u64,
) -> (U256, u64) {
    if poster != BATCH_POSTER_ADDRESS {
        return (U256::ZERO, 0);
    }
    let units = poster_units_from_bytes(tx_bytes, brotli_compression_level);
    (price_per_unit.saturating_mul(U256::from(units)), units)
}

/// Compute calldata units from tx bytes using brotli compression.
pub fn poster_units_from_bytes(tx_bytes: &[u8], brotli_compression_level: u64) -> u64 {
    let l1_bytes = byte_count_after_brotli_level(tx_bytes, brotli_compression_level);
    TX_DATA_NON_ZERO_GAS_EIP2028.saturating_mul(l1_bytes)
}

/// Brotli window size matching the reference C implementation.
const BROTLI_DEFAULT_WINDOW_SIZE: u32 = 22;

/// Computes the brotli-compressed size at a given compression level.
///
/// Compresses with the vendored C brotli (quality clamped to 11, window 22,
/// no dictionary) via the brotli wrapper, falling back to the
/// uncompressed length if the encoder fails.
pub fn byte_count_after_brotli_level(data: &[u8], level: u64) -> u64 {
    brotli::compress(
        data,
        level.min(11) as u32,
        BROTLI_DEFAULT_WINDOW_SIZE,
        brotli::Dictionary::Empty,
    )
    .map(|compressed| compressed.len() as u64)
    .unwrap_or(data.len() as u64)
}

#[cfg(test)]
mod tests {
    use alloy_primitives::{B256, address, utils::Unit};
    use arb_storage::ARBOS_STATE_ADDRESS;
    use revm::{
        database::{EmptyDB, PlainAccount, State, states::account_status::AccountStatus},
        state::AccountInfo,
    };

    use super::*;

    /// An in memory state holding the ArbOS account, so its storage writes have somewhere to land.
    fn state_with_arbos_account() -> State<EmptyDB> {
        let mut state = State::builder().build();
        state
            .load_cache_account(ARBOS_STATE_ADDRESS)
            .expect("load the ArbOS account");
        let cached = state
            .cache
            .accounts
            .get_mut(&ARBOS_STATE_ADDRESS)
            .expect("cached ArbOS account");
        cached.account = Some(PlainAccount {
            info: AccountInfo {
                nonce: 1,
                ..Default::default()
            },
            storage: Default::default(),
        });
        cached.status = AccountStatus::InMemoryChange;
        state
    }

    #[test]
    fn pre_arbos_10_batch_posting_report_pays_the_poster_from_the_pool() {
        let mut state = state_with_arbos_account();
        let mut root = Storage::new(&mut state, B256::ZERO);
        let storage = root.open_sub_storage(&[0]);
        let backend = &mut root;

        let initial_price = U256::from(50u64) * Unit::GWEI.wei();
        let rewards_to = address!("00000000000000000000000000000000000000aa");
        L1PricingState::<EmptyDB>::initialize(&storage, backend, rewards_to, initial_price)
            .unwrap();
        let pricing = open_l1_pricing_state(storage, 6);
        assert_eq!(pricing.arbos_version, 6);

        let poster = BATCH_POSTER_ADDRESS;
        let pay_to = pricing
            .batch_poster_table()
            .open_poster(backend, poster, false)
            .unwrap()
            .pay_to(backend)
            .unwrap();
        pricing.set_units_since_update(backend, 1_000).unwrap();

        let pool_balance = U256::from(3_000_000u64);
        let wei_spent = U256::from(7_000_000u64);
        let mut transfers = Vec::new();
        pricing
            .update_for_batch_poster_spending(
                backend,
                100,
                110,
                poster,
                wei_spent,
                U256::from(10u64),
                |from, to, amount| {
                    transfers.push((from, to, amount));
                    Ok(())
                },
                |account| {
                    assert_eq!(account, L1_PRICER_FUNDS_POOL_ADDRESS);
                    pool_balance
                },
            )
            .expect("pre-v10 update");

        // 1/11 of the 1000 pending units are allocated, so 90 units at 10 wei each.
        assert_eq!(
            transfers[0],
            (L1_PRICER_FUNDS_POOL_ADDRESS, rewards_to, U256::from(900u64))
        );
        assert_eq!(
            transfers[1],
            (L1_PRICER_FUNDS_POOL_ADDRESS, pay_to, pool_balance)
        );
        assert_eq!(transfers.len(), 2);
        let funds_due = pricing
            .batch_poster_table()
            .open_poster(backend, poster, false)
            .unwrap()
            .funds_due(backend)
            .unwrap();
        assert_eq!(
            funds_due,
            wei_spent - pool_balance,
            "unpaid remainder stays due"
        );
        assert_eq!(pricing.last_update_time(backend).unwrap(), 100);
        assert_eq!(pricing.units_since_update(backend).unwrap(), 910);
        // The 1,000,000 shortfall is stored as a magnitude before ArbOS 7.
        assert_eq!(
            pricing.last_surplus(backend).unwrap(),
            (U256::from(1_000_000u64), false),
            "pre-v7 surplus keeps the magnitude only"
        );
        assert_eq!(pricing.price_per_unit(backend).unwrap(), initial_price);
        assert_eq!(
            pricing.l1_fees_available(backend).unwrap(),
            U256::ZERO,
            "the ArbOS 10 slot must stay untouched before ArbOS 10"
        );
    }

    #[test]
    fn arbos_versions_before_2_are_rejected() {
        let mut state = state_with_arbos_account();
        let mut root = Storage::new(&mut state, B256::ZERO);
        let storage = root.open_sub_storage(&[0]);
        let backend = &mut root;
        L1PricingState::<EmptyDB>::initialize(&storage, backend, Address::ZERO, U256::from(1u64))
            .unwrap();
        let pricing = open_l1_pricing_state(storage, 1);

        let error = pricing
            .update_for_batch_poster_spending(
                backend,
                1,
                2,
                BATCH_POSTER_ADDRESS,
                U256::ZERO,
                U256::ZERO,
                |_, _, _| Ok(()),
                |_| U256::ZERO,
            )
            .expect_err("ArbOS 1 has no ported update");

        assert!(
            matches!(error, L1PricingError::UnsupportedArbosVersion(1)),
            "{error}"
        );
    }
}
