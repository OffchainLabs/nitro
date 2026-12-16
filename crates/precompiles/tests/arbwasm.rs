// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
mod common;

use alloy_evm::precompiles::DynPrecompile;
use alloy_primitives::{Address, B256, Bytes, U256, address, keccak256};
use arb_chainspec::arbos_version::{
    ARBOS_VERSION_30, ARBOS_VERSION_32, ARBOS_VERSION_61, ARBOS_VERSION_70,
};
use arb_precompiles::create_arbwasm_precompile;
use arb_storage::{
    ARBOS_STATE_ADDRESS,
    layout::{
        CHAIN_OWNER_SUBSPACE, PROGRAMS_SUBSPACE, ROOT_STORAGE_KEY, VERSION_OFFSET,
        derive_subspace_key, map_slot, map_slot_b256,
        programs::{
            ACTIVATORS_KEY, DEACTIVATORS_KEY, MODULE_HASHES_KEY, PARAMS_KEY, PROGRAM_DATA_KEY,
        },
        root_slot,
    },
};
use common::{
    PrecompileFailure, PrecompileRun, PrecompileTest, calldata, decode_u256, decode_word,
    word_address, word_u64,
};
use revm::{bytecode::Bytecode, state::AccountInfo};

const ACTIVATOR: Address = Address::with_last_byte(0xa1);
const DEACTIVATOR: Address = Address::with_last_byte(0xd1);
const CHAIN_OWNER: Address = Address::with_last_byte(0xaa);
const STRANGER: Address = Address::with_last_byte(0xbb);
const PROGRAM: Address = Address::with_last_byte(0xc0);
const FRAGMENT: Address = Address::with_last_byte(0xc1);
const GAS_LIMIT: u64 = 10_000_000;

fn arbwasm(ctx: std::sync::Arc<arb_context::ArbPrecompileCtx>) -> DynPrecompile {
    create_arbwasm_precompile(ctx)
}

#[derive(Clone, Copy)]
struct StylusParamsWord {
    version: u16,
    ink_price: u32, // uint24
    max_stack_depth: u32,
    free_pages: u16,
    page_gas: u16,
    page_limit: u16,
    min_init_gas: u8,
    min_cached_init_gas: u8,
    init_cost_scalar: u8,
    cached_cost_scalar: u8,
    expiry_days: u16,
    keepalive_days: u16,
    block_cache_size: u16,
    max_wasm_size: u32,
    max_fragment_count: u8,
}

impl StylusParamsWord {
    fn pack(&self) -> U256 {
        let mut buf = [0u8; 32];
        let mut i = 0;
        let put = |buf: &mut [u8; 32], i: &mut usize, bytes: &[u8]| {
            buf[*i..*i + bytes.len()].copy_from_slice(bytes);
            *i += bytes.len();
        };
        put(&mut buf, &mut i, &self.version.to_be_bytes());
        let ink = self.ink_price.to_be_bytes();
        put(&mut buf, &mut i, &ink[1..4]);
        put(&mut buf, &mut i, &self.max_stack_depth.to_be_bytes());
        put(&mut buf, &mut i, &self.free_pages.to_be_bytes());
        put(&mut buf, &mut i, &self.page_gas.to_be_bytes());
        put(&mut buf, &mut i, &self.page_limit.to_be_bytes());
        buf[i] = self.min_init_gas;
        i += 1;
        buf[i] = self.min_cached_init_gas;
        i += 1;
        buf[i] = self.init_cost_scalar;
        i += 1;
        buf[i] = self.cached_cost_scalar;
        i += 1;
        put(&mut buf, &mut i, &self.expiry_days.to_be_bytes());
        put(&mut buf, &mut i, &self.keepalive_days.to_be_bytes());
        put(&mut buf, &mut i, &self.block_cache_size.to_be_bytes());
        put(&mut buf, &mut i, &self.max_wasm_size.to_be_bytes());
        buf[i] = self.max_fragment_count;
        i += 1;
        let _ = i;
        U256::from_be_bytes(buf)
    }
}

fn default_params() -> StylusParamsWord {
    StylusParamsWord {
        version: 2,
        ink_price: 10_000,
        max_stack_depth: 4 * 65_536,
        free_pages: 2,
        page_gas: 1_000,
        page_limit: 128,
        min_init_gas: 69,
        min_cached_init_gas: 11,
        init_cost_scalar: 50,
        cached_cost_scalar: 50,
        expiry_days: 365,
        keepalive_days: 31,
        block_cache_size: 32,
        max_wasm_size: 0,
        max_fragment_count: 0,
    }
}

fn params_slot() -> U256 {
    let programs_key = derive_subspace_key(ROOT_STORAGE_KEY, PROGRAMS_SUBSPACE);
    let params_key = derive_subspace_key(programs_key.as_slice(), PARAMS_KEY);
    map_slot(params_key.as_slice(), 0)
}

fn test_with(params: StylusParamsWord, arbos_version: u64) -> PrecompileTest {
    PrecompileTest::new()
        .arbos_version(arbos_version)
        .arbos_state()
        .storage(ARBOS_STATE_ADDRESS, params_slot(), params.pack())
}

#[test]
fn stylus_version_returns_packed_field() {
    let mut p = default_params();
    p.version = 7;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("stylusVersion()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(7));
}

#[test]
fn ink_price_returns_packed_uint24() {
    let mut p = default_params();
    p.ink_price = 0x123_456; // requires the full 24 bits
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("inkPrice()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(0x123_456_u64));
}

#[test]
fn max_stack_depth_returns_packed_field() {
    let mut p = default_params();
    p.max_stack_depth = 0x1234_5678;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("maxStackDepth()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(0x1234_5678_u64));
}

#[test]
fn free_pages_returns_packed_field() {
    let mut p = default_params();
    p.free_pages = 17;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("freePages()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(17));
}

#[test]
fn page_gas_returns_packed_field() {
    let mut p = default_params();
    p.page_gas = 4242;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("pageGas()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(4242));
}

#[test]
fn page_ramp_returns_initial_constant() {
    let run =
        test_with(default_params(), ARBOS_VERSION_30).call(arbwasm, &calldata("pageRamp()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(620_674_314_u64));
}

#[test]
fn page_limit_returns_packed_field() {
    let mut p = default_params();
    p.page_limit = 256;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("pageLimit()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(256));
}

#[test]
fn min_init_gas_returns_units_multiplied() {
    let mut p = default_params();
    p.min_init_gas = 7;
    p.min_cached_init_gas = 9;
    let run = test_with(p, ARBOS_VERSION_32).call(arbwasm, &calldata("minInitGas()", &[]));
    let out = run.output();
    assert_eq!(decode_word(out, 0), common::word_u64(7 * 128));
    assert_eq!(decode_word(out, 1), common::word_u64(9 * 32));
}

#[test]
fn min_init_gas_reverts_pre_charging_fixes() {
    let p = default_params();
    let gas = 100_000_u64;
    let run = test_with(p, 31)
        .gas(gas)
        .call(arbwasm, &calldata("minInitGas()", &[]));
    let out = run.assert_ok();
    assert!(out.is_revert());
    // OpenArbosState SLOAD (800) + warm Params SLOAD (100) = 900.
    assert_eq!(out.gas_used, 900);
}

#[test]
fn init_cost_scalar_returns_field_times_percent() {
    let mut p = default_params();
    p.init_cost_scalar = 50;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("initCostScalar()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(50 * 2));
}

#[test]
fn expiry_days_returns_packed_field() {
    let mut p = default_params();
    p.expiry_days = 365;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("expiryDays()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(365));
}

#[test]
fn keepalive_days_returns_packed_field() {
    let mut p = default_params();
    p.keepalive_days = 31;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("keepaliveDays()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(31));
}

#[test]
fn block_cache_size_returns_packed_field() {
    let mut p = default_params();
    p.block_cache_size = 32;
    let run = test_with(p, ARBOS_VERSION_30).call(arbwasm, &calldata("blockCacheSize()", &[]));
    assert_eq!(decode_u256(run.output()), U256::from(32));
}

#[test]
fn full_round_trip_packs_and_unpacks_all_fields() {
    let p = StylusParamsWord {
        version: 0xabcd,
        ink_price: 0x111213,
        max_stack_depth: 0x21222324,
        free_pages: 0x3132,
        page_gas: 0x4142,
        page_limit: 0x5152,
        min_init_gas: 0x61,
        min_cached_init_gas: 0x71,
        init_cost_scalar: 0x81,
        cached_cost_scalar: 0x91,
        expiry_days: 0xa1a2,
        keepalive_days: 0xb1b2,
        block_cache_size: 0xc1c2,
        max_wasm_size: 0,
        max_fragment_count: 0,
    };

    macro_rules! check {
        ($sig:expr_2021, $expected:expr_2021) => {{
            let run = test_with(p, ARBOS_VERSION_32).call(arbwasm, &calldata($sig, &[]));
            assert_eq!(
                decode_u256(run.output()),
                U256::from($expected),
                "wrong value for {}",
                $sig
            );
        }};
    }
    check!("stylusVersion()", 0xabcd_u64);
    check!("inkPrice()", 0x111213_u64);
    check!("maxStackDepth()", 0x21222324_u64);
    check!("freePages()", 0x3132_u64);
    check!("pageGas()", 0x4142_u64);
    check!("pageLimit()", 0x5152_u64);
    check!("expiryDays()", 0xa1a2_u64);
    check!("keepaliveDays()", 0xb1b2_u64);
    check!("blockCacheSize()", 0xc1c2_u64);
    check!("initCostScalar()", 0x81_u64 * 2);

    let run = test_with(p, ARBOS_VERSION_32).call(arbwasm, &calldata("minInitGas()", &[]));
    let out = run.output();
    assert_eq!(decode_word(out, 0), common::word_u64(0x61_u64 * 128));
    assert_eq!(decode_word(out, 1), common::word_u64(0x71_u64 * 32));
}

// ── validate_active_program error paths (Nitro programs.go::getActiveProgram) ──

const ARBITRUM_START_TIME: u64 = 1_421_388_000;

fn hours_since_start(time: u64) -> u32 {
    ((time.saturating_sub(ARBITRUM_START_TIME)) / 3600) as u32
}

/// Pack a Program word matching `programs.go::setProgram`:
///   [0..2]  version       uint16
///   [2..4]  init_cost     uint16
///   [4..6]  cached_cost   uint16
///   [6..8]  footprint     uint16
///   [8..11] activated_at  uint24 (hours since Arbitrum epoch)
///   [11..14] asm_estimate_kb uint24
///   [14]    cached        bool
fn pack_program(version: u16, footprint: u16, activated_at_hours: u32) -> U256 {
    let mut buf = [0u8; 32];
    buf[0..2].copy_from_slice(&version.to_be_bytes());
    buf[6..8].copy_from_slice(&footprint.to_be_bytes());
    buf[8] = (activated_at_hours >> 16) as u8;
    buf[9] = (activated_at_hours >> 8) as u8;
    buf[10] = activated_at_hours as u8;
    U256::from_be_bytes(buf)
}

fn program_data_slot(codehash: B256) -> U256 {
    let programs_key = derive_subspace_key(ROOT_STORAGE_KEY, PROGRAMS_SUBSPACE);
    let data_key = derive_subspace_key(programs_key.as_slice(), PROGRAM_DATA_KEY);
    map_slot_b256(data_key.as_slice(), &codehash)
}

#[test]
fn codehash_version_reverts_program_not_activated_for_unset_program() {
    let codehash = B256::from_slice(&[0x42u8; 32]);
    let run = test_with(default_params(), ARBOS_VERSION_32)
        .call(arbwasm, &calldata("codehashVersion(bytes32)", &[codehash]));
    let out = run.assert_ok();
    assert!(out.is_revert());
    let sel = alloy_primitives::keccak256(b"ProgramNotActivated()");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    // lookup(1703) + 1-word error(3) = 1706.
    assert_eq!(out.gas_used, 1706);
}

#[test]
fn codehash_version_reverts_program_needs_upgrade_for_stale_version() {
    // Params at v=2, program at v=1 -> ProgramNeedsUpgrade(1, 2).
    let codehash = B256::from_slice(&[0x33u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program(1, 3, hours_since_start(now));
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(arbwasm, &calldata("codehashVersion(bytes32)", &[codehash]));
    let out = run.assert_ok();
    assert!(out.is_revert(), "must revert");
    let sel = alloy_primitives::keccak256(b"ProgramNeedsUpgrade(uint16,uint16)");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    let prog_v = U256::from_be_slice(&out.bytes[4..36]);
    let params_v = U256::from_be_slice(&out.bytes[36..68]);
    assert_eq!(prog_v, U256::from(1u64));
    assert_eq!(params_v, U256::from(default_params().version));
    // lookup(1703) + 3-word error(9) = 1712.
    assert_eq!(out.gas_used, 1712);
}

#[test]
fn codehash_version_reverts_program_expired_after_expiry() {
    // expiry_days default 365 -> 31_536_000 seconds.
    // Activate at hour 0 since the Arbitrum epoch and run 366 days later.
    let codehash = B256::from_slice(&[0x77u8; 32]);
    let now = ARBITRUM_START_TIME + 366 * 86_400;
    let prog_word = pack_program(default_params().version, 3, 0);
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(arbwasm, &calldata("codehashVersion(bytes32)", &[codehash]));
    let out = run.assert_ok();
    assert!(out.is_revert());
    let sel = alloy_primitives::keccak256(b"ProgramExpired(uint64)");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    let age = U256::from_be_slice(&out.bytes[4..36]);
    assert_eq!(age, U256::from(366u64 * 86_400));
    // lookup(1703) + 2-word error(6) = 1709.
    assert_eq!(out.gas_used, 1709);
}

// codehashKeepalive validates the active program in the same order as the
// reference's getActiveProgram: NotActivated, then NeedsUpgrade, then Expired.
// A program that is both version-stale and expired must report NeedsUpgrade.
#[test]
fn codehash_keepalive_reverts_needs_upgrade_before_expired() {
    let codehash = B256::from_slice(&[0x55u8; 32]);
    // Activated at the epoch (hour 0) at version 1; run 366 days later so the
    // program is simultaneously version-stale (1 vs params 2) and expired.
    let now = ARBITRUM_START_TIME + 366 * 86_400;
    let prog_word = pack_program(1, 3, 0);
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );
    let out = run.assert_ok();
    assert!(out.is_revert(), "must revert");
    let sel = alloy_primitives::keccak256(b"ProgramNeedsUpgrade(uint16,uint16)");
    assert_eq!(
        &out.bytes[..4],
        &sel[..4],
        "needs-upgrade wins over expired"
    );
    assert_eq!(U256::from_be_slice(&out.bytes[4..36]), U256::from(1u64));
    assert_eq!(
        U256::from_be_slice(&out.bytes[36..68]),
        U256::from(default_params().version)
    );
    // lookup(1703) + 3-word error(9) = 1712.
    assert_eq!(out.gas_used, 1712);
}

#[test]
fn codehash_keepalive_reverts_needs_upgrade_for_stale_version() {
    let codehash = B256::from_slice(&[0x56u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program(1, 3, hours_since_start(now));
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );
    let out = run.assert_ok();
    assert!(out.is_revert());
    let sel = alloy_primitives::keccak256(b"ProgramNeedsUpgrade(uint16,uint16)");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    assert_eq!(out.gas_used, 1712);
}

#[test]
fn codehash_keepalive_reverts_expired_for_current_version() {
    let codehash = B256::from_slice(&[0x57u8; 32]);
    let now = ARBITRUM_START_TIME + 366 * 86_400;
    let prog_word = pack_program(default_params().version, 3, 0);
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );
    let out = run.assert_ok();
    assert!(out.is_revert());
    let sel = alloy_primitives::keccak256(b"ProgramExpired(uint64)");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    // lookup(1703) + 2-word error(6) = 1709.
    assert_eq!(out.gas_used, 1709);
}

#[test]
fn codehash_version_returns_active_version_for_fresh_program() {
    let codehash = B256::from_slice(&[0xa1u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program(default_params().version, 5, hours_since_start(now - 86_400));
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(arbwasm, &calldata("codehashVersion(bytes32)", &[codehash]));
    assert_eq!(
        decode_u256(run.output()),
        U256::from(default_params().version)
    );
}

#[test]
fn program_memory_footprint_returns_packed_value() {
    let codehash = B256::from_slice(&[0xb2u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program(default_params().version, 7, hours_since_start(now));
    let prog_addr = address!("00000000000000000000000000000000000000aa");
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .account(
            prog_addr,
            AccountInfo {
                code_hash: codehash,
                ..Default::default()
            },
        )
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata(
            "programMemoryFootprint(address)",
            &[word_address(prog_addr)],
        ),
    );
    assert_eq!(decode_u256(run.output()), U256::from(7u64));
    // open(800) + args(3) + codehash(2600) + params(100) + program(800) + result(3).
    assert_eq!(run.gas_used(), 4306);
}

// ── More query coverage ──────────────────────────────────────────────

/// Pack a Program word with explicit init_cost and cached_cost fields.
fn pack_program_full(
    version: u16,
    init_cost: u16,
    cached_cost: u16,
    footprint: u16,
    activated_at_hours: u32,
    asm_estimate_kb: u32,
) -> U256 {
    let mut buf = [0u8; 32];
    buf[0..2].copy_from_slice(&version.to_be_bytes());
    buf[2..4].copy_from_slice(&init_cost.to_be_bytes());
    buf[4..6].copy_from_slice(&cached_cost.to_be_bytes());
    buf[6..8].copy_from_slice(&footprint.to_be_bytes());
    buf[8] = (activated_at_hours >> 16) as u8;
    buf[9] = (activated_at_hours >> 8) as u8;
    buf[10] = activated_at_hours as u8;
    buf[11] = (asm_estimate_kb >> 16) as u8;
    buf[12] = (asm_estimate_kb >> 8) as u8;
    buf[13] = asm_estimate_kb as u8;
    U256::from_be_bytes(buf)
}

#[test]
fn program_init_gas_returns_init_and_cached_costs() {
    // Mirrors Nitro Programs.ProgramInitGas:
    //   init   = init_cost * scalar * 2 / 100 + min_init_gas * 128
    //   cached = cached_cost * cached_scalar * 2 / 100 + min_cached * 32
    //   if params.Version > 1 { init += cached }
    let codehash = B256::from_slice(&[0xc1u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program_full(
        default_params().version, // 2
        100,                      // init_cost
        50,                       // cached_cost
        3,                        // footprint
        hours_since_start(now),
        0,
    );
    let prog_addr = address!("00000000000000000000000000000000000000bc");
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .account(
            prog_addr,
            AccountInfo {
                code_hash: codehash,
                ..Default::default()
            },
        )
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata("programInitGas(address)", &[word_address(prog_addr)]),
    );
    let out = run.output();

    // default_params(): min_init_gas=69, min_cached_init_gas=11,
    // init_cost_scalar=50, cached_cost_scalar=50.
    let init_base = 69u64 * 128;
    let init_dyno = 100u64 * 50 * 2; // = 10_000
    let init_dyno_div_ceil = init_dyno.div_ceil(100); // = 100
    let cached_base = 11u64 * 32;
    let cached_dyno = 50u64 * 50 * 2; // = 5_000
    let cached_dyno_div_ceil = cached_dyno.div_ceil(100); // = 50
    let cached = cached_base + cached_dyno_div_ceil;
    let init = init_base + init_dyno_div_ceil + cached; // version > 1, so + cached

    assert_eq!(decode_word(out, 0), common::word_u64(init));
    assert_eq!(decode_word(out, 1), common::word_u64(cached));
    // open(800) + args(3) + codehash(2600) + params(100) + program(800) + two-word result(6).
    assert_eq!(run.gas_used(), 4309);
}

#[test]
fn codehash_asm_size_returns_kb_times_1024() {
    let codehash = B256::from_slice(&[0xc2u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program_full(
        default_params().version,
        0,
        0,
        0,
        hours_since_start(now),
        7, // asm_estimate_kb
    );
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(arbwasm, &calldata("codehashAsmSize(bytes32)", &[codehash]));
    assert_eq!(decode_u256(run.output()), U256::from(7u64 * 1024));
}

#[test]
fn program_time_left_returns_expiry_seconds_minus_age() {
    // Use hour-aligned timestamps so hours_to_age math is lossless, then we can
    // compute the exact expected time_left.
    let codehash = B256::from_slice(&[0xc3u8; 32]);
    let activated_hours: u32 = 1_000_000;
    let activated_unix = ARBITRUM_START_TIME + (activated_hours as u64) * 3600;
    let now = activated_unix + 24 * 3600; // exactly 1 day later
    let prog_word = pack_program(default_params().version, 3, activated_hours);
    let prog_addr = address!("00000000000000000000000000000000000000c3");
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .account(
            prog_addr,
            AccountInfo {
                code_hash: codehash,
                ..Default::default()
            },
        )
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata("programTimeLeft(address)", &[word_address(prog_addr)]),
    );
    let expected = 365u64 * 86_400 - 86_400;
    assert_eq!(decode_u256(run.output()), U256::from(expected));
    // open(800) + args(3) + codehash(2600) + params(100) + program(800) + result(3).
    assert_eq!(run.gas_used(), 4306);
}

#[test]
fn codehash_asm_size_revert_charges_canonical_gas() {
    // Pin against the canonical receipt for tx 0x08b6a928 at Sepolia block
    // 109,336,195: revert must cost SLOAD + WARM + SLOAD + 2*COPY = 1706.
    let codehash = B256::from_slice(&[0xeeu8; 32]);
    let run = test_with(default_params(), ARBOS_VERSION_32)
        .call(arbwasm, &calldata("codehashAsmSize(bytes32)", &[codehash]));
    let out = run.assert_ok();
    assert!(out.is_revert());
    let sel = alloy_primitives::keccak256(b"ProgramNotActivated()");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    assert_eq!(out.gas_used, 1706);
}

#[test]
fn program_version_revert_charges_canonical_gas() {
    let codehash = B256::from_slice(&[0xefu8; 32]);
    let prog_addr = address!("00000000000000000000000000000000000000ef");
    let run = test_with(default_params(), ARBOS_VERSION_32)
        .account(
            prog_addr,
            AccountInfo {
                code_hash: codehash,
                ..Default::default()
            },
        )
        .call(
            arbwasm,
            &calldata("programVersion(address)", &[word_address(prog_addr)]),
        );
    let out = run.assert_ok();
    assert!(out.is_revert());
    let sel = alloy_primitives::keccak256(b"ProgramNotActivated()");
    assert_eq!(&out.bytes[..4], &sel[..4]);
    // Open(800) + argsCost(3) + Params warm(100) + GetCodeHash(2600) + getProgram(800) + result(3)
    assert_eq!(out.gas_used, 4306);
}

#[test]
fn program_version_returns_program_version_for_fresh_program() {
    let codehash = B256::from_slice(&[0xc4u8; 32]);
    let now = 1_700_000_000;
    let prog_word = pack_program(default_params().version, 1, hours_since_start(now));
    let prog_addr = address!("00000000000000000000000000000000000000c4");
    let test = test_with(default_params(), ARBOS_VERSION_32)
        .block_timestamp(now)
        .account(
            prog_addr,
            AccountInfo {
                code_hash: codehash,
                ..Default::default()
            },
        )
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word);
    let run = test.call(
        arbwasm,
        &calldata("programVersion(address)", &[word_address(prog_addr)]),
    );
    assert_eq!(
        decode_u256(run.output()),
        U256::from(default_params().version)
    );
    // open(800) + args(3) + codehash(2600) + params(100) + program(800) + result(3).
    assert_eq!(run.gas_used(), 4306);
}

// ── codehashKeepalive value-source regression ─────────────────────────
//
// Pre-fix, the handler read the activation value from STYLUS_CALL_VALUE — a
// thread-local that `build.rs` only sets when the outer tx target IS 0x71.
// When a Solidity contract makes a nested call into ArbWasm.codehashKeepalive
// (the same shape that breaks ArbWasm.activateProgram in Sepolia block
// 169,854,826), the thread-local stays at 0 and the precompile reverts with
// `ProgramInsufficientValue(0, data_fee)` even though revm has already
// transferred the value into 0x71 and exposed it as `input.value`.
//
// The fix prefers `input.value` (call-frame value) over the thread-local,
// then mirrors Nitro's `payActivationDataFee` for the success path. These
// tests pin the symptom in both directions.

fn data_pricer_slot(offset: u64) -> U256 {
    let programs_key = derive_subspace_key(ROOT_STORAGE_KEY, PROGRAMS_SUBSPACE);
    let pricer_key = derive_subspace_key(programs_key.as_slice(), arbos::programs::DATA_PRICER_KEY);
    map_slot(pricer_key.as_slice(), offset)
}

fn keepalive_test_setup_at(codehash: B256, now: u64, arbos_version: u64) -> PrecompileTest {
    let mut params = default_params();
    params.version = 1;
    params.keepalive_days = 30;
    params.expiry_days = 365;

    let activated_at_hours = hours_since_start(now - 40 * 86_400);
    let prog_word = pack_program_full(1, 0, 0, 0, activated_at_hours, 5);

    test_with(params, arbos_version)
        .block_timestamp(now)
        .storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash), prog_word)
        .storage(ARBOS_STATE_ADDRESS, data_pricer_slot(0), U256::ZERO)
        .storage(ARBOS_STATE_ADDRESS, data_pricer_slot(1), U256::ZERO)
        .storage(ARBOS_STATE_ADDRESS, data_pricer_slot(2), U256::from(now))
        .storage(
            ARBOS_STATE_ADDRESS,
            data_pricer_slot(3),
            U256::from(82_928_201_u64),
        )
        .storage(
            ARBOS_STATE_ADDRESS,
            data_pricer_slot(4),
            U256::from(21_360_419_u64),
        )
}

fn keepalive_test_setup(codehash: B256, now: u64) -> PrecompileTest {
    keepalive_test_setup_at(codehash, now, ARBOS_VERSION_32)
}

#[test]
fn keepalive_inner_call_with_value_passes() {
    // Reset the thread-local that `build.rs` would normally manage; in
    // unit tests it stays set across runs in the same process.

    let codehash = B256::from_slice(&[0xdeu8; 32]);
    let now = 1_700_000_000_u64;
    // input.value = 1 ETH, far above the ~0.0004 ETH data_fee for a 5KB
    // program. Simulates revm's value-transfer-into-0x71 for an inner CALL.
    let test = keepalive_test_setup(codehash, now).value(U256::from(10u128).pow(U256::from(18u64)));

    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );

    let out = run.assert_ok();
    if out.is_revert() {
        let sel = &out.bytes[..4];
        let insufficient =
            alloy_primitives::keccak256(b"ProgramInsufficientValue(uint256,uint256)");
        if sel == &insufficient[..4] {
            panic!(
                "BUG: keepalive reverted with ProgramInsufficientValue even though \
                 input.value = 1 ETH was passed via inner CALL. Pre-fix arbwasm.rs \
                 read STYLUS_CALL_VALUE (thread-local, only set for outer-EOA→0x71); \
                 fix should read input.value instead."
            );
        }
        panic!(
            "keepalive reverted unexpectedly (selector {:02x?}); inner-call value path broken",
            sel
        );
    }
}

#[test]
fn keepalive_inner_call_with_zero_value_still_reverts() {
    let codehash = B256::from_slice(&[0xdfu8; 32]);
    let now = 1_700_000_000_u64;
    let test = keepalive_test_setup(codehash, now).value(U256::ZERO);

    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );

    let out = run.assert_ok();
    assert!(out.is_revert(), "expected revert with value=0");
    let sel = alloy_primitives::keccak256(b"ProgramInsufficientValue(uint256,uint256)");
    assert_eq!(
        &out.bytes[..4],
        &sel[..4],
        "expected ProgramInsufficientValue revert selector"
    );
}

#[test]
fn keepalive_inner_call_value_passes_at_arbos_v40() {
    // Sepolia at block 169,854,826 is at ArbOS v40 (Prague-era), same as
    // 149,889,087 and 152,429,039. Run the same check at that version to
    // confirm the fix is not version-gated.

    let codehash = B256::from_slice(&[0xe0u8; 32]);
    let now = 1_700_000_000_u64;
    let test =
        keepalive_test_setup_at(codehash, now, 40).value(U256::from(10u128).pow(U256::from(18u64)));

    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );

    let out = run.assert_ok();
    if out.is_revert() {
        let sel = &out.bytes[..4];
        let insufficient =
            alloy_primitives::keccak256(b"ProgramInsufficientValue(uint256,uint256)");
        if sel == &insufficient[..4] {
            panic!(
                "BUG: keepalive at ArbOS v40 reverted with ProgramInsufficientValue \
                 even though input.value = 1 ETH was passed via inner CALL"
            );
        }
        panic!("unexpected revert at v40: selector {:02x?}", sel);
    }
}

#[test]
fn keepalive_inner_call_value_passes_at_arbos_v50() {
    // Belt-and-braces: also exercise the Dia-era v50 (next upgrade after
    // v40). Same expectation: the fix is structural, not version-gated.

    let codehash = B256::from_slice(&[0xe1u8; 32]);
    let now = 1_700_000_000_u64;
    let test =
        keepalive_test_setup_at(codehash, now, 50).value(U256::from(10u128).pow(U256::from(18u64)));

    let run = test.call(
        arbwasm,
        &calldata("codehashKeepalive(bytes32)", &[codehash]),
    );

    let out = run.assert_ok();
    if out.is_revert() {
        let sel = &out.bytes[..4];
        let insufficient =
            alloy_primitives::keccak256(b"ProgramInsufficientValue(uint256,uint256)");
        if sel == &insufficient[..4] {
            panic!(
                "BUG: keepalive at ArbOS v50 reverted with ProgramInsufficientValue \
                 even though input.value = 1 ETH was passed via inner CALL"
            );
        }
        panic!("unexpected revert at v50: selector {:02x?}", sel);
    }
}

fn programs_key() -> B256 {
    derive_subspace_key(ROOT_STORAGE_KEY, PROGRAMS_SUBSPACE)
}

fn module_hash_slot(codehash: B256) -> U256 {
    let module_hashes = derive_subspace_key(programs_key().as_slice(), MODULE_HASHES_KEY);
    map_slot_b256(module_hashes.as_slice(), &codehash)
}

fn member_slot(set_key: B256, member: Address) -> U256 {
    let by_address = derive_subspace_key(set_key.as_slice(), &[0]);
    map_slot_b256(by_address.as_slice(), &member.into_word())
}

fn with_member(test: PrecompileTest, set_key: B256, member: Address) -> PrecompileTest {
    test.storage(
        ARBOS_STATE_ADDRESS,
        map_slot(set_key.as_slice(), 0),
        U256::from(1),
    )
    .storage(
        ARBOS_STATE_ADDRESS,
        map_slot(set_key.as_slice(), 1),
        U256::from_be_bytes(member.into_word().0),
    )
    .storage(
        ARBOS_STATE_ADDRESS,
        member_slot(set_key, member),
        U256::from(1),
    )
}

fn activators_key() -> B256 {
    derive_subspace_key(programs_key().as_slice(), ACTIVATORS_KEY)
}

fn deactivators_key() -> B256 {
    derive_subspace_key(programs_key().as_slice(), DEACTIVATORS_KEY)
}

// The precompile sees the given ArbOS version, but the stored version stays at 61 because
// nitro-reth can't open ArbOS state above its supported version.
fn with_permissions(arbos_version: u64, caller: Address) -> PrecompileTest {
    let test = test_with(default_params(), arbos_version)
        .storage(
            ARBOS_STATE_ADDRESS,
            root_slot(VERSION_OFFSET),
            U256::from(ARBOS_VERSION_61),
        )
        .caller(caller)
        .gas(GAS_LIMIT);
    let test = with_member(test, activators_key(), ACTIVATOR);
    let test = with_member(test, deactivators_key(), DEACTIVATOR);
    let chain_owners = derive_subspace_key(ROOT_STORAGE_KEY, CHAIN_OWNER_SUBSPACE);
    test.storage(
        ARBOS_STATE_ADDRESS,
        member_slot(chain_owners, CHAIN_OWNER),
        U256::from(1),
    )
}

fn at_arbos_70(caller: Address) -> PrecompileTest {
    with_permissions(ARBOS_VERSION_70, caller)
}

fn with_program_code(test: PrecompileTest) -> (PrecompileTest, B256) {
    let code = Bytes::from_static(&[0xef, 0xf0, 0x00, 0x00]);
    let codehash = keccak256(&code);
    let test = test.account(
        PROGRAM,
        AccountInfo {
            code_hash: codehash,
            code: Some(Bytecode::new_raw(code)),
            ..Default::default()
        },
    );
    (test, codehash)
}

fn code_account(code: Vec<u8>) -> AccountInfo {
    let code = Bytes::from(code);
    AccountInfo {
        code_hash: keccak256(&code),
        code: Some(Bytecode::new_raw(code)),
        ..Default::default()
    }
}

fn activate_fragmented_program(
    arbos_version: u64,
    fragment_self_destructed: bool,
) -> PrecompileRun {
    let mut root = vec![0xef, 0xf0, 0x02, 0x00];
    root.extend_from_slice(&1u32.to_be_bytes());
    root.extend_from_slice(FRAGMENT.as_slice());
    let params = StylusParamsWord {
        max_wasm_size: 1,
        max_fragment_count: 1,
        ..default_params()
    };
    let test = with_permissions(arbos_version, ACTIVATOR)
        .storage(ARBOS_STATE_ADDRESS, params_slot(), params.pack())
        .account(PROGRAM, code_account(root))
        .account(FRAGMENT, code_account(vec![0xef, 0xf0, 0x01, 0x00]));
    let test = if fragment_self_destructed {
        test.self_destructed(FRAGMENT)
    } else {
        test
    };
    test.call(
        arbwasm,
        &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
    )
}

fn error_selector(signature: &str) -> [u8; 4] {
    keccak256(signature.as_bytes())[..4]
        .try_into()
        .expect("four bytes")
}

fn reverted_with(run: &PrecompileRun, signature: &str) -> bool {
    let out = run.assert_ok();
    out.is_revert() && out.bytes.len() >= 4 && out.bytes[..4] == error_selector(signature)
}

fn reverted_burning_all_gas(run: &PrecompileRun) -> bool {
    run.assert_ok().is_revert() && run.gas_used() == GAS_LIMIT
}

#[test]
fn activation_of_a_new_program_requires_an_activator() {
    let (test, _) = with_program_code(at_arbos_70(STRANGER));
    let run = test.call(
        arbwasm,
        &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
    );

    assert!(reverted_with(
        &run,
        "ProgramActivationNotPermitted(address)"
    ));
    // The arguments cost 3, opening the precompile 800, the code hash 2600, the params 100, the
    // program 800, the activators 800 and the two word error 6.
    assert_eq!(run.gas_used(), 5_109);
}

#[test]
fn activator_passes_the_activation_permission_check() {
    let (test, _) = with_program_code(at_arbos_70(ACTIVATOR));
    let run = test.call(
        arbwasm,
        &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
    );

    assert!(!reverted_with(
        &run,
        "ProgramActivationNotPermitted(address)"
    ));
}

#[test]
fn anyone_may_reactivate_a_live_program() {
    let now = 1_700_000_000;
    let (test, codehash) = with_program_code(at_arbos_70(STRANGER).block_timestamp(now));
    let test = test.storage(
        ARBOS_STATE_ADDRESS,
        program_data_slot(codehash),
        pack_program(default_params().version, 3, hours_since_start(now)),
    );
    let run = test.call(
        arbwasm,
        &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
    );

    assert!(reverted_with(&run, "ProgramUpToDate()"));
}

#[test]
fn anyone_may_reactivate_a_live_program_on_an_outdated_version() {
    let now = 1_700_000_000;
    let (test, codehash) = with_program_code(at_arbos_70(STRANGER).block_timestamp(now));
    let test = test.storage(
        ARBOS_STATE_ADDRESS,
        program_data_slot(codehash),
        pack_program(default_params().version - 1, 3, hours_since_start(now)),
    );
    let run = test.call(
        arbwasm,
        &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
    );

    let output = run.assert_ok();
    assert!(output.is_revert() && output.bytes.is_empty());
    assert_eq!(run.gas_used(), 1_665_171);
}

#[test]
fn reactivating_an_expired_program_requires_an_activator() {
    let now = 1_700_000_000;
    for activated_at in [0, hours_since_start(now) - 24 * 366] {
        let (test, codehash) = with_program_code(at_arbos_70(STRANGER).block_timestamp(now));
        let test = test.storage(
            ARBOS_STATE_ADDRESS,
            program_data_slot(codehash),
            pack_program(default_params().version, 3, activated_at),
        );
        let run = test.call(
            arbwasm,
            &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
        );

        assert!(
            reverted_with(&run, "ProgramActivationNotPermitted(address)"),
            "activated at hour {activated_at}"
        );
        assert_eq!(run.gas_used(), 5_109);
    }
}

#[test]
fn activation_before_arbos_70_needs_no_permission() {
    let (test, _) = with_program_code(
        test_with(default_params(), ARBOS_VERSION_61)
            .caller(STRANGER)
            .gas(10_000_000),
    );
    let run = test.call(
        arbwasm,
        &calldata("activateProgram(address)", &[word_address(PROGRAM)]),
    );

    assert!(!reverted_with(
        &run,
        "ProgramActivationNotPermitted(address)"
    ));
}

fn deactivation(test: PrecompileTest, program_word: U256) -> PrecompileRun {
    let codehash = B256::repeat_byte(0x55);
    test.storage(
        ARBOS_STATE_ADDRESS,
        program_data_slot(codehash),
        program_word,
    )
    .storage(
        ARBOS_STATE_ADDRESS,
        module_hash_slot(codehash),
        U256::from(7),
    )
    .call(
        arbwasm,
        &calldata("deactivateCodehash(bytes32)", &[codehash]),
    )
}

#[test]
fn deactivator_removes_a_program() {
    let codehash = B256::repeat_byte(0x55);
    let run = deactivation(at_arbos_70(DEACTIVATOR), pack_program(2, 3, 1));

    assert!(!run.assert_ok().is_revert());
    assert_eq!(
        run.storage(ARBOS_STATE_ADDRESS, program_data_slot(codehash)),
        U256::ZERO
    );
    assert_eq!(
        run.storage(ARBOS_STATE_ADDRESS, module_hash_slot(codehash)),
        U256::ZERO
    );
    // The arguments cost 3, opening the precompile 800, the deactivators 800, the program 800,
    // the event 1500, the module hash 800 and the two cleared slots 10,000.
    assert_eq!(run.gas_used(), 14_703);
}

#[test]
fn chain_owner_removes_a_program_without_being_a_deactivator() {
    let run = deactivation(at_arbos_70(CHAIN_OWNER), pack_program(2, 3, 1));

    assert!(!run.assert_ok().is_revert());
    // The deactivator check adds a chain owner read of 800.
    assert_eq!(run.gas_used(), 15_503);
}

#[test]
fn deactivating_a_cached_program_burns_its_init_cost() {
    let cached = U256::from(1) << 136;
    let run = deactivation(
        at_arbos_70(DEACTIVATOR),
        pack_program_full(2, 40, 0, 3, 1, 0) | cached,
    );

    assert!(!run.assert_ok().is_revert());
    assert_eq!(run.gas_used(), 14_703 + 40);
}

#[test]
fn deactivation_requires_a_deactivator_or_chain_owner() {
    let run = deactivation(at_arbos_70(STRANGER), pack_program(2, 3, 1));

    assert!(reverted_with(
        &run,
        "ProgramDeactivationNotPermitted(address)"
    ));
    // The arguments cost 3, opening the precompile 800, the deactivators 800, the chain owners
    // 800 and the two word error 6.
    assert_eq!(run.gas_used(), 2_409);
}

#[test]
fn deactivating_an_unactivated_program_reverts() {
    let run = deactivation(at_arbos_70(DEACTIVATOR), U256::ZERO);

    assert!(reverted_with(&run, "ProgramNotActivated()"));
    assert_eq!(run.gas_used(), 2_406);
}

#[test]
fn deactivation_rejects_a_static_call() {
    let program_word = pack_program(2, 3, 1);
    let run = deactivation(at_arbos_70(DEACTIVATOR).static_call(true), program_word);

    assert!(reverted_burning_all_gas(&run));
    assert_eq!(
        run.storage(
            ARBOS_STATE_ADDRESS,
            program_data_slot(B256::repeat_byte(0x55))
        ),
        program_word
    );
}

#[test]
fn permission_methods_are_inactive_before_arbos_70() {
    let run = deactivation(
        with_permissions(ARBOS_VERSION_61, DEACTIVATOR),
        pack_program(2, 3, 1),
    );
    assert!(reverted_burning_all_gas(&run));

    for input in [
        calldata("isActivator(address)", &[word_address(ACTIVATOR)]),
        calldata("allActivators()", &[]),
        calldata("isDeactivator(address)", &[word_address(DEACTIVATOR)]),
        calldata("allDeactivators()", &[]),
    ] {
        let run = with_permissions(ARBOS_VERSION_61, DEACTIVATOR).call(arbwasm, &input);
        assert!(reverted_burning_all_gas(&run));
    }
}

#[test]
fn is_activator_and_is_deactivator_report_membership() {
    let is_activator = |account| {
        at_arbos_70(STRANGER).call(
            arbwasm,
            &calldata("isActivator(address)", &[word_address(account)]),
        )
    };
    let run = is_activator(ACTIVATOR);
    assert_eq!(decode_u256(run.output()), U256::from(1));
    // The arguments cost 3, opening the precompile 800, the membership read 800 and the result 3.
    assert_eq!(run.gas_used(), 1_606);
    assert_eq!(decode_u256(is_activator(DEACTIVATOR).output()), U256::ZERO);

    let run = at_arbos_70(STRANGER).call(
        arbwasm,
        &calldata("isDeactivator(address)", &[word_address(DEACTIVATOR)]),
    );
    assert_eq!(decode_u256(run.output()), U256::from(1));
}

#[test]
fn all_activators_and_all_deactivators_list_members() {
    let run = at_arbos_70(STRANGER).call(arbwasm, &calldata("allActivators()", &[]));
    let out = run.output();
    assert_eq!(decode_word(out, 0), word_u64(32));
    assert_eq!(decode_word(out, 1), word_u64(1));
    assert_eq!(decode_word(out, 2), word_address(ACTIVATOR));
    // Opening the precompile costs 800, the size and one member 1,600 and the three word result 9.
    assert_eq!(run.gas_used(), 2_409);

    let run = at_arbos_70(STRANGER).call(arbwasm, &calldata("allDeactivators()", &[]));
    assert_eq!(decode_word(run.output(), 2), word_address(DEACTIVATOR));
}

#[test]
fn activation_rejects_a_root_with_a_self_destructed_fragment() {
    let run = activate_fragmented_program(ARBOS_VERSION_70, true);

    assert!(matches!(run.assert_err(), PrecompileFailure::Halt(_)));
}

#[test]
fn activation_reads_a_self_destructed_fragment_before_arbos_70() {
    for (arbos_version, fragment_self_destructed) in
        [(ARBOS_VERSION_61, true), (ARBOS_VERSION_70, false)]
    {
        let run = activate_fragmented_program(arbos_version, fragment_self_destructed);
        let output = run.assert_ok();

        assert!(output.is_revert() && output.bytes.is_empty());
        assert!(run.gas_used() < GAS_LIMIT, "ArbOS {arbos_version}");
    }
}
