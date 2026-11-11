// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_eips::eip4895::GWEI_TO_WEI;
use alloy_primitives::{Address, U256, address};
use arb_test_utils::ArbosHarness;
use arbos::l1_pricing::BATCH_POSTER_ADDRESS;

#[test]
fn l1_price_update_initial_state() {
    let initial_price = U256::from(123u64) * U256::from(GWEI_TO_WEI);
    let mut h = ArbosHarness::new()
        .with_l1_initial_base_fee(initial_price)
        .initialize();
    let state_ptr = h.state_ptr();
    let ps = h.l1_pricing_state();
    let b = unsafe { &mut *state_ptr };

    assert_eq!(ps.last_update_time(b).unwrap(), 0);
    assert_eq!(ps.price_per_unit(b).unwrap(), initial_price);
}

#[test]
fn batch_poster_table_lifecycle() {
    let mut h = ArbosHarness::new().initialize();
    let state_ptr = h.state_ptr();
    let l1 = h.l1_pricing_state();
    let bpt = l1.batch_poster_table();
    let b = unsafe { &mut *state_ptr };

    let addr1: Address = address!("0102030000000000000000000000000000000000");
    let pay1: Address = address!("0405060700000000000000000000000000000000");
    let addr2: Address = address!("0204060000000000000000000000000000000000");
    let pay2: Address = address!("080A0C0E00000000000000000000000000000000");

    let initial = bpt.all_posters(b).unwrap();
    assert_eq!(initial.len(), 1);
    assert_eq!(initial[0], BATCH_POSTER_ADDRESS);
    assert!(!bpt.contains_poster(b, addr1).unwrap());

    let bp1 = bpt.add_poster(b, addr1, pay1).unwrap();
    assert_eq!(bp1.pay_to(b).unwrap(), pay1);
    assert_eq!(bp1.funds_due(b).unwrap(), U256::ZERO);
    assert!(bpt.contains_poster(b, addr1).unwrap());

    let bp2 = bpt.add_poster(b, addr2, pay2).unwrap();
    assert_eq!(bp2.pay_to(b).unwrap(), pay2);
    assert_eq!(bp2.funds_due(b).unwrap(), U256::ZERO);
    assert!(bpt.contains_poster(b, addr2).unwrap());

    assert_eq!(bpt.all_posters(b).unwrap().len(), 3);

    let bp1 = bpt.open_poster(b, addr1, false).unwrap();
    bp1.set_pay_to(b, addr2).unwrap();
    assert_eq!(bp1.pay_to(b).unwrap(), addr2);

    bp1.set_funds_due(b, U256::from(13u64), &bpt.total_funds_due)
        .unwrap();
    assert_eq!(bp1.funds_due(b).unwrap(), U256::from(13u64));

    bp2.set_funds_due(b, U256::from(42u64), &bpt.total_funds_due)
        .unwrap();
    assert_eq!(bp2.funds_due(b).unwrap(), U256::from(42u64));

    assert_eq!(bpt.total_funds_due(b).unwrap(), U256::from(55u64));
}

#[test]
fn add_poster_twice_fails() {
    let mut h = ArbosHarness::new().initialize();
    let state_ptr = h.state_ptr();
    let l1 = h.l1_pricing_state();
    let bpt = l1.batch_poster_table();
    let b = unsafe { &mut *state_ptr };
    let addr: Address = address!("0102030000000000000000000000000000000000");
    bpt.add_poster(b, addr, addr).unwrap();
    assert!(bpt.add_poster(b, addr, addr).is_err());
}

#[test]
fn fresh_l1_pricing_state_reports_zero_units() {
    let mut h = ArbosHarness::new().initialize();
    let state_ptr = h.state_ptr();
    let ps = h.l1_pricing_state();
    let b = unsafe { &mut *state_ptr };
    assert_eq!(ps.units_since_update(b).unwrap(), 0);
    assert_eq!(ps.l1_fees_available(b).unwrap(), U256::ZERO);
}
