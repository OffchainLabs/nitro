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
    env, fmt,
    path::PathBuf,
    process::Command,
    sync::{Mutex, OnceLock},
};

use alloy_consensus::TxReceipt;
use alloy_primitives::{Address, B256, hex, keccak256};
use arb_chainspec::arbos_version::ARBOS_VERSION_30;
use arb_replay::{
    execute::ExecutedBlock,
    programs::{CALLEE, CALLER, INVALID, SLOT, SLOT_VALUE, stylus_programs},
    replay::replay_block,
};
use arb_stylus::compress_classic_program_code;
use arb_test_utils::{
    ChainFixture, ChainFixtureBuilder,
    chain::{
        CHAIN_ID, FixtureBlock, PARENT_DELAYED_MESSAGES_READ, PARENT_L1_BLOCK, PARENT_TIMESTAMP,
        StylusTx,
    },
};
use arb_wavmio::{
    HaltStatus, IDX_INBOX_POSITION, IDX_LAST_BLOCKHASH, IDX_POSITION_WITHIN_MESSAGE, IDX_SEND_ROOT,
    PreimageType, QUERY_SIZE, WavmioOracle,
};
use arbos_types::BATCH_POSTER_ADDRESS;
use arbutil::evm::{
    api::{EVM_API_METHOD_REQ_OFFSET, EvmApiStatus},
    user::UserOutcomeKind,
};
use caller_env::{
    ExecEnv, GuestPtr, MemAccess,
    arbcrypto::host as arbcrypto,
    brotli::host as brotli,
    wasip1_stub::host as wasi,
    wasmer_traits::{HasMemory, WasmerMem},
};
use stylus_host::{
    ActivationCall, Call, EvmDataCall, NewProgramCall, PrepareCall, SetResponseCall, StylusHost,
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
            stylus: StylusHost::default(),
            wavmio: WavmioState::default(),
            oracle: Box::new(served_chain().oracle()),
            mel_config_word: B256::ZERO,
        }
    }
}

/// The fixture chains use the built-in chain config, which allows debug precompiles.
const FIXTURE_CHAIN_DEBUG: u32 = 1;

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
    halt: Option<HaltStatus>,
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
    ctx.data_mut().wavmio.halt = Some(status);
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
    let workspace_root = manifest_dir.ancestors().nth(2).unwrap();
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
            // Only the MEL build links these imports.
            "haltAndSetFinished" => func!(|ctx: FunctionEnvMut<RunnerEnv>| halt(ctx, HaltStatus::Finished)),
            "haltAndSetYielded" => func!(|ctx: FunctionEnvMut<RunnerEnv>| halt(ctx, HaltStatus::Yielded)),
        },
    };
    let mut wasi_ns = wasi::exports(store, func_env);
    wasi_ns.insert(
        "proc_exit",
        func!(|_: FunctionEnvMut<RunnerEnv>, code: u32| {
            Err::<(), _>(RuntimeError::user(Box::new(Exit(code))))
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

/// The guest's wasi `proc_exit`. Like jit, the runner takes code 0 for success and
/// anything else, a return from `_start` included, for failure.
#[derive(Debug)]
struct Exit(u32);

impl fmt::Display for Exit {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "proc_exit({})", self.0)
    }
}

impl std::error::Error for Exit {}

/// Runs the guest's entrypoint to completion.
fn run_guest(store: &mut Store, instance: &Instance) -> Result<(), RuntimeError> {
    let start = instance
        .exports
        .get_typed_function::<(), ()>(store, "_start")
        .expect("_start export");
    match start.call(store) {
        Err(err) => match err.downcast::<Exit>() {
            Ok(Exit(0)) => Ok(()),
            Ok(exit) => Err(RuntimeError::user(Box::new(exit))),
            Err(err) => Err(err),
        },
        Ok(()) => Err(RuntimeError::new("_start returned instead of exiting")),
    }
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

fn stylus_chain(txs: &[StylusTx]) -> ChainFixture {
    ChainFixtureBuilder::stylus(stylus_programs(), txs).build()
}

fn call_chain() -> ChainFixture {
    stylus_chain(&[
        StylusTx::Activate(CALLEE),
        StylusTx::Call(CALLEE, SLOT.into()),
    ])
}

fn wasm_at(address: Address) -> Vec<u8> {
    stylus_programs()
        .into_iter()
        .find_map(|(at, wasm, _)| (at == address).then_some(wasm))
        .expect("a fixture program")
}

fn codehash(wasm: &[u8]) -> [u8; 32] {
    let code = compress_classic_program_code(wasm).expect("compress the program");
    keccak256(code).0
}

fn sender(chain: &ChainFixture) -> [u8; 20] {
    match &chain.block {
        FixtureBlock::Stylus { sender, .. } => sender.into_array(),
        other => panic!("not a Stylus block: {other:?}"),
    }
}

/// The module the host's activation produced, activated again here.
fn module_hash(call: &ActivationCall) -> [u8; 32] {
    let mut gas = call.gas;
    let (module_hash, _) = stylus_host::activate(
        &call.wasm,
        call.codehash,
        call.stylus_version as u16,
        call.arbos_version,
        call.page_limit,
        call.debug != 0,
        &mut gas,
    )
    .expect("the fixture activates");
    module_hash
}

/// The calls with each response's gas zeroed: it is the EVM's, checked by
/// comparing with native execution.
fn ignoring_gas(calls: &[Call]) -> Vec<Call> {
    calls
        .iter()
        .map(|call| match call {
            Call::SetResponse(set) => Call::SetResponse(SetResponseCall {
                gas: 0,
                ..set.clone()
            }),
            other => other.clone(),
        })
        .collect()
}

/// `chain`'s block run natively, where arb-evm runs Stylus programs in-process.
fn execute_natively(chain: &ChainFixture) -> ExecutedBlock {
    replay_block(chain.oracle()).executed
}

/// The guest went through the runner's `programs` host and still executed
/// the block exactly as the node does.
fn assert_executes_natively(chain: &ChainFixture, stdout: &str) {
    let executed = execute_natively(chain);
    let statuses: Vec<_> = executed
        .receipts
        .iter()
        .map(|receipt| u8::from(receipt.status()))
        .collect();
    let expected = format!(
        "arb-replay executed: ok (txs {}, receipts {}, statuses {statuses:?}, gas used {}, send root {}, receipts root {}, state root {})",
        executed.transactions.len(),
        executed.receipts.len(),
        executed.header.gas_used,
        executed.send_root,
        executed.header.receipts_root,
        executed.header.state_root,
    );
    assert!(
        stdout.contains(&expected),
        "guest executed differently from native: {stdout:?} (expected: {expected})"
    );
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

/// Runs the classic guest over `chain` with the given `programs` overrides, to
/// completion or a trap.
fn run_overridden(
    chain: &ChainFixture,
    overrides: impl FnOnce(&mut Store, &FunctionEnv<RunnerEnv>) -> Vec<(&'static str, Function)>,
) -> (Result<(), RuntimeError>, String, StylusHost) {
    let wasm = build_wasm(&[]);
    let mut store = Store::default();
    let env = RunnerEnv {
        oracle: Box::new(chain.oracle()),
        ..RunnerEnv::default()
    };
    let func_env = FunctionEnv::new(&mut store, env);
    let instance = instantiate_guest_overriding(&mut store, &wasm, &func_env, overrides);
    let ended = run_guest(&mut store, &instance);
    let stdout = guest_stdout(&store, &func_env);
    let host = std::mem::take(&mut func_env.as_mut(&mut store).stylus);
    (ended, stdout, host)
}

/// Runs the classic guest over `chain` to completion.
fn run_over(chain: &ChainFixture) -> (String, StylusHost) {
    let (ended, stdout, host) = run_overridden(chain, |_, _| vec![]);
    ended.expect("wasm execution");
    (stdout, host)
}

/// The recorded arguments prove the order the guest marshaled them in;
/// matching native execution proves each out-pointer landed in the right field.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_activates_a_stylus_program() {
    let chain = stylus_chain(&[StylusTx::Activate(CALLEE)]);
    let (stdout, host) = run_over(&chain);

    let [activation] = host.activations.as_slice() else {
        panic!("guest activated {:?}", host.activations);
    };
    let wasm = wasm_at(CALLEE);
    assert_eq!(
        activation,
        &ActivationCall {
            codehash: codehash(&wasm),
            wasm,
            arbos_version: ARBOS_VERSION_30,
            debug: FIXTURE_CHAIN_DEBUG,
            err_buf_len: 1024,
            ..*activation
        },
        "guest passed unexpected activation arguments"
    );
    assert_executes_natively(&chain, &stdout);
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

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_reads_a_blob_posted_batch() {
    fn global_state(stdout: &str) -> &str {
        stdout
            .lines()
            .find(|line| line.starts_with("arb-replay global state: ok"))
            .expect("guest reported its global state")
    }
    let (calldata, _) = run_over(served_chain());
    let (blobs, _) = run_over(&ChainFixtureBuilder::transfer().posted_as_blobs().build());
    assert_eq!(global_state(&blobs), global_state(&calldata));
}

/// Every `programs` import's ABI and the call sequence `CallProgramLoop`
/// drives them in, for a call that loads one storage slot.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_runs_the_stylus_request_loop() {
    let chain = call_chain();
    let (stdout, host) = run_over(&chain);

    let module_hash = module_hash(&host.activations[0]);
    assert_eq!(
        host.program_requires_prepare,
        Some(module_hash),
        "guest asked about preparing a module other than the one it activated"
    );
    assert!(
        host.program_prepare.is_none(),
        "guest prepared although the runner said no"
    );
    let config = host
        .create_stylus_config
        .as_ref()
        .expect("guest created no stylus config");
    assert_eq!(
        (config.version, config.debug),
        (host.activations[0].stylus_version, FIXTURE_CHAIN_DEBUG),
        "guest passed unexpected create_stylus_config arguments"
    );
    let evm_data = host
        .create_evm_data
        .as_ref()
        .expect("guest created no evm data");
    let sender = sender(&chain);
    assert_eq!(
        evm_data,
        &EvmDataCall {
            arbos_version: ARBOS_VERSION_30,
            chain_id: CHAIN_ID,
            block_coinbase: BATCH_POSTER_ADDRESS.into_array(),
            block_number: PARENT_L1_BLOCK,
            block_timestamp: PARENT_TIMESTAMP,
            contract_address: CALLEE.into_array(),
            module_hash,
            msg_sender: sender,
            msg_value: [0; 32],
            tx_origin: sender,
            cached: 0,
            reentrant: 0,
            ..*evm_data
        },
        "guest passed unexpected create_evm_data_v3 arguments"
    );
    let [program] = host.new_programs.as_slice() else {
        panic!("guest linked {:?}", host.new_programs);
    };
    assert_eq!(
        program,
        &NewProgramCall {
            module_hash,
            calldata: SLOT.to_vec(),
            gas: program.gas,
        },
        "guest passed unexpected new_program arguments"
    );
    let (load, done) = (0x10001, 0x10002);
    assert_eq!(
        ignoring_gas(&host.calls),
        [
            Call::GetRequest(load),
            Call::GetRequestData(load),
            Call::SetResponse(SetResponseCall {
                id: load,
                gas: 0,
                result: SLOT_VALUE.to_vec(),
                raw_data: vec![],
            }),
            Call::SendResponse(load),
            Call::GetRequest(done),
            Call::GetRequestData(done),
            Call::Pop,
        ],
        "guest's request loop deviates from CallProgramLoop"
    );
    assert_executes_natively(&chain, &stdout);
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
    let (ended, stdout, host) = run_overridden(&call_chain(), |store, env| {
        vec![(
            "get_request",
            Function::new_typed_with_env(store, env, done_status_as::<SYSTEM_ERROR>),
        )]
    });
    ended.expect_err("guest must not report success on a system error");

    let module_hash = module_hash(&host.activations[0]);
    assert!(
        stdout.contains(&format!(
            "Stylus system error not resolved (module=0x{}, status={SYSTEM_ERROR})",
            hex::encode(module_hash),
        )),
        "system error panic missing from guest output: {stdout:?}"
    );
}

/// No validator reports a status outside `UserOutcomeKind`, so the done frame's
/// status is scripted, and the call must revert.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_maps_unknown_status_to_failure() {
    let (ended, stdout, _) = run_overridden(&call_chain(), |store, env| {
        vec![(
            "get_request",
            Function::new_typed_with_env(store, env, done_status_as::<42>),
        )]
    });
    ended.expect("guest must survive an unknown status");
    assert!(
        stdout.contains("statuses [1, 1, 0]"),
        "unknown status was not mapped to Failure: {stdout:?}"
    );
}

/// No validator asks for a prepare, so the answer is scripted; the prepare
/// itself, and the run after it, are the host's.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_prepares_when_the_runner_asks() {
    let chain = call_chain();
    let (ended, stdout, host) = run_overridden(&chain, |store, env| {
        vec![(
            "program_requires_prepare",
            Function::new_typed_with_env(store, env, always_requires_prepare),
        )]
    });
    ended.expect("guest must succeed when the runner asks to prepare");

    let activation = &host.activations[0];
    let prepare = host
        .program_prepare
        .as_ref()
        .expect("guest did not prepare");
    assert_eq!(
        prepare,
        &PrepareCall {
            wasm: activation.wasm.clone(),
            module_hash: module_hash(activation),
            codehash: activation.codehash,
            page_limit: u32::from(activation.page_limit),
            debug: activation.debug,
            stylus_version: activation.stylus_version,
            ..*prepare
        },
        "guest passed unexpected program_prepare arguments"
    );
    assert_executes_natively(&chain, &stdout);
}

/// The guest activates a program the host rejects, and the activation reverts.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_surfaces_activation_errors() {
    let chain = stylus_chain(&[StylusTx::Activate(INVALID)]);
    let (stdout, host) = run_over(&chain);

    assert_eq!(
        host.activations
            .iter()
            .map(|call| &call.wasm)
            .collect::<Vec<_>>(),
        [&wasm_at(INVALID)],
        "guest activated something other than the invalid fixture"
    );
    assert!(
        stdout.contains("statuses [1, 0]"),
        "the activation did not revert: {stdout:?}"
    );
    assert_executes_natively(&chain, &stdout);
}

/// The callee runs on top of the parked caller and is popped first; the caller
/// then resumes on the request id it was issued before the callee started.
#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_runs_a_nested_stylus_program() {
    let calldata = [SLOT.as_slice(), CALLEE.as_slice()].concat();
    let chain = stylus_chain(&[
        StylusTx::Activate(CALLEE),
        StylusTx::Activate(CALLER),
        StylusTx::Call(CALLER, calldata.clone().into()),
    ]);
    let (stdout, host) = run_over(&chain);

    let [callee, caller] = host.activations.as_slice() else {
        panic!("guest activated {:?}", host.activations);
    };
    let (callee, caller) = (module_hash(callee), module_hash(caller));
    let [outer, inner] = host.new_programs.as_slice() else {
        panic!("guest linked {:?}", host.new_programs);
    };
    assert_eq!(
        (outer.module_hash, outer.calldata.as_slice()),
        (caller, calldata.as_slice()),
        "guest linked an unexpected caller"
    );
    assert_eq!(
        (inner.module_hash, inner.calldata.as_slice()),
        (callee, calldata.as_slice()),
        "guest linked an unexpected callee"
    );

    let (call, load, load_done, call_done) = (0x10001, 0x10002, 0x10003, 0x10004);
    assert_eq!(
        ignoring_gas(&host.calls),
        [
            Call::GetRequest(call),
            Call::GetRequestData(call),
            Call::GetRequest(load),
            Call::GetRequestData(load),
            Call::SetResponse(SetResponseCall {
                id: load,
                gas: 0,
                result: SLOT_VALUE.to_vec(),
                raw_data: vec![],
            }),
            Call::SendResponse(load),
            Call::GetRequest(load_done),
            Call::GetRequestData(load_done),
            Call::Pop,
            Call::SetResponse(SetResponseCall {
                id: call,
                gas: 0,
                result: vec![u8::from(EvmApiStatus::Success)],
                raw_data: SLOT_VALUE.to_vec(),
            }),
            Call::SendResponse(call),
            Call::GetRequest(call_done),
            Call::GetRequestData(call_done),
            Call::Pop,
        ],
        "guest's nested request loop deviates from CallProgramLoop"
    );
    assert_executes_natively(&chain, &stdout);
}

#[test]
#[ignore = "needs the wasm32-wasip1 target; run by the wasm-replay CI job"]
fn replay_wasm_executes_the_block() {
    with_classic_guest(|stdout, _env| {
        assert!(
            stdout.contains(
                "arb-replay executed: ok (txs 2, receipts 2, statuses [1, 1], gas used 22872,"
            ),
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
