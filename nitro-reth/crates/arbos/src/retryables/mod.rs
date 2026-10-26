// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{Address, B256, U256, keccak256};
use arb_storage::{
    ARBOS_STATE_ADDRESS, Detached, Queue, Storage, StorageBackedAddress, StorageBackedAddressOrNil,
    StorageBackedBigUint, StorageBackedBytes, StorageBackedUint64, StorageBackend,
    SystemStateBackend, initialize_queue, layout::RETRYABLES_SUBSPACE, open_queue,
};
use revm::Database;

use crate::util::BalanceError;

mod error;
pub use error::RetryableError;

pub const RETRYABLE_LIFETIME_SECONDS: u64 = 7 * 24 * 60 * 60; // one week
pub const RETRYABLE_REAP_PRICE: u64 = 58000;

const WINDOWS_LEFT_SLOAD_GAS: u64 = 800;

pub const TIMEOUT_QUEUE_KEY: &[u8] = &[0];
pub const CALLDATA_KEY: &[u8] = &[1];

// Storage offsets for Retryable fields.
pub const NUM_TRIES_OFFSET: u64 = 0;
pub const FROM_OFFSET: u64 = 1;
pub const TO_OFFSET: u64 = 2;
pub const CALLVALUE_OFFSET: u64 = 3;
pub const BENEFICIARY_OFFSET: u64 = 4;
pub const TIMEOUT_OFFSET: u64 = 5;
pub const TIMEOUT_WINDOWS_LEFT_OFFSET: u64 = 6;

/// Manages the collection of retryable tickets.
pub struct RetryableState<'a, D> {
    retryables: Storage<'a, D>,
    pub timeout_queue: Queue,
    pub arbos_version: u64,
}

/// Outcome of a metered retryable lookup that may miss.
pub enum LookupOutcome<T> {
    Found(T),
    NoTicket,
}

/// A metered lookup result: its outcome plus the extra storage-read gas the
/// open consumed consulting the lifetime-window slot past the raw timeout.
pub struct RetryableLookup<T> {
    pub outcome: LookupOutcome<T>,
    pub extra_gas: u64,
}

/// Outcome of a metered `cancel`: cleared (with the calldata size that was
/// cleared), a miss, or an unauthorised caller.
pub enum CancelOutcome {
    Cleared {
        calldata_size: u64,
        beneficiary: Address,
    },
    NoTicket,
    NotBeneficiary,
}

/// A metered `cancel` result: its outcome plus the extra storage-read gas.
pub struct CancelLookup {
    pub outcome: CancelOutcome,
    pub extra_gas: u64,
}

/// A single retryable ticket.
pub struct Retryable<'a, D> {
    pub id: B256,
    backing_storage: Storage<'a, D>,
    num_tries: StorageBackedUint64,
    from: StorageBackedAddress,
    to: StorageBackedAddressOrNil,
    callvalue: StorageBackedBigUint,
    beneficiary: StorageBackedAddress,
    calldata: StorageBackedBytes,
    timeout: StorageBackedUint64,
    timeout_windows_left: StorageBackedUint64,
}

pub fn initialize_retryable_state<D: Database>(sto: &Storage<'_, D>) -> Result<(), RetryableError> {
    Ok(initialize_queue(&sto.open_sub_storage(TIMEOUT_QUEUE_KEY))?)
}

pub fn open_retryable_state<D>(sto: Storage<'_, D>, arbos_version: u64) -> RetryableState<'_, D> {
    let queue_sto = sto.open_sub_storage(TIMEOUT_QUEUE_KEY);
    RetryableState {
        timeout_queue: open_queue(queue_sto),
        retryables: sto,
        arbos_version,
    }
}

impl RetryableState<'static, Detached> {
    pub fn detached(arbos_version: u64) -> Self {
        let root = Storage::detached(ARBOS_STATE_ADDRESS, B256::ZERO);
        Self::open(root.open_sub_storage(RETRYABLES_SUBSPACE), arbos_version)
    }
}

impl<'a, D> RetryableState<'a, D> {
    pub fn open(sto: Storage<'a, D>, arbos_version: u64) -> Self {
        open_retryable_state(sto, arbos_version)
    }

    /// Creates a new retryable ticket. The id must be unique.
    pub fn create_retryable<B: StorageBackend>(
        &self,
        backend: &mut B,
        id: B256,
        timeout: u64,
        from: Address,
        to: Option<Address>,
        callvalue: U256,
        beneficiary: Address,
        calldata: &[u8],
    ) -> Result<Retryable<'a, D>, RetryableError> {
        let ret = self.internal_open(id);
        ret.num_tries.set(backend, 0)?;
        ret.from.set(backend, from)?;
        ret.to.set(backend, to)?;
        ret.callvalue.set(backend, callvalue)?;
        ret.beneficiary.set(backend, beneficiary)?;
        ret.calldata.set(backend, calldata)?;
        ret.timeout.set(backend, timeout)?;
        ret.timeout_windows_left.set(backend, 0)?;
        self.timeout_queue.put(backend, id)?;
        Ok(ret)
    }

    /// Opens an existing retryable if it is still live.
    ///
    /// Past the raw timeout at ArbOS v60+, a kept-alive ticket survives while
    /// its windowed timeout has not yet elapsed.
    pub fn open_retryable<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        id: B256,
        current_timestamp: u64,
    ) -> Result<Option<Retryable<'a, D>>, RetryableError> {
        let (retryable, _extra_gas) =
            self.open_retryable_metered(backend, id, current_timestamp)?;
        Ok(retryable)
    }

    /// Like [`open_retryable`], additionally returning the extra storage-read
    /// gas the open consumed consulting the lifetime-window slot past the raw
    /// timeout. Callers that meter storage access by hand fold this in.
    pub fn open_retryable_metered<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        id: B256,
        current_timestamp: u64,
    ) -> Result<(Option<Retryable<'a, D>>, u64), RetryableError> {
        let sto = self.retryables.open_sub_storage(id.as_slice());
        let base_key = sto.base_key();
        let timeout = StorageBackedUint64::new(base_key, TIMEOUT_OFFSET).get(backend)?;
        if timeout == 0 {
            return Ok((None, 0));
        }
        let mut extra_gas = 0;
        if timeout < current_timestamp {
            let mut effective_timeout = timeout;
            if self.arbos_version >= arb_chainspec::arbos_version::ARBOS_VERSION_60 {
                let windows_left =
                    StorageBackedUint64::new(base_key, TIMEOUT_WINDOWS_LEFT_OFFSET).get(backend)?;
                extra_gas = WINDOWS_LEFT_SLOAD_GAS;
                effective_timeout =
                    timeout.saturating_add(windows_left.saturating_mul(RETRYABLE_LIFETIME_SECONDS));
            }
            if effective_timeout < current_timestamp {
                return Ok((None, extra_gas));
            }
        }
        Ok((Some(self.internal_open(id)), extra_gas))
    }

    /// Gets the size in bytes a retryable occupies in storage.
    pub fn retryable_size_bytes<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        id: B256,
        current_time: u64,
    ) -> Result<u64, RetryableError> {
        let retryable = self.open_retryable(backend, id, current_time)?;
        match retryable {
            None => Ok(0),
            Some(ret) => {
                let size = ret.calldata_size(backend)?;
                let calldata_slots = 32 + 32 * words_for_bytes(size);
                Ok(6 * 32 + calldata_slots)
            }
        }
    }

    /// Deletes a retryable and returns whether it existed.
    /// Moves the escrow's entire balance to the beneficiary via the provided closures.
    pub fn delete_retryable<F, G, B>(
        &self,
        backend: &mut B,
        id: B256,
        mut transfer_fn: F,
        mut balance_of: G,
    ) -> Result<bool, RetryableError>
    where
        F: FnMut(Address, Address, U256) -> Result<(), BalanceError>,
        G: FnMut(Address) -> U256,
        B: StorageBackend,
    {
        let ret = self.internal_open(id);
        let timeout = ret.timeout.get(backend)?;
        if timeout == 0 {
            return Ok(false);
        }

        let beneficiary_address = ret.beneficiary.get(backend)?;
        let escrow_address = retryable_escrow_address(id);
        let amount = balance_of(escrow_address);
        transfer_fn(escrow_address, beneficiary_address, amount)?;

        clear_ticket_fields(backend, &ret)?;
        Ok(true)
    }

    /// Reads the effective timeout of an open retryable.
    ///
    /// Returns `NoTicketWithId` if the ticket does not exist or has expired.
    pub fn get_timeout<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        ticket_id: B256,
        current_timestamp: u64,
    ) -> Result<RetryableLookup<u64>, RetryableError> {
        let (opened, extra_gas) =
            self.open_retryable_metered(backend, ticket_id, current_timestamp)?;
        let outcome = match opened {
            Some(ret) => LookupOutcome::Found(ret.calculate_timeout(backend)?),
            None => LookupOutcome::NoTicket,
        };
        Ok(RetryableLookup { outcome, extra_gas })
    }

    /// Reads the beneficiary of an open retryable.
    ///
    /// Returns `NoTicketWithId` if the ticket does not exist or has expired.
    pub fn get_beneficiary<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        ticket_id: B256,
        current_timestamp: u64,
    ) -> Result<RetryableLookup<Address>, RetryableError> {
        let (opened, extra_gas) =
            self.open_retryable_metered(backend, ticket_id, current_timestamp)?;
        let outcome = match opened {
            Some(ret) => LookupOutcome::Found(ret.beneficiary(backend)?),
            None => LookupOutcome::NoTicket,
        };
        Ok(RetryableLookup { outcome, extra_gas })
    }

    /// Returns the calldata size of an open retryable, or zero if it has
    /// expired. The lookup never fails the way `get_timeout` does so the
    /// precompile can use it to size its gas reservation regardless of
    /// liveness.
    pub fn calldata_size_for<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        ticket_id: B256,
        current_timestamp: u64,
    ) -> Result<(u64, u64), RetryableError> {
        let (opened, extra_gas) =
            self.open_retryable_metered(backend, ticket_id, current_timestamp)?;
        let size = match opened {
            Some(ret) => ret.calldata_size(backend)?,
            None => 0,
        };
        Ok((size, extra_gas))
    }

    /// Increments `num_tries` on an open retryable and returns the *previous*
    /// value (i.e. the nonce used by the retry transaction).
    ///
    /// Returns `NoTicketWithId` if the ticket is missing or expired.
    pub fn increment_num_tries_for<B: StorageBackend>(
        &self,
        backend: &mut B,
        ticket_id: B256,
        current_timestamp: u64,
    ) -> Result<RetryableLookup<u64>, RetryableError> {
        let (opened, extra_gas) =
            self.open_retryable_metered(backend, ticket_id, current_timestamp)?;
        let outcome = match opened {
            Some(ret) => LookupOutcome::Found(ret.increment_num_tries(backend)? - 1),
            None => LookupOutcome::NoTicket,
        };
        Ok(RetryableLookup { outcome, extra_gas })
    }

    /// Extends the lifetime of a retryable ticket.
    pub fn keepalive<B: StorageBackend>(
        &self,
        backend: &mut B,
        ticket_id: B256,
        current_timestamp: u64,
        limit_before_add: u64,
        _time_to_add: u64,
    ) -> Result<RetryableLookup<u64>, RetryableError> {
        let (opened, extra_gas) =
            self.open_retryable_metered(backend, ticket_id, current_timestamp)?;
        let retryable = match opened {
            Some(ret) => ret,
            None => {
                return Ok(RetryableLookup {
                    outcome: LookupOutcome::NoTicket,
                    extra_gas,
                });
            }
        };
        let timeout = retryable.calculate_timeout(backend)?;
        if timeout > limit_before_add {
            return Err(RetryableError::TimeoutTooFarFuture);
        }
        self.timeout_queue.put(backend, retryable.id)?;
        retryable.increment_timeout_windows(backend)?;
        Ok(RetryableLookup {
            outcome: LookupOutcome::Found(timeout + RETRYABLE_LIFETIME_SECONDS),
            extra_gas,
        })
    }

    /// Verifies `caller` is the beneficiary of an open retryable and clears
    /// the ticket's storage. Returns the calldata size that was cleared so
    /// the precompile can derive its gas reservation.
    ///
    /// Returns `NoTicketWithId` for missing/expired tickets and
    /// `NotBeneficiary` when the caller is unauthorised.
    pub fn cancel<B: StorageBackend>(
        &self,
        backend: &mut B,
        ticket_id: B256,
        caller: Address,
        current_timestamp: u64,
    ) -> Result<CancelLookup, RetryableError> {
        let (opened, extra_gas) =
            self.open_retryable_metered(backend, ticket_id, current_timestamp)?;
        let retryable = match opened {
            Some(ret) => ret,
            None => {
                return Ok(CancelLookup {
                    outcome: CancelOutcome::NoTicket,
                    extra_gas,
                });
            }
        };
        let beneficiary = retryable.beneficiary(backend)?;
        if caller != beneficiary {
            return Ok(CancelLookup {
                outcome: CancelOutcome::NotBeneficiary,
                extra_gas,
            });
        }
        let calldata_size = retryable.calldata_size(backend)?;
        clear_ticket_fields(backend, &retryable)?;
        Ok(CancelLookup {
            outcome: CancelOutcome::Cleared {
                calldata_size,
                beneficiary,
            },
            extra_gas,
        })
    }

    /// Tries to reap one expired retryable from the timeout queue.
    pub fn try_to_reap_one_retryable<F, G, B>(
        &self,
        backend: &mut B,
        current_timestamp: u64,
        mut transfer_fn: F,
        mut balance_of: G,
    ) -> Result<(), RetryableError>
    where
        F: FnMut(Address, Address, U256) -> Result<(), BalanceError>,
        G: FnMut(Address) -> U256,
        B: StorageBackend,
    {
        let id = self.timeout_queue.peek(backend)?;
        let id = match id {
            None => return Ok(()),
            Some(id) => id,
        };

        let ret_storage = self.retryables.open_sub_storage(id.as_slice());
        let timeout_storage = StorageBackedUint64::new(ret_storage.base_key(), TIMEOUT_OFFSET);
        let timeout = timeout_storage.get(backend)?;

        if timeout == 0 {
            self.timeout_queue.get(backend)?;
            return Ok(());
        }

        let windows_left_storage =
            StorageBackedUint64::new(ret_storage.base_key(), TIMEOUT_WINDOWS_LEFT_OFFSET);
        let windows_left = windows_left_storage.get(backend)?;

        if timeout >= current_timestamp {
            return Ok(());
        }

        self.timeout_queue.get(backend)?;

        if windows_left == 0 {
            self.delete_retryable(backend, id, &mut transfer_fn, &mut balance_of)?;
            return Ok(());
        }

        timeout_storage.set(backend, timeout + RETRYABLE_LIFETIME_SECONDS)?;
        windows_left_storage.set(backend, windows_left - 1)?;
        Ok(())
    }

    /// Total number of pending retryables in the timeout queue.
    pub fn queue_size<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, RetryableError> {
        Ok(self.timeout_queue.size(backend)?)
    }

    /// Walk the timeout queue and yield `(ticket_id, timeout_seconds)`
    /// for each non-expired retryable.
    pub fn snapshot_queue<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        current_time: u64,
        max_entries: usize,
    ) -> Result<Vec<(B256, u64)>, RetryableError> {
        let ids: Vec<B256> = {
            let mut collected = Vec::new();
            self.timeout_queue
                .for_each(backend, |id| -> Result<(), RetryableError> {
                    collected.push(id);
                    Ok(())
                })?;
            collected
        };
        let mut out = Vec::new();
        for id in ids {
            if out.len() >= max_entries {
                break;
            }
            if let Some(retryable) = self.open_retryable(backend, id, current_time)? {
                let timeout = retryable.calculate_timeout(backend)?;
                out.push((id, timeout));
            }
        }
        Ok(out)
    }

    fn internal_open(&self, id: B256) -> Retryable<'a, D> {
        let sto = self.retryables.open_sub_storage(id.as_slice());
        let base_key = sto.base_key();
        let calldata_key = sto.open_sub_storage(CALLDATA_KEY).base_key();
        Retryable {
            id,
            num_tries: StorageBackedUint64::new(base_key, NUM_TRIES_OFFSET),
            from: StorageBackedAddress::new(base_key, FROM_OFFSET),
            to: StorageBackedAddressOrNil::new(base_key, TO_OFFSET),
            callvalue: StorageBackedBigUint::new(base_key, CALLVALUE_OFFSET),
            beneficiary: StorageBackedAddress::new(base_key, BENEFICIARY_OFFSET),
            calldata: StorageBackedBytes::new(calldata_key),
            timeout: StorageBackedUint64::new(base_key, TIMEOUT_OFFSET),
            timeout_windows_left: StorageBackedUint64::new(base_key, TIMEOUT_WINDOWS_LEFT_OFFSET),
            backing_storage: sto,
        }
    }
}

impl<D: Database> RetryableState<'_, D> {
    pub fn initialize(sto: &Storage<'_, D>) -> Result<(), RetryableError> {
        initialize_retryable_state(sto)
    }
}

fn clear_ticket_fields<D, B: StorageBackend>(
    backend: &mut B,
    ret: &Retryable<'_, D>,
) -> Result<(), RetryableError> {
    use arb_storage::ARBOS_STATE_ADDRESS;
    let base_key = ret.backing_storage.base_key();
    let key_slice: &[u8] = if base_key == B256::ZERO {
        &[]
    } else {
        base_key.as_slice()
    };
    for offset in [
        NUM_TRIES_OFFSET,
        FROM_OFFSET,
        TO_OFFSET,
        CALLVALUE_OFFSET,
        BENEFICIARY_OFFSET,
        TIMEOUT_OFFSET,
        TIMEOUT_WINDOWS_LEFT_OFFSET,
    ] {
        let slot = arb_storage::storage_key_map(key_slice, offset);
        backend
            .sstore(ARBOS_STATE_ADDRESS, slot, U256::ZERO)
            .map_err(Into::into)?;
    }
    ret.calldata.clear(backend)?;
    Ok(())
}

impl<D> Retryable<'_, D> {
    pub fn num_tries<B: SystemStateBackend>(&self, backend: &mut B) -> Result<u64, RetryableError> {
        Ok(self.num_tries.get(backend)?)
    }

    pub fn increment_num_tries<B: StorageBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, RetryableError> {
        let current = self.num_tries.get(backend)?;
        let new_val = current + 1;
        self.num_tries.set(backend, new_val)?;
        Ok(new_val)
    }

    pub fn beneficiary<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<Address, RetryableError> {
        Ok(self.beneficiary.get(backend)?)
    }

    pub fn calculate_timeout<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, RetryableError> {
        let timeout = self.timeout.get(backend)?;
        let windows = self.timeout_windows_left.get(backend)?;
        Ok(timeout + windows * RETRYABLE_LIFETIME_SECONDS)
    }

    pub fn set_timeout<B: StorageBackend>(
        &self,
        backend: &mut B,
        val: u64,
    ) -> Result<(), RetryableError> {
        Ok(self.timeout.set(backend, val)?)
    }

    pub fn timeout_windows_left<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, RetryableError> {
        Ok(self.timeout_windows_left.get(backend)?)
    }

    fn increment_timeout_windows<B: StorageBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, RetryableError> {
        let current = self.timeout_windows_left.get(backend)?;
        let new_val = current + 1;
        self.timeout_windows_left.set(backend, new_val)?;
        Ok(new_val)
    }

    pub fn from<B: SystemStateBackend>(&self, backend: &mut B) -> Result<Address, RetryableError> {
        Ok(self.from.get(backend)?)
    }

    pub fn to<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<Option<Address>, RetryableError> {
        Ok(self.to.get(backend)?)
    }

    pub fn callvalue<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<U256, RetryableError> {
        Ok(self.callvalue.get(backend)?)
    }

    pub fn calldata<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<Vec<u8>, RetryableError> {
        Ok(self.calldata.get(backend)?)
    }

    pub fn calldata_size<B: SystemStateBackend>(
        &self,
        backend: &mut B,
    ) -> Result<u64, RetryableError> {
        Ok(self.calldata.size(backend)?)
    }

    /// Constructs a retry transaction from this retryable's stored fields
    /// combined with the provided runtime parameters.
    pub fn make_tx<B: SystemStateBackend>(
        &self,
        backend: &mut B,
        chain_id: U256,
        nonce: u64,
        gas_fee_cap: U256,
        gas: u64,
        ticket_id: B256,
        refund_to: Address,
        max_refund: U256,
        submission_fee_refund: U256,
    ) -> Result<arb_alloy_consensus::tx::ArbRetryTx, RetryableError> {
        Ok(arb_alloy_consensus::tx::ArbRetryTx {
            chain_id,
            nonce,
            from: self.from(backend)?,
            gas_fee_cap,
            gas,
            to: self.to(backend)?,
            value: self.callvalue(backend)?,
            data: self.calldata(backend)?.into(),
            ticket_id,
            refund_to,
            max_refund,
            submission_fee_refund,
        })
    }
}

/// Computes the escrow address for a retryable ticket.
pub fn retryable_escrow_address(ticket_id: B256) -> Address {
    let mut data = Vec::with_capacity(16 + 32);
    data.extend_from_slice(b"retryable escrow");
    data.extend_from_slice(ticket_id.as_slice());
    let hash = keccak256(&data);
    Address::from_slice(&hash[12..])
}

/// Submission fee for a retryable ticket: `(1400 + 6 * len) * l1_base_fee`,
/// computed with big-integer arithmetic to prevent overflow.
pub fn retryable_submission_fee(calldata_length: usize, l1_base_fee: U256) -> U256 {
    let factor = U256::from(1400u64)
        .saturating_add(U256::from(6u64).saturating_mul(U256::from(calldata_length as u128)));
    l1_base_fee.saturating_mul(factor)
}

/// Rounds up byte count to number of 32-byte words.
fn words_for_bytes(bytes: u64) -> u64 {
    bytes.div_ceil(32)
}
