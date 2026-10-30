// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Executes `arb-replay.wasm` — rewritten to the machine host ABI by
//! `arb-replay-abi` — under a JIT-style wasmer runner, with every host import
//! recording the guest's arguments so each ABI is pinned end to end.
//!
//! `arbcompress` and `arbcrypto` are answered by `caller-env`, the same
//! implementations the real JIT runner uses: the guest hashes and decompresses
//! data the test built host-side, so a wrong answer would fail the work rather
//! than prove anything. What proves a call crossed the import boundary is the
//! recorded preimage — a guest that hashed in wasm would leave it empty.
//!
//! `wavmio` is answered from [`RunnerEnv::oracle`] — a real chain, built by
//! running ArbOS, served by hash the way the prover serves one. Reads that the
//! fixture cannot answer panic rather than returning something plausible.
//!
//! `programs` is the one namespace still faked, with canned handles and a
//! scripted request loop: no Stylus program is executed here.

#![cfg(not(target_family = "wasm"))]

mod mel;

use std::{
    collections::HashMap,
    env,
    path::PathBuf,
    process::Command,
    sync::{Mutex, OnceLock},
};

use alloy_primitives::{Address, B256, hex, keccak256};
use arb_chainspec::arbos_version::ARBOS_VERSION_30;
use arb_test_utils::{
    ChainFixture, ChainFixtureBuilder,
    chain::{PARENT_DELAYED_MESSAGES_READ, PARENT_L1_BLOCK, PARENT_TIMESTAMP},
};
use arb_wavmio::{
    HaltStatus, IDX_INBOX_POSITION, IDX_LAST_BLOCKHASH, IDX_POSITION_WITHIN_MESSAGE, IDX_SEND_ROOT,
    PreimageType, QUERY_SIZE, WavmioOracle,
};
use arbos_types::BATCH_POSTER_ADDRESS;
use caller_env::{
    ExecEnv, GuestPtr, MemAccess,
    arbcrypto::host as arbcrypto,
    brotli::host as brotli,
    wasip1_stub::host as wasi,
    wasmer_traits::{HasMemory, WasmerMem},
};
use wasmer::{
    Function, FunctionEnv, FunctionEnvMut, Imports, Instance, Memory, Module, RuntimeError, Store,
    imports,
};

struct RunnerEnv {
    memory: Option<Memory>,
    time: u64,
    rand_state: u32,
    stdout: Vec<u8>,
    activation: Option<ActivationCall>,
    requires_prepare: bool,
    program_requires_prepare: Option<[u8; 32]>,
    program_prepare: Option<PrepareCall>,
    fail_activation: bool,
    create_stylus_config: Option<StylusConfigCall>,
    create_evm_data: Option<EvmDataCall>,
    new_program: Option<NewProgramCall>,
    start_program: Option<u32>,
    next_request: u32,
    done_status: u32,
    calls: Vec<Call>,
    wavmio: WavmioState,
    oracle: Box<dyn WavmioOracle + Send>,
    /// Served raw: [`WavmioOracle::mel_config_address`] has already narrowed
    /// the word, so it cannot carry an unset or malformed one.
    mel_config_word: B256,
}

impl Default for RunnerEnv {
    fn default() -> Self {
        Self {
            memory: None,
            time: 0,
            rand_state: 0,
            stdout: vec![],
            activation: None,
            requires_prepare: false,
            program_requires_prepare: None,
            program_prepare: None,
            fail_activation: false,
            create_stylus_config: None,
            create_evm_data: None,
            new_program: None,
            start_program: None,
            next_request: 0,
            done_status: 0,
            calls: vec![],
            wavmio: WavmioState::default(),
            oracle: Box::new(served_chain().oracle()),
            mel_config_word: B256::ZERO,
        }
    }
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

/// What the guest did to the `wavmio` namespace. Only a record — what the host
/// *answers* comes from [`RunnerEnv::oracle`], so the wasm runner and the
/// native tests cannot drift apart on what a host is.
#[derive(Default)]
struct WavmioState {
    bytes32_writes: Vec<(u32, [u8; 32])>,
    u64_writes: Vec<(u32, u64)>,
    preimage_reads: Vec<(u32, [u8; 32], u32)>,
    hook_fires: u32,
    hook_fired_first: bool,
    parent_chain_reads: u32,
    halts: Vec<HaltStatus>,
}

/// The chain every classic run is served, built once for the whole binary.
///
/// Bootstrapping ArbOS is cheap but not free, and every test in this file that
/// runs the guest to completion needs the same chain — the guest reads it
/// unconditionally, so a run without it would trap on the first preimage.
fn served_chain() -> &'static ChainFixture {
    static CHAIN: OnceLock<ChainFixture> = OnceLock::new();
    CHAIN.get_or_init(|| ChainFixtureBuilder::transfer().build())
}

fn serve_bytes32(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    let value = match idx {
        IDX_LAST_BLOCKHASH => data.oracle.last_block_hash(),
        _ => panic!("guest read an unknown bytes32 register {idx}"),
    };
    WasmerMem::new(data.memory(), store).write_slice(out_ptr, value.as_slice());
}

fn record_bytes32_write(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, src_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    let val = WasmerMem::new(data.memory(), store).read_fixed(src_ptr);
    data.wavmio.bytes32_writes.push((idx, val));
}

fn serve_u64(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32) -> u64 {
    let data = ctx.data_mut();
    match idx {
        IDX_INBOX_POSITION => data.oracle.inbox_position(),
        IDX_POSITION_WITHIN_MESSAGE => data.oracle.position_within_message(),
        _ => panic!("guest read an unknown u64 register {idx}"),
    }
}

fn record_u64_write(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, val: u64) {
    let data = ctx.data_mut();
    data.wavmio.u64_writes.push((idx, val));
    match idx {
        IDX_INBOX_POSITION => data.oracle.set_inbox_position(val),
        IDX_POSITION_WITHIN_MESSAGE => data.oracle.set_position_within_message(val),
        _ => panic!("guest wrote an unknown u64 register {idx}"),
    }
}

fn serve_inbox_message(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    msg_num: u64,
    offset: u32,
    out_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let batch = data.oracle.read_inbox_message(msg_num);
    write_chunk(
        &mut WasmerMem::new(data.memory(), store),
        &batch,
        offset,
        out_ptr,
    )
}

/// Linked by `WavmInbox` whether or not a batch needs it. The fixture files no
/// delayed messages, so the oracle panics if the guest ever actually asks.
fn serve_delayed_inbox_message(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    seq_num: u64,
    offset: u32,
    out_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let message = data.oracle.read_delayed_inbox_message(seq_num);
    write_chunk(
        &mut WasmerMem::new(data.memory(), store),
        &message,
        offset,
        out_ptr,
    )
}

fn serve_preimage(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    ty: u32,
    hash_ptr: GuestPtr,
    offset: u32,
    out_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let mut mem = WasmerMem::new(data.memory(), store);
    let hash: [u8; 32] = mem.read_fixed(hash_ptr);
    data.wavmio.preimage_reads.push((ty, hash, offset));
    let kind = PreimageType::try_from(ty as u8).expect("guest asked for an unknown preimage type");
    let served = data.oracle.resolve_typed_preimage(kind, hash.into());
    write_chunk(&mut mem, &served, offset, out_ptr)
}

/// Halts like the machine: the guest never runs again.
fn halt(mut ctx: FunctionEnvMut<RunnerEnv>, status: HaltStatus) -> Result<(), RuntimeError> {
    ctx.data_mut().wavmio.halts.push(status);
    Err(RuntimeError::new(format!("halted with status {status:?}")))
}

/// Only the MEL build links this import.
fn serve_target_parent_chain_block_hash(mut ctx: FunctionEnvMut<RunnerEnv>, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.parent_chain_reads += 1;
    let hash = data.oracle.target_parent_chain_block_hash();
    WasmerMem::new(data.memory(), store).write_slice(out_ptr, hash.as_slice());
}

/// Only the MEL build links this import.
fn serve_mel_config_address(mut ctx: FunctionEnvMut<RunnerEnv>, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    data.wavmio.parent_chain_reads += 1;
    WasmerMem::new(data.memory(), store).write_slice(out_ptr, data.mel_config_word.as_slice());
}

fn record_before_first_io(mut ctx: FunctionEnvMut<RunnerEnv>) {
    let w = &mut ctx.data_mut().wavmio;
    if w.hook_fires == 0 {
        w.hook_fired_first = w.parent_chain_reads == 0
            && w.bytes32_writes.is_empty()
            && w.u64_writes.is_empty()
            && w.preimage_reads.is_empty();
    }
    w.hook_fires += 1;
}

/// Serves up to 32 bytes of `data` at `offset`; the short chunk ends the guest's read loop.
fn write_chunk(mem: &mut WasmerMem, data: &[u8], offset: u32, out_ptr: GuestPtr) -> u32 {
    let offset = offset as usize;
    let chunk = data
        .get(offset..data.len().min(offset + QUERY_SIZE))
        .expect("guest read past served data");
    mem.write_slice(out_ptr, chunk);
    chunk.len() as u32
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

fn build_imports(store: &mut Store, func_env: &FunctionEnv<RunnerEnv>) -> Imports {
    macro_rules! func {
        ($func:expr) => {
            Function::new_typed_with_env(store, func_env, $func)
        };
    }

    let mut imports = imports! {
        "arbcompress" => {
            "brotli_compress" => func!(brotli::brotli_compress::<RunnerEnv>),
            "brotli_decompress" => func!(brotli::brotli_decompress::<RunnerEnv>),
        },
        "arbcrypto" => {
            "ecrecovery" => func!(arbcrypto::ecrecovery::<RunnerEnv>),
            "keccak256" => func!(arbcrypto::keccak256::<RunnerEnv>),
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
            "beforeFirstIO" => func!(record_before_first_io),
        },
        "wavmio" => {
            "getGlobalStateBytes32" => func!(serve_bytes32),
            "getGlobalStateU64" => func!(serve_u64),
            "readInboxMessage" => func!(serve_inbox_message),
            "readDelayedInboxMessage" => func!(serve_delayed_inbox_message),
            "setGlobalStateBytes32" => func!(record_bytes32_write),
            "setGlobalStateU64" => func!(record_u64_write),
            "getTargetParentChainBlockHash" => func!(serve_target_parent_chain_block_hash),
            "getMelConfigAddress" => func!(serve_mel_config_address),
            "resolveTypedPreimage" => func!(serve_preimage),
            // Only the MEL build links these imports.
            "haltAndSetFinished" => func!(|ctx: FunctionEnvMut<RunnerEnv>| halt(ctx, HaltStatus::Finished)),
            "haltAndSetYielded" => func!(|ctx: FunctionEnvMut<RunnerEnv>| halt(ctx, HaltStatus::Yielded)),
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

/// Runs the classic guest to completion and hands what it printed, and what
/// the host recorded, to `check`.
fn with_classic_guest<T>(check: impl FnOnce(&str, &RunnerEnv) -> T) -> T {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, RunnerEnv::default());

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("wasm execution");

    let stdout = guest_stdout(&store, &func_env);
    check(&stdout, func_env.as_ref(&store))
}

/// The recorded arguments prove the order the guest marshaled them in; the
/// echoed line proves each out-pointer landed in the right field.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_activates_a_stylus_program() {
    with_classic_guest(|stdout, env| {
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
    });
}

/// The guest resolves the parent block by hash, pops the fixture's batch and
/// derives the header the two imply. The expectation is computed here from the
/// same inputs, so the guest has to agree with `arbos::header` rather than
/// merely be self-consistent.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_derives_the_next_block_header() {
    with_classic_guest(|stdout, _env| {
        let chain = served_chain();
        assert!(
            stdout.contains(&format!(
                "arb-replay next block: ok (number {}, timestamp {}, l1 block {}, arbos {}, delayed read {}, beneficiary {}, parent {})",
                chain.parent.number + 1,
                // The batch's lower bound is zero, so the parent's timestamp wins.
                PARENT_TIMESTAMP,
                // Likewise for the L1 block: `monotonic_l1_block_number` refuses to
                // let the batch's zero move it backwards.
                PARENT_L1_BLOCK,
                ARBOS_VERSION_30,
                // Carried over from the parent's nonce: this batch reads no delayed
                // messages, so the running count is unchanged.
                PARENT_DELAYED_MESSAGES_READ,
                // Not the fixture's own poster: the multiplexer synthesizes the
                // header, naming the sequencer that posted the batch.
                BATCH_POSTER_ADDRESS,
                chain.parent_hash,
            )),
            "guest derived a different block: {stdout:?}"
        );
    });
}

/// Every `programs` import's ABI, and the call sequence `CallProgramLoop`
/// drives them in.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_runs_the_stylus_request_loop() {
    with_classic_guest(|stdout, env| {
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
    });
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

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_executes_the_block() {
    with_classic_guest(|stdout, _env| {
        assert!(
            stdout.contains("arb-replay executed: ok (txs 2, receipts 2, gas used 22872,"),
            "guest did not execute the block as expected: {stdout:?}"
        );
    });
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_reports_the_block_through_the_global_state() {
    with_classic_guest(|stdout, env| {
        let writes = &env.wavmio.bytes32_writes;
        assert_eq!(
            writes.iter().map(|(idx, _)| *idx).collect::<Vec<_>>(),
            [IDX_LAST_BLOCKHASH, IDX_SEND_ROOT],
            "replay writes the block hash first, then the send root: {writes:?}"
        );
        let last_block_hash = B256::from(writes[0].1);
        let send_root = B256::from(writes[1].1);

        assert_ne!(
            last_block_hash,
            env.oracle.last_block_hash(),
            "the reported block must not be the parent the host served"
        );

        assert!(
            stdout.contains(&format!(
                "arb-replay global state: ok (block hash {last_block_hash}, send root {send_root})"
            )),
            "the written words disagree with what the guest reported: {stdout:?}"
        );

        assert_eq!(
            env.wavmio.u64_writes,
            [(IDX_POSITION_WITHIN_MESSAGE, 0), (IDX_INBOX_POSITION, 1)],
            "popping the message rewinds the position and advances the inbox"
        );
    });
}
