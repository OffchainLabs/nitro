// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executes `arb-replay.wasm` — rewritten to the machine host ABI by
//! `arb-replay-abi` — under a JIT-style wasmer runner with *mocked*
//! `arbcompress`, `arbcrypto`, and `programs` imports. The mocks are only
//! consistent with each other (marker framing instead of real compression,
//! marker-prefixed keccak digests, a canned recovery pubkey), so the guest's
//! sections succeed only if every call crossed the import boundary — silently
//! reaching any real implementation would produce mismatched output. The mocks
//! also record the guest's arguments, pinning each ABI end to end.

#![cfg(not(target_family = "wasm"))]

use std::{collections::HashMap, env, path::PathBuf, process::Command, sync::Mutex};

use alloy_primitives::{Address, B256, hex};
// TEMPORARY (NIT-5968): goes with `exit_early.rs` and the mel tests below.
use arb_replay::exit_early::{
    END_GLOBAL_STATE_LEN, EndGlobalState, STANDIN_PAYLOAD_LEN, StandinPayload,
};
use caller_env::{
    ExecEnv, GuestPtr, MemAccess,
    wasip1_stub::host as wasi,
    wasmer_traits::{HasMemory, WasmerMem},
};
use nitro_brotli::{BrotliStatus, DEFAULT_WINDOW_SIZE, Dictionary};
use wasmer::{
    Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Memory, Module, RuntimeError, Store,
    imports,
};

/// Prefix the mock compressor frames its output with.
const MOCK_MARKER: &[u8] = b"MOCK";

#[derive(Default)]
struct RunnerEnv {
    memory: Option<Memory>,
    time: u64,
    rand_state: u32,
    stdout: Vec<u8>,
    compress_params: Option<(u32, u32, Dictionary)>,
    decompress_dictionary: Option<Dictionary>,
    activation: Option<ActivationCall>,
    requires_prepare: bool,
    program_requires_prepare: Option<[u8; 32]>,
    program_prepare: Option<PrepareCall>,
    fail_activation: bool,
    keccak_preimages: Vec<Vec<u8>>,
    ecrecover_calls: Vec<([u8; 32], [u8; 65])>,
    fail_ecrecovery: bool,
    create_stylus_config: Option<StylusConfigCall>,
    create_evm_data: Option<EvmDataCall>,
    new_program: Option<NewProgramCall>,
    start_program: Option<u32>,
    next_request: u32,
    done_status: u32,
    calls: Vec<Call>,
    wavmio: WavmioState,
}

/// `programs.activate_v2` arguments as recorded; in/out pointers by their inbound value.
#[derive(Debug, PartialEq)]
struct ActivationCall {
    wasm: Vec<u8>,
    codehash: [u8; 32],
    stylus_version: u32,
    arbos_version: u64,
    debug: u32,
    page_limit: u16,
    gas: u64,
    err_buf_len: u32,
}

/// `programs.program_prepare` arguments as recorded; wasm and both hashes copied out.
#[derive(Debug, PartialEq)]
struct PrepareCall {
    wasm: Vec<u8>,
    module_hash: [u8; 32],
    codehash: [u8; 32],
    max_wasm_size: u32,
    page_limit: u32,
    debug: u32,
    stylus_version: u32,
}

/// `programs.create_stylus_config` arguments as recorded.
#[derive(Debug, PartialEq)]
struct StylusConfigCall {
    version: u32,
    max_depth: u32,
    ink_price: u32,
    debug: u32,
}

/// `programs.create_evm_data_v3` arguments as recorded; pointed-to bytes copied out.
#[derive(Debug, PartialEq)]
struct EvmDataCall {
    arbos_version: u64,
    block_basefee: [u8; 32],
    chain_id: u64,
    block_coinbase: [u8; 20],
    block_gas_limit: u64,
    block_number: u64,
    block_timestamp: u64,
    contract_address: [u8; 20],
    module_hash: [u8; 32],
    msg_sender: [u8; 20],
    msg_value: [u8; 32],
    tx_gas_price: [u8; 32],
    tx_origin: [u8; 20],
    cached: u32,
    reentrant: u32,
    storage_cache_limit: u32,
}

/// `programs.new_program` arguments as recorded; pointed-to bytes copied out.
#[derive(Debug, PartialEq)]
struct NewProgramCall {
    module_hash: [u8; 32],
    calldata: Vec<u8>,
    config: u64,
    evm_data: u64,
    gas: u64,
}

/// `programs.set_response` arguments as recorded; both slices copied out.
#[derive(Debug, PartialEq)]
struct SetResponseCall {
    id: u32,
    gas: u64,
    result: Vec<u8>,
    raw_data: Vec<u8>,
}

/// One request-loop call as the guest made it, in order.
#[derive(Debug, PartialEq)]
enum Call {
    GetRequest(u32),
    GetRequestData(u32),
    SetResponse(SetResponseCall),
    SendResponse(u32),
    Pop,
}

/// Canned results the mock runner reports back through the out-pointers.
const MOCK_MODULE_HASH: [u8; 32] = [0x42; 32];
const MOCK_FOOTPRINT: u16 = 77;
const MOCK_ASM_ESTIMATE: u32 = 0xAABB_CCDD;
const MOCK_INIT_GAS: u16 = 0x1234;
const MOCK_CACHED_INIT_GAS: u16 = 0x0567;
const MOCK_ACTIVATION_GAS_COST: u64 = 12_345;
const MOCK_ACTIVATION_ERROR: &[u8] = b"mock activation rejection";
const MOCK_CONFIG_HANDLE: u64 = 0x1111_2222_3333_4444;
const MOCK_EVM_DATA_HANDLE: u64 = 0x5555_6666_7777_8888;
const MOCK_MODULE_INDEX: u32 = 7;
const MOCK_REQUEST_ID: u32 = 0x10001;
const MOCK_REQUEST_TYPE: u32 = 0x1000_0003;
const MOCK_REQUEST_LEN: u32 = 96;
const MOCK_REQUEST_DATA: [u8; MOCK_REQUEST_LEN as usize] = [0x5a; MOCK_REQUEST_LEN as usize];
const MOCK_SYSTEM_ERROR_STATUS: u32 = 7;
const MOCK_UNKNOWN_STATUS: u32 = 42;
const MOCK_GAS_LEFT: u64 = 0x1234_5678;
const MOCK_OUTS: &[u8] = b"arb-replay program output";
/// The `programs` imports Go declares (`arbos/programs/wasm.go`, `wasm_api.go`).
const GO_PROGRAMS_IMPORTS: [&str; 12] = [
    "activate_v2",
    "create_evm_data_v3",
    "create_stylus_config",
    "get_request",
    "get_request_data",
    "new_program",
    "pop",
    "program_prepare",
    "program_requires_prepare",
    "send_response",
    "set_response",
    "start_program",
];

/// The canned public key the ecrecovery mock always answers with.
fn mock_pubkey() -> [u8; 65] {
    let mut pubkey = [0x42; 65];
    pubkey[0] = 0x04; // SEC1 uncompressed tag
    pubkey
}

/// The keccak mock's answer: deterministically wrong (marker-prefixed), so a
/// guest digest matching it can only have come from the host.
fn marked_keccak(preimage: &[u8]) -> B256 {
    alloy_primitives::keccak256([MOCK_MARKER, preimage].concat())
}

/// Mock `arbcrypto.keccak256`: records the preimage, answers marked.
fn mock_keccak256(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    in_buf_ptr: GuestPtr,
    in_buf_len: u32,
    out_buf_ptr: GuestPtr,
) {
    let (data, store) = ctx.data_and_store_mut();
    let mut mem = WasmerMem::new(data.memory(), store);
    let preimage = mem.read_slice(in_buf_ptr, in_buf_len as usize);
    mem.write_slice(out_buf_ptr, marked_keccak(&preimage).as_slice());
    data.keccak_preimages.push(preimage);
}

/// Mock `arbcrypto.ecrecovery`: records the arguments (pinning the 32/65-byte
/// ABI), then answers with the canned pubkey — or the RecoveryFailed status.
fn mock_ecrecovery(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    hash_ptr: GuestPtr,
    hash_len: u32,
    sig_ptr: GuestPtr,
    sig_len: u32,
    pub_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let fail = data.fail_ecrecovery;
    let mut mem = WasmerMem::new(data.memory(), store);
    assert_eq!(hash_len, 32, "guest passed a non-standard hash length");
    assert_eq!(sig_len, 65, "guest passed a non-standard sig length");
    data.ecrecover_calls
        .push((mem.read_fixed(hash_ptr), mem.read_fixed(sig_ptr)));
    if fail {
        return 4; // RecoveryFailed
    }
    mem.write_slice(pub_ptr, &mock_pubkey());
    0 // success
}

/// Mock `programs.activate_v2`: records every argument and writes distinctive
/// values through each out-pointer, so the guest's echo pins the whole ABI.
#[allow(clippy::too_many_arguments)]
fn mock_activate_v2(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    wasm_ptr: GuestPtr,
    wasm_size: u32,
    pages_ptr: GuestPtr,
    asm_estimate_ptr: GuestPtr,
    init_gas_ptr: GuestPtr,
    cached_init_gas_ptr: GuestPtr,
    stylus_version: u32,
    arbos_version: u64,
    debug: u32,
    codehash: GuestPtr,
    module_hash_ptr: GuestPtr,
    gas_ptr: GuestPtr,
    err_buf: GuestPtr,
    err_buf_len: u32,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let fail = data.fail_activation;
    let mut mem = WasmerMem::new(data.memory(), store);

    let gas = mem.read_u64(gas_ptr);
    data.activation = Some(ActivationCall {
        wasm: mem.read_slice(wasm_ptr, wasm_size as usize),
        codehash: mem.read_fixed(codehash),
        stylus_version,
        arbos_version,
        debug,
        page_limit: mem.read_u16(pages_ptr),
        gas,
        err_buf_len,
    });

    if fail {
        assert!(MOCK_ACTIVATION_ERROR.len() as u32 <= err_buf_len);
        mem.write_slice(err_buf, MOCK_ACTIVATION_ERROR);
        mem.write_u64(gas_ptr, 0);
        mem.write_u16(pages_ptr, 0);
        mem.write_u32(asm_estimate_ptr, 0);
        mem.write_u16(init_gas_ptr, 0);
        mem.write_u16(cached_init_gas_ptr, 0);
        mem.write_slice(module_hash_ptr, &[0u8; 32]);
        return MOCK_ACTIVATION_ERROR.len() as u32;
    }

    mem.write_u16(pages_ptr, MOCK_FOOTPRINT);
    mem.write_u32(asm_estimate_ptr, MOCK_ASM_ESTIMATE);
    mem.write_u16(init_gas_ptr, MOCK_INIT_GAS);
    mem.write_u16(cached_init_gas_ptr, MOCK_CACHED_INIT_GAS);
    mem.write_slice(module_hash_ptr, &MOCK_MODULE_HASH);
    mem.write_u64(gas_ptr, gas - MOCK_ACTIVATION_GAS_COST);
    0 // success
}

/// Mock `programs.program_requires_prepare`: records the module hash, answers per scenario.
fn mock_program_requires_prepare(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    module_hash_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    data.program_requires_prepare = Some(mem.read_fixed(module_hash_ptr));
    u32::from(data.requires_prepare)
}

/// Mock `programs.program_prepare`: records every argument.
#[allow(clippy::too_many_arguments)]
fn mock_program_prepare(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    wasm_ptr: GuestPtr,
    wasm_len: u64,
    module_hash_ptr: GuestPtr,
    codehash_ptr: GuestPtr,
    max_wasm_size: u32,
    page_limit: u32,
    debug: u32,
    stylus_version: u32,
) {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    data.program_prepare = Some(PrepareCall {
        wasm: mem.read_slice(wasm_ptr, wasm_len as usize),
        module_hash: mem.read_fixed(module_hash_ptr),
        codehash: mem.read_fixed(codehash_ptr),
        max_wasm_size,
        page_limit,
        debug,
        stylus_version,
    });
}

/// Mock `programs.create_stylus_config`: records every argument and hands back a fixed handle.
fn mock_create_stylus_config(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    version: u32,
    max_depth: u32,
    ink_price: u32,
    debug: u32,
) -> u64 {
    ctx.data_mut().create_stylus_config = Some(StylusConfigCall {
        version,
        max_depth,
        ink_price,
        debug,
    });
    MOCK_CONFIG_HANDLE
}

/// Mock `programs.create_evm_data_v3`: records every argument and hands back a fixed handle.
#[allow(clippy::too_many_arguments)]
fn mock_create_evm_data_v3(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    arbos_version: u64,
    block_basefee_ptr: GuestPtr,
    chain_id: u64,
    block_coinbase_ptr: GuestPtr,
    block_gas_limit: u64,
    block_number: u64,
    block_timestamp: u64,
    contract_address_ptr: GuestPtr,
    module_hash_ptr: GuestPtr,
    msg_sender_ptr: GuestPtr,
    msg_value_ptr: GuestPtr,
    tx_gas_price_ptr: GuestPtr,
    tx_origin_ptr: GuestPtr,
    cached: u32,
    reentrant: u32,
    storage_cache_limit: u32,
) -> u64 {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    data.create_evm_data = Some(EvmDataCall {
        arbos_version,
        block_basefee: mem.read_fixed(block_basefee_ptr),
        chain_id,
        block_coinbase: mem.read_fixed(block_coinbase_ptr),
        block_gas_limit,
        block_number,
        block_timestamp,
        contract_address: mem.read_fixed(contract_address_ptr),
        module_hash: mem.read_fixed(module_hash_ptr),
        msg_sender: mem.read_fixed(msg_sender_ptr),
        msg_value: mem.read_fixed(msg_value_ptr),
        tx_gas_price: mem.read_fixed(tx_gas_price_ptr),
        tx_origin: mem.read_fixed(tx_origin_ptr),
        cached,
        reentrant,
        storage_cache_limit,
    });
    MOCK_EVM_DATA_HANDLE
}

/// Mock `programs.new_program`: records every argument and hands back a fixed module index.
fn mock_new_program(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    module_hash_ptr: GuestPtr,
    calldata_ptr: GuestPtr,
    calldata_len: u32,
    config: u64,
    evm_data: u64,
    gas: u64,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    data.new_program = Some(NewProgramCall {
        module_hash: mem.read_fixed(module_hash_ptr),
        calldata: mem.read_slice(calldata_ptr, calldata_len as usize),
        config,
        evm_data,
        gas,
    });
    MOCK_MODULE_INDEX
}

/// Panics like the runner when `id` is not the request it issued last.
fn expect_id(data: &RunnerEnv, id: u32) {
    let issued = MOCK_REQUEST_ID + data.next_request;
    assert_eq!(
        id, issued,
        "guest used request id {id}, runner issued {issued}"
    );
}

/// The scripted session: one `SetTransientBytes32` request, then the done frame carrying the
/// scenario's status.
fn scripted_request(data: &RunnerEnv, id: u32) -> (u32, Vec<u8>) {
    expect_id(data, id);
    match data.next_request {
        0 => (MOCK_REQUEST_TYPE, MOCK_REQUEST_DATA.to_vec()),
        1 => (
            data.done_status,
            [MOCK_GAS_LEFT.to_be_bytes().as_slice(), MOCK_OUTS].concat(),
        ),
        n => panic!("guest asked for request {n} after the program was done"),
    }
}

/// Mock `programs.start_program`: records the module and hands back the first request id.
fn mock_start_program(mut ctx: FunctionEnvMut<RunnerEnv>, module: u32) -> u32 {
    ctx.data_mut().start_program = Some(module);
    MOCK_REQUEST_ID
}

/// Mock `programs.get_request`: logs the call, writes the scripted length, hands back the type.
fn mock_get_request(mut ctx: FunctionEnvMut<RunnerEnv>, id: u32, len_ptr: GuestPtr) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    data.calls.push(Call::GetRequest(id));
    let (req_type, payload) = scripted_request(data, id);
    let mut mem = WasmerMem::new(data.memory(), store);
    mem.write_u32(len_ptr, payload.len() as u32);
    req_type
}

/// Mock `programs.get_request_data`: logs the call and writes the scripted payload.
fn mock_get_request_data(mut ctx: FunctionEnvMut<RunnerEnv>, id: u32, data_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    data.calls.push(Call::GetRequestData(id));
    let (_, payload) = scripted_request(data, id);
    let mut mem = WasmerMem::new(data.memory(), store);
    mem.write_slice(data_ptr, &payload);
}

/// Mock `programs.set_response`: logs the call with every argument.
fn mock_set_response(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    id: u32,
    gas: u64,
    result_ptr: GuestPtr,
    result_len: u32,
    raw_data_ptr: GuestPtr,
    raw_data_len: u32,
) {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    data.calls.push(Call::SetResponse(SetResponseCall {
        id,
        gas,
        result: mem.read_slice(result_ptr, result_len as usize),
        raw_data: mem.read_slice(raw_data_ptr, raw_data_len as usize),
    }));
}

/// Mock `programs.send_response`: logs the call, advances the script, hands back the next id.
fn mock_send_response(mut ctx: FunctionEnvMut<RunnerEnv>, id: u32) -> u32 {
    let data = ctx.data_mut();
    data.calls.push(Call::SendResponse(id));
    expect_id(data, id);
    data.next_request += 1;
    MOCK_REQUEST_ID + data.next_request
}

/// Mock `programs.pop`: logs the call.
fn mock_pop(mut ctx: FunctionEnvMut<RunnerEnv>) {
    ctx.data_mut().calls.push(Call::Pop);
}

impl HasMemory for RunnerEnv {
    fn memory(&self) -> Memory {
        self.memory.clone().expect("memory not set in RunnerEnv")
    }
}

impl ExecEnv for RunnerEnv {
    fn advance_time(&mut self, ns: u64) {
        self.time += ns;
    }

    fn get_time(&self) -> u64 {
        self.time
    }

    fn next_rand_u32(&mut self) -> u32 {
        self.rand_state = self.rand_state.wrapping_add(1);
        self.rand_state
    }

    fn print_string(&mut self, bytes: &[u8]) {
        self.stdout.extend_from_slice(bytes);
    }
}

/// Writes `data` to the guest's output buffer, honoring the in/out length pointer.
fn write_output(mem: &mut WasmerMem, out_buf_ptr: GuestPtr, out_len_ptr: GuestPtr, data: &[u8]) {
    let capacity = mem.read_u32(out_len_ptr);
    assert!(
        data.len() as u32 <= capacity,
        "guest output buffer too small: {} > {capacity}",
        data.len()
    );
    mem.write_slice(out_buf_ptr, data);
    mem.write_u32(out_len_ptr, data.len() as u32);
}

/// Mock `arbcompress.brotli_compress`: frames the input as `MOCK + input`.
#[allow(clippy::too_many_arguments)]
fn mock_compress(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    in_buf_ptr: GuestPtr,
    in_buf_len: u32,
    out_buf_ptr: GuestPtr,
    out_len_ptr: GuestPtr,
    level: u32,
    window_size: u32,
    dictionary: Dictionary,
) -> BrotliStatus {
    let (data, store) = ctx.data_and_store_mut();
    data.compress_params = Some((level, window_size, dictionary));
    let mut mem = WasmerMem::new(data.memory(), store);

    let input = mem.read_slice(in_buf_ptr, in_buf_len as usize);
    let framed = [MOCK_MARKER, &input].concat();
    write_output(&mut mem, out_buf_ptr, out_len_ptr, &framed);
    BrotliStatus::Success
}

/// Mock `arbcompress.brotli_decompress`: strips the `MOCK` frame.
fn mock_decompress(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    in_buf_ptr: GuestPtr,
    in_buf_len: u32,
    out_buf_ptr: GuestPtr,
    out_len_ptr: GuestPtr,
    dictionary: Dictionary,
) -> BrotliStatus {
    let (data, store) = ctx.data_and_store_mut();
    data.decompress_dictionary = Some(dictionary);
    let mut mem = WasmerMem::new(data.memory(), store);

    let input = mem.read_slice(in_buf_ptr, in_buf_len as usize);
    let payload = input
        .strip_prefix(MOCK_MARKER)
        .expect("guest passed data the mock compressor did not produce");
    write_output(&mut mem, out_buf_ptr, out_len_ptr, payload);
    BrotliStatus::Success
}

/// State the wavmio mocks serve, with distinctive values (disjoint from the
/// guest's `WAVMIO_PARAMS` fills) so misrouted registers can't false-pass.
const SERVED_LAST_BLOCK: [u8; 32] = [0x60; 32];
const SERVED_INBOX_POS: u64 = 13;
const SERVED_POS_WITHIN: u64 = 100;
/// Truthy but not 1: pins the guest's `!= 0` decode.
const CERT_RESPONSE: u32 = 2;

/// 70 bytes: two full chunks and a short third (32 + 32 + 6) — pins the loop.
fn served_seq_msg() -> Vec<u8> {
    (0..70).map(|i| i as u8).collect()
}

/// 64 bytes: the final chunk is empty, pinning the exact-boundary case.
fn served_delayed_msg() -> Vec<u8> {
    (0..64).map(|i| 0xFF - i as u8).collect()
}

/// 33 bytes: one full chunk plus one byte.
fn served_preimage() -> Vec<u8> {
    (0..33).map(|i| 0x80 + i as u8).collect()
}

/// A u64 global-state access, in call order — the guest's `advance_inbox_message`
/// must show up as Get(0) immediately followed by Set(0, n + 1).
#[derive(Debug, PartialEq)]
enum U64Op {
    Get(u32),
    Set(u32, u64),
}

/// Everything the guest did to the `wavmio` namespace, for ABI pinning.
struct WavmioState {
    inbox_pos: u64,
    pos_within: u64,
    bytes32_reads: Vec<u32>,
    bytes32_writes: Vec<(u32, [u8; 32])>,
    u64_ops: Vec<U64Op>,
    seq_reads: Vec<(u64, u32)>,
    delayed_reads: Vec<(u64, u32)>,
    preimage_reads: Vec<(u32, [u8; 32], u32)>,
    cert_checks: Vec<(u32, [u8; 32])>,
    hook_fires: u32,
    hook_fired_first: bool,
    /// The two parent-chain inputs, each with how often the guest asked.
    target_block_hash: [u8; 32],
    parent_chain_reads: u32,
    mel_config_address: [u8; 32],
    mel_config_reads: u32,
    /// Preimages served by key; once any are set a miss panics, as the host traps.
    preimages: HashMap<[u8; 32], Vec<u8>>,
}

impl Default for WavmioState {
    fn default() -> Self {
        Self {
            inbox_pos: SERVED_INBOX_POS,
            pos_within: SERVED_POS_WITHIN,
            bytes32_reads: vec![],
            bytes32_writes: vec![],
            u64_ops: vec![],
            seq_reads: vec![],
            delayed_reads: vec![],
            preimage_reads: vec![],
            cert_checks: vec![],
            hook_fires: 0,
            hook_fired_first: false,
            target_block_hash: [0; 32],
            parent_chain_reads: 0,
            mel_config_address: [0; 32],
            mel_config_reads: 0,
            preimages: HashMap::new(),
        }
    }
}

fn mock_get_bytes32(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.bytes32_reads.push(idx);
    assert_eq!(idx, 0, "guest read an unexpected bytes32 register");
    let mut mem = WasmerMem::new(data.memory(), store);
    mem.write_slice(out_ptr, &SERVED_LAST_BLOCK);
}

fn mock_set_bytes32(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, src_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    let val = WasmerMem::new(data.memory(), store).read_fixed(src_ptr);
    data.wavmio.bytes32_writes.push((idx, val));
}

fn mock_get_u64(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32) -> u64 {
    let w = &mut ctx.data_mut().wavmio;
    w.u64_ops.push(U64Op::Get(idx));
    match idx {
        0 => w.inbox_pos,
        1 => w.pos_within,
        _ => panic!("guest read unknown u64 register {idx}"),
    }
}

fn mock_set_u64(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, val: u64) {
    let w = &mut ctx.data_mut().wavmio;
    w.u64_ops.push(U64Op::Set(idx, val));
    match idx {
        0 => w.inbox_pos = val,
        1 => w.pos_within = val,
        _ => panic!("guest wrote unknown u64 register {idx}"),
    }
}

fn mock_read_inbox(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    msg_num: u64,
    offset: u32,
    out_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.seq_reads.push((msg_num, offset));
    write_chunk(
        &mut WasmerMem::new(data.memory(), store),
        &served_seq_msg(),
        offset,
        out_ptr,
    )
}

fn mock_read_delayed(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    seq_num: u64,
    offset: u32,
    out_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.delayed_reads.push((seq_num, offset));
    write_chunk(
        &mut WasmerMem::new(data.memory(), store),
        &served_delayed_msg(),
        offset,
        out_ptr,
    )
}

fn mock_resolve_preimage(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    ty: u32,
    hash_ptr: GuestPtr,
    offset: u32,
    out_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let mut mem = WasmerMem::new(data.memory(), store);
    let hash = mem.read_fixed(hash_ptr);
    data.wavmio.preimage_reads.push((ty, hash, offset));
    let served = if data.wavmio.preimages.is_empty() {
        served_preimage()
    } else {
        data.wavmio
            .preimages
            .get(&hash)
            .cloned()
            .unwrap_or_else(|| {
                panic!(
                    "guest resolved a preimage the runner does not serve: {}",
                    hex::encode(hash)
                )
            })
    };
    write_chunk(&mut mem, &served, offset, out_ptr)
}

fn mock_validate_certificate(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    ty: u32,
    hash_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let hash = WasmerMem::new(data.memory(), store).read_fixed(hash_ptr);
    data.wavmio.cert_checks.push((ty, hash));
    CERT_RESPONSE
}

fn mock_get_end_parent_chain_block_hash(mut ctx: FunctionEnvMut<RunnerEnv>, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.parent_chain_reads += 1;
    let hash = data.wavmio.target_block_hash;
    WasmerMem::new(data.memory(), store).write_slice(out_ptr, &hash);
}

fn mock_get_mel_config_address(mut ctx: FunctionEnvMut<RunnerEnv>, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.mel_config_reads += 1;
    let word = data.wavmio.mel_config_address;
    WasmerMem::new(data.memory(), store).write_slice(out_ptr, &word);
}

fn mock_before_first_io(mut ctx: FunctionEnvMut<RunnerEnv>) {
    let w = &mut ctx.data_mut().wavmio;
    if w.hook_fires == 0 {
        w.hook_fired_first = w.parent_chain_reads == 0
            && w.mel_config_reads == 0
            && w.bytes32_reads.is_empty()
            && w.bytes32_writes.is_empty()
            && w.u64_ops.is_empty()
            && w.seq_reads.is_empty()
            && w.delayed_reads.is_empty()
            && w.preimage_reads.is_empty()
            && w.cert_checks.is_empty();
    }
    w.hook_fires += 1;
}

/// Serves up to 32 bytes of `data` at `offset`; the short chunk ends the guest's read loop.
fn write_chunk(mem: &mut WasmerMem, data: &[u8], offset: u32, out_ptr: GuestPtr) -> u32 {
    let offset = offset as usize;
    let chunk = data
        .get(offset..data.len().min(offset + 32))
        .expect("guest read past served data");
    mem.write_slice(out_ptr, chunk);
    chunk.len() as u32
}

/// Extracts `(in, out)` from the guest's "(<in> -> <out> bytes)" report.
fn parse_sizes(stdout: &str) -> (usize, usize) {
    let (_, tail) = stdout.split_once('(').expect("no sizes in guest output");
    let (in_len, tail) = tail.split_once(" -> ").expect("malformed size report");
    let (out_len, _) = tail.split_once(" bytes").expect("malformed size report");
    (in_len.parse().unwrap(), out_len.parse().unwrap())
}

/// Builds `arb-replay.wasm` in release mode (the profile we ship) with the given
/// features and returns its bytes. Every feature set lands on the same artifact
/// path, so build-and-read is serialized across tests.
fn build_wasm(features: &[&str]) -> Vec<u8> {
    static BUILD: Mutex<()> = Mutex::new(());
    let _serialized = BUILD
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());

    let manifest_dir = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let workspace_root = manifest_dir.parent().unwrap().parent().unwrap();
    let features = features.join(",");
    let mut cargo = Command::new(env::var("CARGO").unwrap_or_else(|_| "cargo".into()));
    cargo.args([
        "build",
        "-p",
        "arb-replay",
        "--release",
        "--target",
        "wasm32-wasip1",
    ]);
    if !features.is_empty() {
        cargo.args(["--features", &features]);
    }
    let status = cargo
        .current_dir(workspace_root)
        .status()
        .expect("failed to spawn cargo");
    assert!(status.success(), "wasm build failed");

    let target_dir = env::var_os("CARGO_TARGET_DIR")
        .map(PathBuf::from)
        .unwrap_or_else(|| workspace_root.join("target"));
    let built = target_dir.join("wasm32-wasip1/release/arb-replay.wasm");

    // Apply the machine host ABI (vm_hooks rename + import-table validation) —
    // the same transform the machine build pipeline runs on this artifact.
    let wasm = std::fs::read(&built).expect("read arb-replay.wasm");
    arb_replay_abi::apply_host_abi(&wasm).expect("apply host ABI")
}

/// Binds everything the module imports: the mocked `arbcompress` pair plus
/// the stubbed WASI namespace with a runner-specific `proc_exit`.
fn build_imports(store: &mut Store, func_env: &FunctionEnv<RunnerEnv>) -> Imports {
    macro_rules! func {
        ($func:expr) => {
            Function::new_typed_with_env(store, func_env, $func)
        };
    }
    let mut imports = imports! {
        "arbcompress" => {
            "brotli_compress" => func!(mock_compress),
            "brotli_decompress" => func!(mock_decompress),
        },
        "arbcrypto" => {
            "keccak256" => func!(mock_keccak256),
            "ecrecovery" => func!(mock_ecrecovery),
        },
        "programs" => {
            "activate_v2" => func!(mock_activate_v2),
            "program_requires_prepare" => func!(mock_program_requires_prepare),
            "program_prepare" => func!(mock_program_prepare),
            "create_stylus_config" => func!(mock_create_stylus_config),
            "create_evm_data_v3" => func!(mock_create_evm_data_v3),
            "new_program" => func!(mock_new_program),
            "start_program" => func!(mock_start_program),
            "get_request" => func!(mock_get_request),
            "get_request_data" => func!(mock_get_request_data),
            "set_response" => func!(mock_set_response),
            "send_response" => func!(mock_send_response),
            "pop" => func!(mock_pop),
        },
        "hooks" => {
            "beforeFirstIO" => func!(mock_before_first_io),
        },
        "wavmio" => {
            "getGlobalStateBytes32" => func!(mock_get_bytes32),
            "setGlobalStateBytes32" => func!(mock_set_bytes32),
            "getGlobalStateU64" => func!(mock_get_u64),
            "setGlobalStateU64" => func!(mock_set_u64),
            "getEndParentChainBlockHash" => func!(mock_get_end_parent_chain_block_hash),
            "getMelConfigAddress" => func!(mock_get_mel_config_address),
            "readInboxMessage" => func!(mock_read_inbox),
            "readDelayedInboxMessage" => func!(mock_read_delayed),
            "resolveTypedPreimage" => func!(mock_resolve_preimage),
            "validateCertificate" => func!(mock_validate_certificate),
        },
    };
    let mut wasi_ns = wasi::exports(store, func_env);
    wasi_ns.insert(
        "proc_exit",
        func!(|_: FunctionEnvMut<RunnerEnv>, code: u32| {
            Err::<(), _>(RuntimeError::new(format!("proc_exit({code})")))
        }),
    );
    imports.register_namespace("wasi_snapshot_preview1", wasi_ns);
    imports
}

/// Compiles the module, resolves its imports, and wires the exported memory
/// back into the runner env so host functions can reach guest memory.
fn instantiate_guest(
    store: &mut Store,
    wasm: &[u8],
    func_env: &FunctionEnv<RunnerEnv>,
) -> Instance {
    let module = Module::new(store, wasm).expect("compile module");
    let imports = build_imports(store, func_env);
    let instance = Instance::new(store, &module, &imports).expect("instantiate");

    let memory = instance
        .exports
        .get_memory("memory")
        .expect("exported memory")
        .clone();
    func_env.as_mut(store).memory = Some(memory);
    instance
}

/// Runs the guest's entrypoint to completion.
fn run_guest(store: &mut Store, instance: &Instance) -> Result<(), RuntimeError> {
    let start = instance
        .exports
        .get_typed_function::<(), ()>(store, "_start")
        .expect("_start export");
    start.call(store)
}

/// Returns everything the guest printed.
fn guest_stdout(store: &Store, func_env: &FunctionEnv<RunnerEnv>) -> String {
    String::from_utf8(func_env.as_ref(store).stdout.clone()).expect("utf8 stdout")
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_routes_brotli_through_the_runner_imports() {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, RunnerEnv::default());

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("wasm execution");

    let stdout = guest_stdout(&store, &func_env);
    let env = func_env.as_ref(&store);

    // The guest prints "(<in> -> <out> bytes)". The mock's framing makes
    // out == in + marker exactly — a size real brotli cannot hit on the guest's
    // repetitive payload, so this proves whose output the guest saw.
    let (in_len, out_len) = parse_sizes(&stdout);
    assert!(
        stdout.contains("arb-replay brotli round-trip: ok"),
        "unexpected wasm output: {stdout:?}"
    );
    assert_eq!(
        out_len,
        in_len + MOCK_MARKER.len(),
        "guest did not see the mock's output: {stdout:?}"
    );
    assert_eq!(
        env.compress_params,
        Some((11, DEFAULT_WINDOW_SIZE, Dictionary::Empty)),
        "guest passed unexpected compress arguments"
    );
    assert_eq!(env.decompress_dictionary, Some(Dictionary::Empty));

    // The activation section pins the `programs.activate_v2` ABI: the recorded
    // arguments prove the ordering the guest marshaled, and the echoed line
    // proves each out-pointer landed in the right field.
    assert_eq!(
        env.activation,
        Some(ActivationCall {
            wasm: wat::parse_str(arb_replay::programs::ACTIVATE_FIXTURE_WAT)
                .expect("compile fixture wat"),
            codehash: arb_replay::programs::ACTIVATION_PARAMS.codehash,
            stylus_version: u32::from(arb_replay::programs::ACTIVATION_PARAMS.stylus_version),
            arbos_version: arb_replay::programs::ACTIVATION_PARAMS.arbos_version,
            debug: u32::from(arb_replay::programs::ACTIVATION_PARAMS.debug),
            page_limit: arb_replay::programs::ACTIVATION_PARAMS.page_limit,
            gas: arb_replay::programs::ACTIVATION_PARAMS.gas,
            err_buf_len: 1024,
        }),
        "guest passed unexpected activation arguments"
    );
    let expected = format!(
        "arb-replay stylus activation: ok (module 0x{}, footprint {MOCK_FOOTPRINT}, init {MOCK_INIT_GAS}, cached {MOCK_CACHED_INIT_GAS}, asm {MOCK_ASM_ESTIMATE}, gas left {})",
        "42".repeat(32),
        arb_replay::programs::ACTIVATION_PARAMS.gas - MOCK_ACTIVATION_GAS_COST,
    );
    assert!(
        stdout.contains(&expected),
        "activation echo mismatch: {stdout:?}"
    );

    // Keccak: the printed digest must equal the mock's marked answer (proving
    // the guest surfaced the host's result, not an in-wasm hash), and the
    // recorded preimage pins the argument bytes.
    let expected_digest = marked_keccak(arb_replay::arbcrypto::KECCAK_PAYLOAD);
    assert!(
        stdout.contains(&format!(
            "arb-replay keccak256: ok (digest {expected_digest})"
        )),
        "keccak digest is not the mock's marked answer: {stdout:?}"
    );
    assert!(
        env.keccak_preimages
            .contains(&arb_replay::arbcrypto::KECCAK_PAYLOAD.to_vec()),
        "keccak payload preimage not recorded: {:?}",
        env.keccak_preimages
    );

    // Ecrecovery: the recorded call pins the r ‖ s ‖ parity signature layout,
    // and the printed signer must be the canned pubkey's address — derived
    // through the same marked keccak, which also proves the provider's address
    // derivation used the host.
    let f = &arb_replay::arbcrypto::ECRECOVER_FIXTURE;
    let mut expected_sig = [0u8; 65];
    expected_sig[..32].copy_from_slice(f.r.as_slice());
    expected_sig[32..64].copy_from_slice(f.s.as_slice());
    expected_sig[64] = f.odd_y_parity as u8;
    assert_eq!(
        env.ecrecover_calls,
        vec![(f.hash.0, expected_sig)],
        "guest passed unexpected ecrecovery arguments"
    );
    assert!(
        env.keccak_preimages.contains(&mock_pubkey()[1..].to_vec()),
        "address derivation did not hash the host's pubkey: {:?}",
        env.keccak_preimages
    );
    let expected_signer = Address::from_slice(&marked_keccak(&mock_pubkey()[1..])[12..]);
    assert!(
        stdout.contains(&format!(
            "arb-replay ecrecovery: ok (signer {expected_signer})"
        )),
        "ecrecovery signer mismatch: {stdout:?}"
    );

    // The programs section pins every `programs` import's ABI and CallProgramLoop's call sequence.
    let params = arb_replay::programs::NEW_PROGRAM_PARAMS;
    assert_eq!(
        env.program_requires_prepare,
        Some(params.module_hash),
        "guest asked about preparing a module other than the fixture"
    );
    assert!(
        env.program_prepare.is_none(),
        "guest prepared although the runner said no"
    );
    let program_params = arb_replay::programs::PROGRAM_PARAMS;
    assert_eq!(
        env.create_stylus_config,
        Some(StylusConfigCall {
            version: u32::from(program_params.version),
            max_depth: program_params.max_depth,
            ink_price: program_params.ink_price,
            debug: u32::from(program_params.debug_mode),
        }),
        "guest passed unexpected create_stylus_config arguments"
    );
    let evm_data = arb_replay::programs::EVM_DATA;
    assert_eq!(
        env.create_evm_data,
        Some(EvmDataCall {
            arbos_version: evm_data.arbos_version,
            block_basefee: evm_data.block_basefee.0,
            chain_id: evm_data.chain_id,
            block_coinbase: evm_data.block_coinbase.into_array(),
            block_gas_limit: evm_data.block_gas_limit,
            block_number: evm_data.block_number,
            block_timestamp: evm_data.block_timestamp,
            contract_address: evm_data.contract_address.into_array(),
            module_hash: evm_data.module_hash.0,
            msg_sender: evm_data.msg_sender.into_array(),
            msg_value: evm_data.msg_value.0,
            tx_gas_price: evm_data.tx_gas_price.0,
            tx_origin: evm_data.tx_origin.into_array(),
            cached: u32::from(evm_data.cached),
            reentrant: evm_data.reentrant,
            storage_cache_limit: evm_data.storage_cache_limit,
        }),
        "guest passed unexpected create_evm_data_v3 arguments"
    );
    assert_eq!(
        env.new_program,
        Some(NewProgramCall {
            module_hash: params.module_hash,
            calldata: params.calldata.to_vec(),
            config: MOCK_CONFIG_HANDLE,
            evm_data: MOCK_EVM_DATA_HANDLE,
            gas: params.gas,
        }),
        "guest passed unexpected new_program arguments"
    );
    assert_eq!(
        env.start_program,
        Some(MOCK_MODULE_INDEX),
        "guest started a module other than the one new_program returned"
    );
    let first = MOCK_REQUEST_ID;
    let done = MOCK_REQUEST_ID + 1;
    let response = arb_replay::programs::SET_RESPONSE_PARAMS;
    assert_eq!(
        env.calls,
        [
            Call::GetRequest(first),
            Call::GetRequestData(first),
            Call::SetResponse(SetResponseCall {
                id: first,
                gas: response.gas,
                result: response.result.to_vec(),
                raw_data: response.raw_data.to_vec(),
            }),
            Call::SendResponse(first),
            Call::GetRequest(done),
            Call::GetRequestData(done),
            Call::Pop,
        ],
        "guest's request loop deviates from CallProgramLoop"
    );
    assert!(
        stdout.contains(&format!(
            "arb-replay stylus request: SetTransientBytes32 {}",
            hex::encode(MOCK_REQUEST_DATA),
        )),
        "request echo mismatch: {stdout:?}"
    );
    assert!(
        stdout.contains(&format!(
            "arb-replay stylus program: ok (gas left {MOCK_GAS_LEFT}, status 0, output {})",
            hex::encode(MOCK_OUTS),
        )),
        "program echo mismatch: {stdout:?}"
    );

    // The wavmio section: the recorder pins the wire ABI — argument routing, the
    // 32-byte chunk protocol, and register indices — while the echoed report pins
    // that the served bytes survived the trip into the guest.
    let p = arb_replay::wavmio::WAVMIO_PARAMS;
    let w = &env.wavmio;
    assert_eq!(w.hook_fires, 1, "beforeFirstIO must fire exactly once");
    assert!(
        w.hook_fired_first,
        "beforeFirstIO must precede all wavmio traffic"
    );
    assert_eq!(
        w.bytes32_reads,
        vec![0],
        "unexpected bytes32 register reads"
    );
    assert_eq!(
        w.u64_ops,
        vec![
            U64Op::Get(0), // inbox_position, echoed and reused as the msg_num
            U64Op::Get(1), // position_within_message
            U64Op::Set(1, SERVED_POS_WITHIN + 1),
            U64Op::Get(0), // advance_inbox_message must be get-then-set
            U64Op::Set(0, SERVED_INBOX_POS + 1),
        ],
        "unexpected u64 register traffic"
    );
    assert_eq!(
        w.seq_reads,
        vec![
            (SERVED_INBOX_POS, 0),
            (SERVED_INBOX_POS, 32),
            (SERVED_INBOX_POS, 64)
        ],
        "sequencer read did not follow the 32-byte chunk protocol"
    );
    assert_eq!(
        w.delayed_reads,
        vec![
            (p.delayed_seq_num, 0),
            (p.delayed_seq_num, 32),
            (p.delayed_seq_num, 64)
        ],
        "delayed read did not follow the 32-byte chunk protocol"
    );
    assert_eq!(
        w.preimage_reads,
        vec![(0, p.preimage_hash, 0), (0, p.preimage_hash, 32)], // 0 = Keccak256
        "unexpected preimage resolution calls"
    );
    assert_eq!(
        w.cert_checks,
        vec![(3, p.cert_hash)], // 3 = DACertificate
        "unexpected certificate checks"
    );
    assert_eq!(
        w.bytes32_writes,
        vec![(0, p.next_block_hash), (1, p.send_root)],
        "unexpected bytes32 register writes"
    );

    let expected = format!(
        "arb-replay wavmio: ok (block 0x{}, inbox {SERVED_INBOX_POS}, pos {SERVED_POS_WITHIN}, seq {}, delayed {}, preimage {}, cert true)",
        "60".repeat(32),
        hex::encode(served_seq_msg()),
        hex::encode(served_delayed_msg()),
        hex::encode(served_preimage()),
    );
    assert!(
        stdout.contains(&expected),
        "wavmio echo mismatch: {stdout:?}"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_imports_every_programs_entry_point() {
    let wasm = build_wasm(&[]);
    let store = Store::default();
    let module = Module::new(&store, wasm).expect("compile module");
    let mut imported: Vec<String> = module
        .imports()
        .filter(|import| import.module() == "programs")
        .map(|import| import.name().to_owned())
        .collect();
    imported.sort_unstable();
    assert_eq!(
        imported, GO_PROGRAMS_IMPORTS,
        "arb-replay.wasm's programs imports differ from Go's"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_panics_on_stylus_system_error() {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            done_status: MOCK_SYSTEM_ERROR_STATUS,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect_err("guest must not report success on a system error");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        stdout.contains(&format!(
            "Stylus system error not resolved (module=0x{}, status={MOCK_SYSTEM_ERROR_STATUS}): {}",
            hex::encode(arb_replay::programs::MODULE_HASH),
            String::from_utf8_lossy(MOCK_OUTS),
        )),
        "system error panic missing from guest output: {stdout:?}"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_maps_unknown_status_to_failure() {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            done_status: MOCK_UNKNOWN_STATUS,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("guest must survive an unknown status");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        stdout.contains(&format!(
            "arb-replay stylus program: ok (gas left {MOCK_GAS_LEFT}, status 2, output "
        )),
        "unknown status was not mapped to Failure: {stdout:?}"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_prepares_when_the_runner_asks() {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            requires_prepare: true,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("guest must succeed when the runner asks to prepare");

    let activation = arb_replay::programs::ACTIVATION_PARAMS;
    assert_eq!(
        func_env.as_ref(&store).program_prepare,
        Some(PrepareCall {
            wasm: wat::parse_str(arb_replay::programs::ACTIVATE_FIXTURE_WAT)
                .expect("compile fixture wat"),
            module_hash: arb_replay::programs::NEW_PROGRAM_PARAMS.module_hash,
            codehash: activation.codehash,
            max_wasm_size: arb_replay::programs::PREPARE_MAX_WASM_SIZE,
            page_limit: u32::from(activation.page_limit),
            debug: u32::from(activation.debug),
            stylus_version: u32::from(activation.stylus_version),
        }),
        "guest passed unexpected program_prepare arguments"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_surfaces_activation_errors() {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            fail_activation: true,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance)
        .expect_err("guest must not report success when activation fails");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        stdout.contains("arb-replay brotli round-trip: ok"),
        "unexpected wasm output: {stdout:?}"
    );
    assert!(
        !stdout.contains("stylus activation: ok"),
        "guest reported success despite the host failing activation: {stdout:?}"
    );
    assert!(
        stdout.contains(r#"Activation("mock activation rejection")"#),
        "host-written error missing from guest output: {stdout:?} (trap: {trap})"
    );
    assert!(
        func_env.as_ref(&store).activation.is_some(),
        "activation arguments were not recorded"
    );
}

// TEMPORARY (NIT-5968): the MEL stand-in helpers and the `replay_wasm_mel_*` tests.

/// What the Go recorder (`validator/melstandin`) serves as the target block
/// hash, and the two preimages under it. Keyed with the runner's keccak; the
/// guest only resolves, so which keccak does not matter to it.
struct Served {
    standin_payload_hash: B256,
    preimages: [(B256, Vec<u8>); 2],
}

fn serve(target_block_hash: B256, end: &EndGlobalState) -> Served {
    let end_global_state = end.to_bytes().to_vec();
    let end_global_state_hash = marked_keccak(&end_global_state);
    let payload = StandinPayload {
        target_block_hash,
        end_global_state_hash,
    }
    .to_bytes()
    .to_vec();
    let standin_payload_hash = marked_keccak(&payload);
    Served {
        standin_payload_hash,
        preimages: [
            (standin_payload_hash, payload),
            (end_global_state_hash, end_global_state),
        ],
    }
}

/// The real target block hash and end global state the MEL stand-in tests
/// serve, with distinctive fills so a misrouted register shows up.
fn mel_fixture() -> (B256, EndGlobalState) {
    let end = EndGlobalState {
        block_hash: B256::repeat_byte(0x71),
        send_root: B256::repeat_byte(0x72),
        batch: 0x7373,
        pos_in_batch: 0x74,
    };
    (B256::repeat_byte(0x70), end)
}

/// A runner serving exactly `served`. The MEL config address is a stand-alone
/// fill: the stand-in must never ask for it.
fn mel_env(served: &Served) -> RunnerEnv {
    RunnerEnv {
        wavmio: WavmioState {
            target_block_hash: served.standin_payload_hash.0,
            mel_config_address: [0x7f; 32],
            preimages: served
                .preimages
                .iter()
                .map(|(hash, bytes)| (hash.0, bytes.clone()))
                .collect(),
            ..WavmioState::default()
        },
        ..RunnerEnv::default()
    }
}

/// Runs the stand-in against `served` and asserts the guest trapped with
/// `reason` before writing any register.
fn assert_mel_traps(served: &Served, reason: &str) {
    let wasm = build_wasm(&["mel"]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, mel_env(served));

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance).expect_err("guest must not report success");

    let stdout = guest_stdout(&store, &func_env);
    let w = &func_env.as_ref(&store).wavmio;
    assert!(
        stdout.contains(reason),
        "trap reason missing from guest output: {stdout:?} (trap: {trap})"
    );
    assert!(
        w.bytes32_writes.is_empty() && w.u64_ops.is_empty(),
        "a rejected preimage must leave the global state untouched"
    );
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_jumps_to_the_recorded_end_state() {
    let wasm = build_wasm(&["mel"]);
    let (target_block_hash, end) = mel_fixture();
    let served = serve(target_block_hash, &end);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, mel_env(&served));

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("wasm execution");

    let stdout = guest_stdout(&store, &func_env);
    let env = func_env.as_ref(&store);
    let w = &env.wavmio;

    // The stand-in is the driver's first and only I/O: the checkpoint fires once,
    // before the target-block-hash read, and no smoke section runs after it.
    assert_eq!(w.hook_fires, 1, "beforeFirstIO must fire exactly once");
    assert!(
        w.hook_fired_first,
        "beforeFirstIO must precede the target-block-hash read"
    );
    assert!(
        env.compress_params.is_none() && env.activation.is_none(),
        "guest ran past the exit-early point: {stdout:?}"
    );
    assert_eq!(w.parent_chain_reads, 1, "one target-block-hash read");
    assert_eq!(
        w.mel_config_reads, 0,
        "the MEL config address must stay untouched"
    );
    assert!(
        w.bytes32_reads.is_empty()
            && w.seq_reads.is_empty()
            && w.delayed_reads.is_empty()
            && w.cert_checks.is_empty(),
        "the stand-in must not read registers, the inbox, or certificates"
    );

    // Both hops resolve as Keccak256 under the 32-byte chunk protocol: the
    // 64-byte stand-in payload ends on an empty chunk, the 80-byte end global
    // state on a short one.
    let standin_payload_hash = served.standin_payload_hash.0;
    let end_global_state_hash = served.preimages[1].0.0;
    assert_eq!(
        w.preimage_reads,
        vec![
            (0, standin_payload_hash, 0),
            (0, standin_payload_hash, 32),
            (0, standin_payload_hash, 64),
            (0, end_global_state_hash, 0),
            (0, end_global_state_hash, 32),
            (0, end_global_state_hash, 64),
        ],
        "unexpected preimage resolution calls"
    );

    // The four registers receive exactly the committed end state.
    assert_eq!(
        w.bytes32_writes,
        vec![(0, end.block_hash.0), (1, end.send_root.0)],
        "unexpected bytes32 register writes"
    );
    assert_eq!(
        w.u64_ops,
        vec![U64Op::Set(0, end.batch), U64Op::Set(1, end.pos_in_batch)],
        "unexpected u64 register traffic"
    );

    let expected =
        format!("arb-replay mel exit-early: ok (target block {target_block_hash}, {end})");
    assert!(stdout.contains(&expected), "mel echo mismatch: {stdout:?}");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_a_payload_of_the_wrong_length() {
    let (target_block_hash, end) = mel_fixture();
    let mut served = serve(target_block_hash, &end);
    served.preimages[0].1.truncate(STANDIN_PAYLOAD_LEN - 1);
    assert_mel_traps(&served, "stand-in payload preimage has the wrong length");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_mel_traps_on_an_end_global_state_of_the_wrong_length() {
    let (target_block_hash, end) = mel_fixture();
    let mut served = serve(target_block_hash, &end);
    served.preimages[1].1.truncate(END_GLOBAL_STATE_LEN - 1);
    assert_mel_traps(&served, "end global state preimage has the wrong length");
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_surfaces_ecrecovery_errors() {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            fail_ecrecovery: true,
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance)
        .expect_err("guest must not report success when ecrecovery fails");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        !stdout.contains("ecrecovery: ok"),
        "guest reported success despite the host failing recovery: {stdout:?}"
    );
    assert!(
        stdout.contains("ecrecovery failed"),
        "host-driven failure missing from guest output: {stdout:?} (trap: {trap})"
    );
    assert!(
        !func_env.as_ref(&store).ecrecover_calls.is_empty(),
        "ecrecovery arguments were not recorded"
    );
}
