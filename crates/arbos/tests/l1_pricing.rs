// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_eips::eip4895::GWEI_TO_WEI;
use alloy_primitives::{Address, B256, U256, address};
use arb_chainspec::arbos_version::{ARBOS_VERSION_61, ARBOS_VERSION_AMSTERDAM};
use arb_test_utils::ArbosHarness;
use arbos::{
    internal_tx::{InternalTxContext, apply_internal_tx_update, encode_batch_posting_report_v2},
    l1_pricing::BATCH_POSTER_ADDRESS,
};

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

#[test]
fn batch_posting_report_v2_gas_spent() {
    // Blob batch, below the floor: 42,168 or 218,008, plus 100,000 extra and 210,000 per batch.
    let blob = (137, 130, 100_000, 352_168, 528_008);
    // 100 KB calldata batch at the floor:
    // 16*(100,000 + 99,000*3 + 172) + 21,000 or 16*(100,000*4 + 752) + 15,000.
    let calldata = (100_000, 99_000, 0, 6_375_752, 6_427_032);
    let cases = [
        (
            "blob before ArbOS 70",
            ARBOS_VERSION_AMSTERDAM - 1,
            blob,
            false,
        ),
        ("blob ArbOS 70", ARBOS_VERSION_AMSTERDAM, blob, true),
        (
            "calldata before ArbOS 70",
            ARBOS_VERSION_AMSTERDAM - 1,
            calldata,
            false,
        ),
        ("calldata ArbOS 70", ARBOS_VERSION_AMSTERDAM, calldata, true),
    ];
    for (name, version, batch, glamsterdam) in cases {
        let (length, non_zeros, extra_gas, legacy, glamsterdam_gas) = batch;
        let mut harness = ArbosHarness::new()
            .with_arbos_version(ARBOS_VERSION_61)
            .initialize();
        let mut arbos_state = harness.arbos_state();
        arbos_state.arbos_version = version;
        arbos_state.l1_pricing_state.arbos_version = version;

        let l1_pricing = &arbos_state.l1_pricing_state;
        l1_pricing
            .set_per_batch_gas_cost(harness.state(), 210_000)
            .expect("set per batch gas cost");
        l1_pricing
            .set_parent_gas_floor_per_token(harness.state(), 16)
            .expect("set parent gas floor per token");
        l1_pricing
            .set_amortized_cost_cap_bips(harness.state(), 0)
            .expect("set amortized cost cap");
        l1_pricing
            .set_l1_fees_available(harness.state(), U256::ZERO)
            .expect("set l1 fees available");

        let poster = Address::repeat_byte(0x42);
        let data = encode_batch_posting_report_v2(
            0,
            poster,
            1,
            length,
            non_zeros,
            extra_gas,
            U256::from(1),
        );
        let context = InternalTxContext {
            block_number: 1,
            current_time: 0,
            prev_hash: B256::ZERO,
        };
        apply_internal_tx_update(
            harness.state(),
            &data,
            &mut arbos_state,
            &context,
            |_, _, _| Ok(()),
            |_| U256::ZERO,
        )
        .expect("apply batch posting report");

        let due = arbos_state
            .l1_pricing_state
            .batch_poster_table()
            .open_poster(harness.state(), poster, false)
            .expect("open poster")
            .funds_due(harness.state())
            .expect("funds due");
        let want = if glamsterdam { glamsterdam_gas } else { legacy };
        assert_eq!(due, U256::from(want), "{name}");
    }
}
