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
//! `programs` is answered by [`stylus_host`], a real Stylus host standing in
//! for the validator's.

#![cfg(not(target_family = "wasm"))]

mod mel;
mod stylus_host;

use std::{
    collections::HashMap,
    env,
    path::PathBuf,
    process::Command,
    sync::{Mutex, OnceLock},
};

use alloy_primitives::{Address, B256, hex, keccak256};
use arb_chainspec::arbos_version::ARBOS_VERSION_30;
use arb_replay::programs::{
    ACTIVATE_FIXTURE_WAT, ACTIVATION_PARAMS, CALLER_FIXTURE_WAT, INVALID_FIXTURE_WAT,
    NEW_PROGRAM_PARAMS, PREPARE_MAX_WASM_SIZE, PROGRAM_PARAMS, SET_RESPONSE_PARAMS,
    contract_call_response, evm_data, parse_contract_call,
};
use arb_stylus::{
    MeteredMachine, NativeInstance, RunProgram, StylusConfig, StylusError, compile_config,
};
use arb_test_utils::{
    ChainFixture,
    chain::{PARENT_DELAYED_MESSAGES_READ, PARENT_L1_BLOCK, PARENT_TIMESTAMP},
};
use arb_wavmio::{PreimageType, QUERY_SIZE, WavmioOracle};
use arbos::programs::types::UserOutcome;
use arbos_types::BATCH_POSTER_ADDRESS;
use caller_env::{
    ExecEnv, GuestPtr, MemAccess,
    arbcrypto::host as arbcrypto,
    brotli::host as brotli,
    wasip1_stub::host as wasi,
    wasmer_traits::{HasMemory, WasmerMem},
};
use nitro_arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, VecReader},
    req::{EvmApiRequestor, RequestHandler},
    user::UserOutcomeKind,
};
use nitro_prover::programs::StylusData;
use stylus_host::{
    Activated, ActivationCall, Call, EvmDataCall, NewProgramCall, PrepareCall, SetResponseCall,
    StylusConfigCall, StylusHost,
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
    stylus: StylusHost,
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
            stylus: StylusHost::serving([activated(ACTIVATE_FIXTURE_WAT)]),
            wavmio: WavmioState::default(),
            oracle: Box::new(served_chain().oracle()),
            mel_config_word: B256::ZERO,
        }
    }
}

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
}

/// The chain every classic run is served, built once for the whole binary.
///
/// Bootstrapping ArbOS is cheap but not free, and every test in this file that
/// runs the guest to completion needs the same chain — the guest reads it
/// unconditionally, so a run without it would trap on the first preimage.
fn served_chain() -> &'static ChainFixture {
    static CHAIN: OnceLock<ChainFixture> = OnceLock::new();
    CHAIN.get_or_init(|| ChainFixture::build([]))
}

fn serve_bytes32(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, out_ptr: GuestPtr) {
    let (data, store) = ctx.data_and_store_mut();
    let value = match idx {
        0 => data.oracle.last_block_hash(),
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
        0 => data.oracle.inbox_position(),
        1 => data.oracle.position_within_message(),
        _ => panic!("guest read an unknown u64 register {idx}"),
    }
}

fn record_u64_write(mut ctx: FunctionEnvMut<RunnerEnv>, idx: u32, val: u64) {
    ctx.data_mut().wavmio.u64_writes.push((idx, val));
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
    imports.register_namespace("programs", stylus_host::exports(store, func_env));
    imports
}

/// Compiles the module, resolves its imports, and wires the exported memory
/// back into the runner env so host functions can reach guest memory.
fn instantiate_guest(
    store: &mut Store,
    wasm: &[u8],
    func_env: &FunctionEnv<RunnerEnv>,
) -> Instance {
    instantiate_guest_overriding(store, wasm, func_env, |_, _| vec![])
}

/// [`instantiate_guest`], with the named `programs` entries answered by
/// `overrides` instead: for the guest branches no validator host reaches.
fn instantiate_guest_overriding(
    store: &mut Store,
    wasm: &[u8],
    func_env: &FunctionEnv<RunnerEnv>,
    overrides: impl FnOnce(&mut Store, &FunctionEnv<RunnerEnv>) -> Vec<(&'static str, Function)>,
) -> Instance {
    let module = Module::new(store, wasm).expect("compile module");
    let mut imports = build_imports(store, func_env);
    for (name, func) in overrides(store, func_env) {
        imports.define("programs", name, func);
    }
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

fn fixture_wasm() -> Vec<u8> {
    wat::parse_str(ACTIVATE_FIXTURE_WAT).expect("compile fixture wat")
}

/// Activates `wasm` here as the guest asks the host to.
fn activate_with_guest_params(wasm: &[u8]) -> eyre::Result<([u8; 32], StylusData, u64)> {
    let p = ACTIVATION_PARAMS;
    let mut gas = p.gas;
    let (module_hash, info) = stylus_host::activate(
        wasm,
        p.codehash,
        p.stylus_version,
        p.arbos_version,
        p.page_limit,
        p.debug,
        &mut gas,
    )?;
    Ok((module_hash, info, gas))
}

/// A fixture program as a validation input carries it: under the module hash
/// its activation produces.
fn activated(wat: &str) -> ([u8; 32], Activated) {
    let wasm = wat::parse_str(wat).expect("compile fixture wat");
    let (module_hash, ..) = activate_with_guest_params(&wasm).expect("the fixture activates");
    let debug = ACTIVATION_PARAMS.debug;
    (module_hash, Activated { wasm, debug })
}

/// `wasm` run here under `module_hash`, answering its requests with `handler`:
/// what the guest's request loop must report.
fn run_directly(
    wasm: Vec<u8>,
    module_hash: [u8; 32],
    calldata: &[u8],
    gas: u64,
    handler: impl RequestHandler<VecReader>,
) -> (u64, u8, Vec<u8>) {
    let params = PROGRAM_PARAMS;
    let config = StylusConfig::new(params.version, params.max_depth, params.ink_price);
    let compile =
        compile_config(params.version, ACTIVATION_PARAMS.debug).expect("supported version");
    let evm_data = evm_data(B256::from(module_hash));
    let evm_api = EvmApiRequestor::new(handler, evm_data.storage_cache_limit);
    let mut instance = NativeInstance::from_bytes(wasm, evm_api, evm_data, &compile, config)
        .expect("link the fixture");
    let ink = config.pricing.gas_to_ink(Gas(gas));
    let outcome = instance
        .run_main(calldata, config, ink)
        .expect("run the fixture");
    let gas_left = config.pricing.ink_to_gas(instance.ink_left().ink());
    (gas_left.0, outcome as u8, instance.env().outs.clone())
}

/// The guest's `NestedCall`, run here: answers a `ContractCall` by running the
/// fixture program directly.
struct DirectNestedCall {
    callee: [u8; 32],
}

impl RequestHandler<VecReader> for DirectNestedCall {
    fn request(
        &mut self,
        method: EvmApiMethod,
        data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        assert!(
            matches!(method, EvmApiMethod::ContractCall),
            "the caller fixture made a {method:?} request"
        );
        let (calldata, gas) = parse_contract_call(data.as_ref());
        let (gas_left, status, output) = run_directly(
            fixture_wasm(),
            self.callee,
            calldata,
            gas,
            SET_RESPONSE_PARAMS,
        );
        contract_call_response(gas, gas_left, status, output)
    }
}

/// `programs.program_requires_prepare` as no validator answers it: always.
fn always_requires_prepare(ctx: FunctionEnvMut<RunnerEnv>, module_hash_ptr: GuestPtr) -> u32 {
    stylus_host::program_requires_prepare(ctx, module_hash_ptr);
    1
}

/// `programs.get_request`, reporting `STATUS` for the done frame whatever the
/// program finished with.
fn done_status_as<const STATUS: u32>(
    ctx: FunctionEnvMut<RunnerEnv>,
    id: u32,
    len_ptr: GuestPtr,
) -> Result<u32, RuntimeError> {
    let req_type = stylus_host::get_request(ctx, id, len_ptr)?;
    Ok(if req_type < EVM_API_METHOD_REQ_OFFSET {
        STATUS
    } else {
        req_type
    })
}

/// Runs the classic guest with the given `programs` overrides, to completion or
/// a trap.
fn run_overridden(
    overrides: impl FnOnce(&mut Store, &FunctionEnv<RunnerEnv>) -> Vec<(&'static str, Function)>,
) -> (Result<(), RuntimeError>, String, StylusHost) {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, RunnerEnv::default());
    let instance = instantiate_guest_overriding(&mut store, &wasm, &func_env, overrides);
    let ended = run_guest(&mut store, &instance);
    let stdout = guest_stdout(&store, &func_env);
    let host = std::mem::replace(
        &mut func_env.as_mut(&mut store).stylus,
        StylusHost::serving([]),
    );
    (ended, stdout, host)
}

/// The recorded arguments prove the order the guest marshaled them in; the
/// echoed line proves each out-pointer landed in the right field, against
/// activation run here on the same bytes.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_activates_a_stylus_program() {
    with_classic_guest(|stdout, env| {
        let p = ACTIVATION_PARAMS;
        assert_eq!(
            env.stylus.activation,
            Some(ActivationCall {
                wasm: fixture_wasm(),
                codehash: p.codehash,
                stylus_version: u32::from(p.stylus_version),
                arbos_version: p.arbos_version,
                debug: u32::from(p.debug),
                page_limit: p.page_limit,
                gas: p.gas,
                err_buf_len: 1024,
            }),
            "guest passed unexpected activation arguments"
        );
        let (module_hash, info, gas_left) =
            activate_with_guest_params(&fixture_wasm()).expect("the fixture activates");
        let expected = format!(
            "arb-replay stylus activation: ok (module 0x{}, footprint {}, init {}, cached {}, asm {}, gas left {gas_left})",
            hex::encode(module_hash),
            info.footprint,
            info.init_cost,
            info.cached_init_cost,
            info.asm_estimate,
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

/// Every `programs` import's ABI, the call sequence `CallProgramLoop` drives
/// them in, and the outcome, against the same program run here directly.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_runs_the_stylus_request_loop() {
    with_classic_guest(|stdout, env| {
        let (module_hash, _) = activated(ACTIVATE_FIXTURE_WAT);
        let host = &env.stylus;
        assert_eq!(
            host.program_requires_prepare,
            Some(module_hash),
            "guest asked about preparing a module other than the one it activated"
        );
        assert!(
            host.program_prepare.is_none(),
            "guest prepared although the runner said no"
        );
        let program_params = PROGRAM_PARAMS;
        assert_eq!(
            host.create_stylus_config,
            Some(StylusConfigCall {
                version: u32::from(program_params.version),
                max_depth: program_params.max_depth,
                ink_price: program_params.ink_price,
                debug: u32::from(program_params.debug_mode),
            }),
            "guest passed unexpected create_stylus_config arguments"
        );
        let evm_data = evm_data(B256::from(module_hash));
        assert_eq!(
            host.create_evm_data,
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
        let params = NEW_PROGRAM_PARAMS;
        assert_eq!(
            host.new_programs,
            [NewProgramCall {
                module_hash,
                calldata: params.calldata.to_vec(),
                gas: params.gas,
            }],
            "guest passed unexpected new_program arguments"
        );
        let (first, done) = (0x10001, 0x10002);
        let response = SET_RESPONSE_PARAMS;
        assert_eq!(
            host.calls,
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
                "arb-replay stylus request: GetBytes32 {}",
                hex::encode(params.calldata),
            )),
            "request echo mismatch: {stdout:?}"
        );
        let (gas_left, status, output) = run_directly(
            fixture_wasm(),
            module_hash,
            params.calldata,
            params.gas,
            SET_RESPONSE_PARAMS,
        );
        assert_eq!(
            (status, output.as_slice()),
            (UserOutcome::Success as u8, response.result.as_slice()),
            "the fixture should return the slot the guest answered with"
        );
        assert!(
            stdout.contains(&format!(
                "arb-replay stylus program: ok (gas left {gas_left}, status {status}, output {})",
                hex::encode(&output),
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

/// No validator reports a system error, so the done frame's status is scripted;
/// the gas and output are the program's own.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_panics_on_stylus_system_error() {
    const SYSTEM_ERROR: u32 = UserOutcomeKind::SystemError as u32;
    let (ended, stdout, _) = run_overridden(|store, env| {
        vec![(
            "get_request",
            Function::new_typed_with_env(store, env, done_status_as::<SYSTEM_ERROR>),
        )]
    });
    ended.expect_err("guest must not report success on a system error");

    let (module_hash, _) = activated(ACTIVATE_FIXTURE_WAT);
    assert!(
        stdout.contains(&format!(
            "Stylus system error not resolved (module=0x{}, status={SYSTEM_ERROR}): {}",
            hex::encode(module_hash),
            String::from_utf8_lossy(SET_RESPONSE_PARAMS.result),
        )),
        "system error panic missing from guest output: {stdout:?}"
    );
}

/// No validator reports a status outside `UserOutcomeKind`, so the done frame's
/// status is scripted; the gas is the program's own.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_maps_unknown_status_to_failure() {
    let (ended, stdout, _) = run_overridden(|store, env| {
        vec![(
            "get_request",
            Function::new_typed_with_env(store, env, done_status_as::<42>),
        )]
    });
    ended.expect("guest must survive an unknown status");

    let (module_hash, _) = activated(ACTIVATE_FIXTURE_WAT);
    let params = NEW_PROGRAM_PARAMS;
    let (gas_left, ..) = run_directly(
        fixture_wasm(),
        module_hash,
        params.calldata,
        params.gas,
        SET_RESPONSE_PARAMS,
    );
    assert!(
        stdout.contains(&format!(
            "arb-replay stylus program: ok (gas left {gas_left}, status {}, output ",
            UserOutcome::Failure as u8,
        )),
        "unknown status was not mapped to Failure: {stdout:?}"
    );
}

/// No validator asks for a prepare, so the answer is scripted; the prepare
/// itself, and the run after it, are the host's.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_prepares_when_the_runner_asks() {
    let (ended, _, host) = run_overridden(|store, env| {
        vec![(
            "program_requires_prepare",
            Function::new_typed_with_env(store, env, always_requires_prepare),
        )]
    });
    ended.expect("guest must succeed when the runner asks to prepare");

    let (module_hash, _) = activated(ACTIVATE_FIXTURE_WAT);
    let activation = ACTIVATION_PARAMS;
    assert_eq!(
        host.program_prepare,
        Some(PrepareCall {
            wasm: fixture_wasm(),
            module_hash,
            codehash: activation.codehash,
            max_wasm_size: PREPARE_MAX_WASM_SIZE,
            page_limit: u32::from(activation.page_limit),
            debug: u32::from(activation.debug),
            stylus_version: u32::from(activation.stylus_version),
        }),
        "guest passed unexpected program_prepare arguments"
    );
}

/// The guest activates a program the prover rejects; the host's own error
/// reaches the guest.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_surfaces_activation_errors() {
    let wasm = build_wasm(&["test-invalid-program"]);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(&mut store, RunnerEnv::default());

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    let trap = run_guest(&mut store, &instance)
        .expect_err("guest must not report success when activation fails");

    let stdout = guest_stdout(&store, &func_env);
    assert!(
        !stdout.contains("stylus activation: ok"),
        "guest reported success despite the host failing activation: {stdout:?}"
    );
    let invalid = wat::parse_str(INVALID_FIXTURE_WAT).expect("compile invalid fixture wat");
    let error = activate_with_guest_params(&invalid).expect_err("activation rejects the fixture");
    let reported = stylus_host::activation_error(error, 1024);
    let expected = format!(
        "{:?}",
        StylusError::Activation(String::from_utf8_lossy(&reported).into_owned())
    );
    assert!(
        stdout.contains(&expected),
        "host's error missing from guest output: {stdout:?} (trap: {trap}, expected: {expected})"
    );
    assert_eq!(
        func_env
            .as_ref(&store)
            .stylus
            .activation
            .as_ref()
            .map(|call| &call.wasm),
        Some(&invalid),
        "guest activated something other than the invalid fixture"
    );
}

/// The callee runs on top of the parked caller and is popped first; the caller
/// then resumes on the request id it was issued before the callee started.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_runs_a_nested_stylus_program() {
    let wasm = build_wasm(&["test-nested-program"]);
    let (callee, callee_module) = activated(ACTIVATE_FIXTURE_WAT);
    let (caller, caller_module) = activated(CALLER_FIXTURE_WAT);
    let mut store = Store::default();
    let func_env = FunctionEnv::new(
        &mut store,
        RunnerEnv {
            stylus: StylusHost::serving([(callee, callee_module), (caller, caller_module)]),
            ..RunnerEnv::default()
        },
    );

    let instance = instantiate_guest(&mut store, &wasm, &func_env);
    run_guest(&mut store, &instance).expect("wasm execution");

    let stdout = guest_stdout(&store, &func_env);
    let host = &func_env.as_ref(&store).stylus;
    let params = NEW_PROGRAM_PARAMS;
    let [outer, inner] = host.new_programs.as_slice() else {
        panic!("guest linked {:?}", host.new_programs);
    };
    assert_eq!(
        outer,
        &NewProgramCall {
            module_hash: caller,
            calldata: params.calldata.to_vec(),
            gas: params.gas,
        },
        "guest linked an unexpected caller"
    );
    assert_eq!(
        (inner.module_hash, inner.calldata.as_slice()),
        (callee, params.calldata.as_slice()),
        "guest linked an unexpected callee"
    );

    let (callee_gas_left, ..) = run_directly(
        fixture_wasm(),
        callee,
        params.calldata,
        inner.gas,
        SET_RESPONSE_PARAMS,
    );
    let (call, load, load_done, call_done) = (0x10001, 0x10002, 0x10003, 0x10004);
    let response = SET_RESPONSE_PARAMS;
    assert_eq!(
        host.calls,
        [
            Call::GetRequest(call),
            Call::GetRequestData(call),
            Call::GetRequest(load),
            Call::GetRequestData(load),
            Call::SetResponse(SetResponseCall {
                id: load,
                gas: response.gas,
                result: response.result.to_vec(),
                raw_data: response.raw_data.to_vec(),
            }),
            Call::SendResponse(load),
            Call::GetRequest(load_done),
            Call::GetRequestData(load_done),
            Call::Pop,
            Call::SetResponse(SetResponseCall {
                id: call,
                gas: inner.gas - callee_gas_left,
                result: vec![UserOutcome::Success as u8],
                raw_data: response.result.to_vec(),
            }),
            Call::SendResponse(call),
            Call::GetRequest(call_done),
            Call::GetRequestData(call_done),
            Call::Pop,
        ],
        "guest's nested request loop deviates from CallProgramLoop"
    );

    let (gas_left, status, output) = run_directly(
        wat::parse_str(CALLER_FIXTURE_WAT).expect("compile caller wat"),
        caller,
        params.calldata,
        params.gas,
        DirectNestedCall { callee },
    );
    assert_eq!(
        (status, output.as_slice()),
        (UserOutcome::Success as u8, response.result.as_slice()),
        "the caller should return what the callee returned"
    );
    assert!(
        stdout.contains(&format!(
            "arb-replay stylus program: ok (gas left {gas_left}, status {status}, output {})",
            hex::encode(&output),
        )),
        "program echo mismatch: {stdout:?}"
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
