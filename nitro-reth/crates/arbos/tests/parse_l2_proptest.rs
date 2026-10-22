// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{Address, B256, U256};
use arbos::parse_l2::{ParsedL2Message, parse_transactions_from_parts};
use proptest::prelude::*;

const KINDS: &[u8] = &[0, 1, 3, 6, 7, 9, 11, 12, 100, 255];

proptest! {
    #![proptest_config(ProptestConfig {
        cases: 64,
        ..ProptestConfig::default()
    })]

    #[test]
    fn parse_l2_transactions_no_panic(
        kind in prop::sample::select(KINDS),
        poster in prop::array::uniform20(any::<u8>()),
        body in prop::collection::vec(any::<u8>(), 0..256),
        request_id in prop::option::of(any::<[u8; 32]>()),
        l1_base_fee in prop::option::of(any::<[u8; 32]>()),
    ) {
        let _ = parse_transactions_from_parts(
            kind,
            Address::from(poster),
            &body,
            request_id.map(B256::from),
            l1_base_fee.map(U256::from_be_bytes));
    }

    #[test]
    fn parse_l2_transactions_random_kind_no_panic(
        kind in any::<u8>(),
        body in prop::collection::vec(any::<u8>(), 0..128),
    ) {
        let _ = parse_transactions_from_parts(
            kind,
            Address::ZERO,
            &body,
            None,
            None);
    }
}

#[test]
fn empty_l2_message_returns_err() {
    assert_eq!(
        parse_transactions_from_parts(3, Address::ZERO, &[], None, None),
        ParsedL2Message::EmptyBlock("L2 message is empty (missing kind byte)".into())
    );
}

#[test]
fn end_of_block_returns_no_txs() {
    let res = parse_transactions_from_parts(6, Address::ZERO, &[], None, None)
        .transactions()
        .unwrap();
    assert!(res.is_empty());
}
