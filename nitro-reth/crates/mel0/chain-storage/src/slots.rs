// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The Bridge's storage layout, and the slot arithmetic to address it.

use alloy_primitives::{B256, U256, keccak256};

/// Storage slot holding the length of `AbsBridge.delayedInboxAccs`.
///
/// This and the slots below are the compiled contract layout (confirmed with
/// `forge inspect`), and are identical on ERC20 chains. They must be kept in
/// sync with the contracts: once a module root ships they are consensus.
pub const BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT: u64 = 6;
/// Storage slot holding the length of `AbsBridge.sequencerInboxAccs`.
pub const BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT: u64 = 7;
/// Storage slot holding `AbsBridge.rollup`.
pub const BRIDGE_ROLLUP_ADDR_SLOT: u64 = 8;

/// The 32-byte storage key of a top-level slot.
pub fn slot_key(slot: u64) -> B256 {
    B256::from(U256::from(slot).to_be_bytes::<32>())
}

/// The storage slot of `array[index]`, for a dynamic array whose length lives
/// at `array_slot`: `keccak256(pad32(array_slot)) + index`.
///
/// This yields the *slot*. Its trie path is `keccak256(slot)` on top of that —
/// two distinct keccaks. Confusing them silently reads the array's length
/// instead of its first element, because `array_element_slot(n, 0)` is
/// numerically the trie path of slot `n`. Hashing a slot to a path happens
/// only where proofs are verified, never here.
pub fn array_element_slot(array_slot: u64, index: u64) -> B256 {
    let base = U256::from_be_bytes(keccak256(slot_key(array_slot)).0);
    // Wrapping matches EVM slot arithmetic (and `U256` addition panics on
    // overflow in debug builds).
    B256::from(base.wrapping_add(U256::from(index)).to_be_bytes::<32>())
}

/// The low 64 bits of a slot value, for slots holding a counter.
///
/// Truncates like Go's `big.Int.Uint64`; counters that large are unreachable.
pub fn slot_value_to_u64(value: B256) -> u64 {
    u64::from_be_bytes(
        value[24..]
            .try_into()
            .expect("32 bytes has 8 trailing bytes"),
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn slot_key_is_the_big_endian_slot_number() {
        let mut expected = [0u8; 32];
        expected[31] = 7;
        assert_eq!(slot_key(7), B256::from(expected));
    }

    #[test]
    fn array_element_slot_walks_up_from_the_hashed_array_slot() {
        let base = keccak256(slot_key(7));
        assert_eq!(array_element_slot(7, 0), base);

        let mut expected = U256::from_be_bytes(base.0);
        expected += U256::from(3);
        assert_eq!(
            array_element_slot(7, 3),
            B256::from(expected.to_be_bytes::<32>())
        );
    }

    #[test]
    fn each_array_addresses_a_distinct_region() {
        assert_ne!(
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 0),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0)
        );
    }

    #[test]
    fn slot_value_reads_the_low_eight_bytes() {
        assert_eq!(slot_value_to_u64(B256::ZERO), 0);
        assert_eq!(
            slot_value_to_u64(B256::from(U256::from(u64::MAX).to_be_bytes::<32>())),
            u64::MAX
        );
        assert_eq!(
            slot_value_to_u64(B256::from(U256::from(1234u64).to_be_bytes::<32>())),
            1234
        );
    }
}
