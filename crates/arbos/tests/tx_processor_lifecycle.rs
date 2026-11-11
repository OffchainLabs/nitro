// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_eips::eip4895::GWEI_TO_WEI;
use alloy_primitives::{Address, B256, U256, address};
use arb_chainspec::arbos_version::ARBOS_VERSION_30;
use arbos::{
    l1_pricing::BATCH_POSTER_ADDRESS,
    tx_processor::{EndTxNormalParams, RevertedTxAction, TxProcessor},
};

#[test]
fn new_tx_processor_with_batch_poster_coinbase_is_not_delayed_inbox() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    assert!(!p.drop_tip(9));
}

#[test]
fn new_tx_processor_with_other_coinbase_is_delayed_inbox() {
    let p = TxProcessor::new(address!("00000000000000000000000000000000DEADBEEF"));
    assert!(p.drop_tip(9));
    assert!(p.drop_tip(11));
}

#[test]
fn drop_tip_version_gating() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    assert!(p.drop_tip(0));
    assert!(p.drop_tip(8));
    assert!(!p.drop_tip(9));
    assert!(p.drop_tip(10));
    assert!(p.drop_tip(30));
}

#[test]
fn paid_gas_price_uses_base_fee_except_v9() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let bf = U256::from(100u64);
    let gp = U256::from(150u64);
    assert_eq!(p.get_paid_gas_price(0, bf, gp), bf);
    assert_eq!(p.get_paid_gas_price(8, bf, gp), bf);
    assert_eq!(p.get_paid_gas_price(9, bf, gp), gp);
    assert_eq!(p.get_paid_gas_price(10, bf, gp), bf);
    assert_eq!(p.get_paid_gas_price(30, bf, gp), bf);
}

#[test]
fn gas_price_op_pre_v3_returns_raw_price() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let bf = U256::from(100u64);
    let gp = U256::from(150u64);
    assert_eq!(p.gas_price_op(0, bf, gp), gp);
    assert_eq!(p.gas_price_op(2, bf, gp), gp);
    assert_eq!(p.gas_price_op(3, bf, gp), bf);
}

#[test]
fn push_pop_program_tracks_depth() {
    let mut p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let addr = address!("AAAA000000000000000000000000000000000000");
    assert!(!p.is_reentrant(&addr));

    p.push_program(addr);
    assert!(!p.is_reentrant(&addr));
    p.push_program(addr);
    assert!(p.is_reentrant(&addr));
    p.push_program(addr);
    assert!(p.is_reentrant(&addr));

    p.pop_program(addr);
    assert!(p.is_reentrant(&addr));
    p.pop_program(addr);
    assert!(!p.is_reentrant(&addr));
    p.pop_program(addr);
    assert!(!p.is_reentrant(&addr));
}

#[test]
fn push_distinct_programs_dont_interfere() {
    let mut p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let a = address!("AAAA000000000000000000000000000000000000");
    let b = address!("BBBB000000000000000000000000000000000000");
    p.push_program(a);
    p.push_program(b);
    assert!(!p.is_reentrant(&a));
    assert!(!p.is_reentrant(&b));
    p.push_program(a);
    assert!(p.is_reentrant(&a));
    assert!(!p.is_reentrant(&b));
}

#[test]
fn reverted_tx_hook_no_hash_returns_none() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    assert_eq!(
        p.reverted_tx_hook(None, Some(50_000), false),
        RevertedTxAction::None
    );
    assert_eq!(p.reverted_tx_hook(None, None, true), RevertedTxAction::None);
}

#[test]
fn reverted_tx_hook_pre_recorded_returns_revert_with_adjusted_gas() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let action = p.reverted_tx_hook(Some(B256::repeat_byte(0xAB)), Some(50_000), false);
    assert_eq!(
        action,
        RevertedTxAction::PreRecordedRevert {
            gas_to_consume: 50_000 - 21_000,
        }
    );
}

#[test]
fn reverted_tx_hook_filtered_returns_filtered_action() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let action = p.reverted_tx_hook(Some(B256::repeat_byte(0xCD)), None, true);
    assert_eq!(action, RevertedTxAction::FilteredTx);
}

#[test]
fn end_tx_normal_distributes_total_to_network_when_no_infra() {
    let p = TxProcessor::new(BATCH_POSTER_ADDRESS);
    let params = EndTxNormalParams {
        gas_used: 100_000,
        gas_price: U256::from(GWEI_TO_WEI),
        base_fee: U256::from(GWEI_TO_WEI),
        coinbase: BATCH_POSTER_ADDRESS,
        network_fee_account: address!("00000000000000000000000000000000000A4B05"),
        infra_fee_account: Address::ZERO,
        min_base_fee: U256::from(GWEI_TO_WEI / 2),
        arbos_version: ARBOS_VERSION_30,
    };
    let dist = p.compute_end_tx_fee_distribution(&params);
    assert_eq!(
        dist.network_fee_amount,
        U256::from(100_000u64) * U256::from(GWEI_TO_WEI)
    );
    assert_eq!(dist.infra_fee_amount, U256::ZERO);
    assert_eq!(dist.poster_fee_amount, U256::ZERO);
}
