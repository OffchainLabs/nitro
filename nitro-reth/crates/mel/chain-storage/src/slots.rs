// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The Bridge's and MEL config's storage layouts, and the slot arithmetic to
//! address them.

use alloy_primitives::{B256, U256, keccak256};

// The compiled `AbsBridge` layout (`forge inspect`), identical on ERC20
// chains. Consensus once a module root ships; keep in sync with the contracts.

/// `delayedInboxAccs`: its length, and the base its elements hash from.
pub const BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT: u64 = 6;
/// `sequencerInboxAccs`: its length, and the base its elements hash from.
pub const BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT: u64 = 7;
/// `rollup`.
pub const BRIDGE_ROLLUP_ADDR_SLOT: u64 = 8;

/// The MEL config contract's slot holding the Bridge address.
///
/// Placeholder until BLK-433 settles whether the config address names a
/// dedicated `MELConfig` contract or the Rollup: slot 0 is where a dedicated
/// contract's lone `address bridge` field lands. Consensus once a module root
/// ships; keep in sync with the contracts.
pub const MEL_CONFIG_BRIDGE_SLOT: u64 = 0;

/// The 32-byte storage key of a top-level slot.
pub fn slot(slot: u64) -> B256 {
    B256::from(U256::from(slot))
}

/// The slot of `array[index]`: `keccak256(pad32(array_slot)) + index`.
///
/// A *slot*; its trie path is one more keccak. Confusing the two reads the
/// array's length in place of element 0.
pub fn array_element_slot(array_slot: u64, index: u64) -> B256 {
    let base = U256::from_be_bytes(keccak256(slot(array_slot)).0);
    // Wrapping matches EVM slot arithmetic.
    B256::from(base.wrapping_add(U256::from(index)))
}

/// The low 64 bits of a counter slot; truncates like Go's `big.Int.Uint64`.
pub fn slot_to_u64(value: B256) -> u64 {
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
        assert_eq!(slot(7), B256::from(expected));
    }

    #[test]
    fn array_element_slot_walks_up_from_the_hashed_array_slot() {
        let base = keccak256(slot(7));
        assert_eq!(array_element_slot(7, 0), base);

        let mut expected = U256::from_be_bytes(base.0);
        expected += U256::from(3);
        assert_eq!(array_element_slot(7, 3), B256::from(expected));
    }

    #[test]
    fn each_array_addresses_a_distinct_region() {
        assert_ne!(
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, 0),
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, 0)
        );
    }

    /// Parity with Go's `big.Int.Uint64` on a counter too large for 64 bits.
    #[test]
    fn slot_to_u64_truncates_the_high_bits() {
        let value = B256::from(U256::from(u64::MAX) + U256::from(1) + U256::from(7));
        assert_eq!(slot_to_u64(value), 7);
    }

    #[test]
    fn slot_value_reads_the_low_eight_bytes() {
        assert_eq!(slot_to_u64(B256::ZERO), 0);
        assert_eq!(slot_to_u64(slot(u64::MAX)), u64::MAX);
        assert_eq!(slot_to_u64(slot(1234)), 1234);
    }
}
