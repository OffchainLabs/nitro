// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The runner's `programs` namespace: a real Stylus host on arb-stylus's native
//! engine, standing in for the validator's (`user_host.wasm`, as jit loads it).

use std::{
    sync::mpsc::{Receiver, RecvTimeoutError, SyncSender, sync_channel},
    thread::{self, JoinHandle},
    time::Duration,
};

use arb_stylus::{
    MeteredMachine, NativeInstance, RunProgram, StylusConfig, StylusError, compile_config,
};
use arbos::programs::types::{EvmData, UserOutcome};
use nitro_arbutil::{
    Bytes32,
    evm::{
        api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, Ink, VecReader},
        req::{EvmApiRequestor, RequestHandler},
    },
    format::DebugBytes,
};
use nitro_prover::programs::StylusData;
use wasmer::Exports;

use super::*;

/// Test-only: a handoff that stalls this long is a host bug. Production
/// validators (jit's bridge) wait unbounded, since a nested call can
/// legitimately park a program for as long as the inner one runs.
const HANDOFF_TIMEOUT: Duration = Duration::from_secs(30);

/// `user_host` issues request ids from one past this.
const REQUEST_ID_BASE: u32 = 0x10000;

type Requestor = EvmApiRequestor<VecReader, ChannelRequestor>;

pub(super) struct StylusHost {
    /// What the validator is handed as its validation input, which the node
    /// records as it activates programs.
    modules: HashMap<[u8; 32], Activated>,
    configs: HashMap<u64, StylusConfig>,
    evm_data: HashMap<u64, EvmData>,
    last_handle: u64,
    /// Linked programs, innermost last.
    programs: Vec<Program>,
    last_request_id: u32,
    pub(super) activations: Vec<ActivationCall>,
    pub(super) program_requires_prepare: Option<[u8; 32]>,
    pub(super) program_prepare: Option<PrepareCall>,
    pub(super) create_stylus_config: Option<StylusConfigCall>,
    pub(super) create_evm_data: Option<EvmDataCall>,
    pub(super) new_programs: Vec<NewProgramCall>,
    pub(super) calls: Vec<Call>,
}

struct Activated {
    wasm: Vec<u8>,
    /// Fixed at activation: `create_stylus_config`'s own flag is ignored, as
    /// `user_host` ignores it.
    debug: bool,
}

impl Default for StylusHost {
    fn default() -> Self {
        Self {
            modules: HashMap::new(),
            configs: HashMap::new(),
            evm_data: HashMap::new(),
            last_handle: 0,
            programs: vec![],
            last_request_id: REQUEST_ID_BASE,
            activations: vec![],
            program_requires_prepare: None,
            program_prepare: None,
            create_stylus_config: None,
            create_evm_data: None,
            new_programs: vec![],
            calls: vec![],
        }
    }
}

impl StylusHost {
    fn next_handle(&mut self) -> u64 {
        self.last_handle += 1;
        self.last_handle
    }

    fn top(&mut self) -> Result<&mut Program, RuntimeError> {
        self.programs
            .last_mut()
            .ok_or_else(|| trap("no program is linked"))
    }

    fn await_request(&mut self) -> Result<u32, RuntimeError> {
        let program = self
            .programs
            .last_mut()
            .ok_or_else(|| trap("no program is linked"))?;
        let message = match program.from_program.recv_timeout(HANDOFF_TIMEOUT) {
            Ok(message) => message,
            Err(RecvTimeoutError::Timeout) => {
                return Err(trap(format!(
                    "program {} sent nothing within {HANDOFF_TIMEOUT:?}",
                    program.module
                )));
            }
            Err(RecvTimeoutError::Disconnected) => {
                return Err(trap(format!(
                    "program {} died: {}",
                    program.module,
                    join_panic(program.thread.take())
                )));
            }
        };
        self.last_request_id += 1;
        program.finished = message.req_type < EVM_API_METHOD_REQ_OFFSET;
        program.request = Some(Issued {
            id: self.last_request_id,
            req_type: message.req_type,
            len: message.data.len() as u32,
            data: Some(message.data),
        });
        Ok(self.last_request_id)
    }
}

struct Program {
    module: u32,
    linked: Option<Linked>,
    from_program: Receiver<Message>,
    to_program: SyncSender<Response>,
    thread: Option<JoinHandle<()>>,
    request: Option<Issued>,
    response: Option<Response>,
    /// Whether `request` is the done frame.
    finished: bool,
}

struct Linked {
    instance: NativeInstance<Requestor>,
    calldata: Vec<u8>,
    config: StylusConfig,
    ink: Ink,
}

/// A request, or a done frame, as the program thread sends it.
struct Message {
    req_type: u32,
    data: Vec<u8>,
}

struct Response {
    gas: Gas,
    result: Vec<u8>,
    raw_data: Vec<u8>,
}

struct Issued {
    id: u32,
    req_type: u32,
    len: u32,
    /// Taken by `get_request_data`, which hands it out once.
    data: Option<Vec<u8>>,
}

impl Program {
    fn issued(&mut self, id: u32) -> Result<&mut Issued, RuntimeError> {
        let issued = self
            .request
            .as_mut()
            .ok_or_else(|| trap(format!("guest used request id {id} before any was issued")))?;
        if issued.id != id {
            return Err(trap(format!(
                "guest used request id {id}, runner issued {}",
                issued.id
            )));
        }
        Ok(issued)
    }
}

struct ChannelRequestor {
    to_runner: SyncSender<Message>,
    from_runner: Receiver<Response>,
}

impl RequestHandler<VecReader> for ChannelRequestor {
    fn request(
        &mut self,
        method: EvmApiMethod,
        data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        let message = Message {
            req_type: method as u32 + EVM_API_METHOD_REQ_OFFSET,
            data: data.as_ref().to_vec(),
        };
        self.to_runner
            .send(message)
            .expect("the runner dropped a program mid-request");
        let response = self
            .from_runner
            .recv_timeout(HANDOFF_TIMEOUT)
            .unwrap_or_else(|error| panic!("no answer to {method:?} from the guest: {error}"));
        (
            response.result,
            VecReader::new(response.raw_data),
            response.gas,
        )
    }
}

fn run_program(linked: Linked) {
    let Linked {
        mut instance,
        calldata,
        config,
        ink,
    } = linked;
    let outcome = instance.run_main(&calldata, config, ink);
    let done = done_frame(&instance, outcome, config);
    // A send fails only once the runner has dropped the program.
    let _ = instance
        .env_mut()
        .evm_api
        .request_handler()
        .to_runner
        .send(done);
}

/// As `user_host`'s `set_done` builds it.
fn done_frame(
    instance: &NativeInstance<Requestor>,
    outcome: Result<UserOutcome, StylusError>,
    config: StylusConfig,
) -> Message {
    let (status, outs, ink_left) = match outcome {
        // Instrumentation stopped the program, so nothing it wrote counts.
        Ok(outcome @ (UserOutcome::OutOfInk | UserOutcome::OutOfStack)) => {
            (outcome as u32, vec![], Ink(0))
        }
        Ok(outcome) => (
            outcome as u32,
            instance.env().outs.clone(),
            instance.ink_left().ink(),
        ),
        // The cothread's error path reports a trap as a failure.
        Err(_) => (
            UserOutcome::Failure as u32,
            instance.env().outs.clone(),
            instance.ink_left().ink(),
        ),
    };
    let gas_left = config.pricing.ink_to_gas(ink_left);
    Message {
        req_type: status,
        data: [gas_left.0.to_be_bytes().as_slice(), &outs].concat(),
    }
}

fn join_panic(thread: Option<JoinHandle<()>>) -> String {
    match thread.map(JoinHandle::join) {
        Some(Err(payload)) => panic_text(payload),
        _ => "its thread exited without a done frame".into(),
    }
}

fn panic_text(payload: Box<dyn std::any::Any + Send>) -> String {
    payload
        .downcast_ref::<String>()
        .cloned()
        .or_else(|| payload.downcast_ref::<&str>().map(|s| s.to_string()))
        .unwrap_or_else(|| "a non-string panic".into())
}

fn trap(message: impl Into<String>) -> RuntimeError {
    RuntimeError::new(message.into())
}

/// Activation as `user_host` runs it: no cap on wavm ops, where the node's
/// `arb_stylus::activate_program` caps them.
pub(super) fn activate(
    wasm: &[u8],
    codehash: [u8; 32],
    stylus_version: u16,
    arbos_version: u64,
    page_limit: u16,
    debug: bool,
    gas: &mut u64,
) -> eyre::Result<([u8; 32], StylusData)> {
    let (module, data) = nitro_prover::machine::Module::activate(
        wasm,
        &Bytes32(codehash),
        stylus_version,
        arbos_version,
        page_limit,
        debug,
        gas,
        0,
    )?;
    Ok((module.hash().0, data))
}

/// The bytes `user_host` reports for a rejected activation.
fn activation_error(error: eyre::Report, err_buf_len: u32) -> Vec<u8> {
    let mut bytes = error.wrap_err("failed to activate").debug_bytes();
    bytes.truncate(err_buf_len as usize);
    bytes
}

pub(super) fn exports(store: &mut Store, env: &FunctionEnv<RunnerEnv>) -> Exports {
    macro_rules! func {
        ($func:expr) => {
            Function::new_typed_with_env(store, env, $func)
        };
    }
    let mut ns = Exports::new();
    ns.insert("activate_v2", func!(activate_v2));
    ns.insert("program_requires_prepare", func!(program_requires_prepare));
    ns.insert("program_prepare", func!(program_prepare));
    ns.insert("create_stylus_config", func!(create_stylus_config));
    ns.insert("create_evm_data_v3", func!(create_evm_data_v3));
    ns.insert("new_program", func!(new_program));
    ns.insert("start_program", func!(start_program));
    ns.insert("get_request", func!(get_request));
    ns.insert("get_request_data", func!(get_request_data));
    ns.insert("set_response", func!(set_response));
    ns.insert("send_response", func!(send_response));
    ns.insert("pop", func!(pop));
    ns
}

/// `programs.activate_v2` arguments as recorded; in/out pointers by their inbound value.
#[derive(Debug, PartialEq)]
pub(super) struct ActivationCall {
    pub(super) wasm: Vec<u8>,
    pub(super) codehash: [u8; 32],
    pub(super) stylus_version: u32,
    pub(super) arbos_version: u64,
    pub(super) debug: u32,
    pub(super) page_limit: u16,
    pub(super) gas: u64,
    pub(super) err_buf_len: u32,
}

/// `programs.program_prepare` arguments as recorded; wasm and both hashes copied out.
#[derive(Debug, PartialEq)]
pub(super) struct PrepareCall {
    pub(super) wasm: Vec<u8>,
    pub(super) module_hash: [u8; 32],
    pub(super) codehash: [u8; 32],
    pub(super) max_wasm_size: u32,
    pub(super) page_limit: u32,
    pub(super) debug: u32,
    pub(super) stylus_version: u32,
}

/// `programs.create_stylus_config` arguments as recorded.
#[derive(Debug, PartialEq)]
pub(super) struct StylusConfigCall {
    pub(super) version: u32,
    pub(super) max_depth: u32,
    pub(super) ink_price: u32,
    pub(super) debug: u32,
}

/// `programs.create_evm_data_v3` arguments as recorded; pointed-to bytes copied out.
#[derive(Debug, PartialEq)]
pub(super) struct EvmDataCall {
    pub(super) arbos_version: u64,
    pub(super) block_basefee: [u8; 32],
    pub(super) chain_id: u64,
    pub(super) block_coinbase: [u8; 20],
    pub(super) block_gas_limit: u64,
    pub(super) block_number: u64,
    pub(super) block_timestamp: u64,
    pub(super) contract_address: [u8; 20],
    pub(super) module_hash: [u8; 32],
    pub(super) msg_sender: [u8; 20],
    pub(super) msg_value: [u8; 32],
    pub(super) tx_gas_price: [u8; 32],
    pub(super) tx_origin: [u8; 20],
    pub(super) cached: u32,
    pub(super) reentrant: u32,
    pub(super) storage_cache_limit: u32,
}

/// `programs.new_program` arguments as recorded; pointed-to bytes copied out.
#[derive(Debug, PartialEq)]
pub(super) struct NewProgramCall {
    pub(super) module_hash: [u8; 32],
    pub(super) calldata: Vec<u8>,
    pub(super) gas: u64,
}

/// `programs.set_response` arguments as recorded; both slices copied out.
#[derive(Debug, Clone, PartialEq)]
pub(super) struct SetResponseCall {
    pub(super) id: u32,
    pub(super) gas: u64,
    pub(super) result: Vec<u8>,
    pub(super) raw_data: Vec<u8>,
}

/// One request-loop call as the guest made it, in order.
#[derive(Debug, Clone, PartialEq)]
pub(super) enum Call {
    GetRequest(u32),
    GetRequestData(u32),
    SetResponse(SetResponseCall),
    SendResponse(u32),
    Pop,
}

#[allow(clippy::too_many_arguments)]
fn activate_v2(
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
    codehash_ptr: GuestPtr,
    module_hash_ptr: GuestPtr,
    gas_ptr: GuestPtr,
    err_buf: GuestPtr,
    err_buf_len: u32,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let mut mem = WasmerMem::new(data.memory(), store);
    let wasm = mem.read_slice(wasm_ptr, wasm_size as usize);
    let codehash = mem.read_fixed(codehash_ptr);
    let page_limit = mem.read_u16(pages_ptr);
    let mut gas = mem.read_u64(gas_ptr);
    data.stylus.activations.push(ActivationCall {
        wasm: wasm.clone(),
        codehash,
        stylus_version,
        arbos_version,
        debug,
        page_limit,
        gas,
        err_buf_len,
    });

    // `user_host` takes the version as a `u16`.
    let activated = activate(
        &wasm,
        codehash,
        stylus_version as u16,
        arbos_version,
        page_limit,
        debug != 0,
        &mut gas,
    );
    match activated {
        Ok((module_hash, info)) => {
            let debug = debug != 0;
            data.stylus
                .modules
                .insert(module_hash, Activated { wasm, debug });
            mem.write_u64(gas_ptr, gas);
            mem.write_u16(pages_ptr, info.footprint);
            mem.write_u32(asm_estimate_ptr, info.asm_estimate);
            mem.write_u16(init_gas_ptr, info.init_cost);
            mem.write_u16(cached_init_gas_ptr, info.cached_init_cost);
            mem.write_slice(module_hash_ptr, &module_hash);
            0
        }
        Err(error) => {
            let error = activation_error(error, err_buf_len);
            mem.write_slice(err_buf, &error);
            mem.write_u64(gas_ptr, 0);
            mem.write_u16(pages_ptr, 0);
            mem.write_u32(asm_estimate_ptr, 0);
            mem.write_u16(init_gas_ptr, 0);
            mem.write_u16(cached_init_gas_ptr, 0);
            mem.write_slice(module_hash_ptr, &[0; 32]);
            error.len() as u32
        }
    }
}

/// Never: both validators answer 0, being handed their programs already compiled.
pub(super) fn program_requires_prepare(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    module_hash_ptr: GuestPtr,
) -> u32 {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    data.stylus.program_requires_prepare = Some(mem.read_fixed(module_hash_ptr));
    0
}

/// A no-op, as in both validators.
#[allow(clippy::too_many_arguments)]
fn program_prepare(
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
    data.stylus.program_prepare = Some(PrepareCall {
        wasm: mem.read_slice(wasm_ptr, wasm_len as usize),
        module_hash: mem.read_fixed(module_hash_ptr),
        codehash: mem.read_fixed(codehash_ptr),
        max_wasm_size,
        page_limit,
        debug,
        stylus_version,
    });
}

fn create_stylus_config(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    version: u32,
    max_depth: u32,
    ink_price: u32,
    debug: u32,
) -> u64 {
    let host = &mut ctx.data_mut().stylus;
    host.create_stylus_config = Some(StylusConfigCall {
        version,
        max_depth,
        ink_price,
        debug,
    });
    // `user_host` takes the version as a `u16`.
    let config = StylusConfig::new(version as u16, max_depth, ink_price);
    let handle = host.next_handle();
    host.configs.insert(handle, config);
    handle
}

#[allow(clippy::too_many_arguments)]
fn create_evm_data_v3(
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
    let call = EvmDataCall {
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
    };
    let evm_data = EvmData {
        arbos_version,
        block_basefee: call.block_basefee.into(),
        chain_id,
        block_coinbase: call.block_coinbase.into(),
        block_gas_limit,
        block_number,
        block_timestamp,
        contract_address: call.contract_address.into(),
        module_hash: call.module_hash.into(),
        msg_sender: call.msg_sender.into(),
        msg_value: call.msg_value.into(),
        tx_gas_price: call.tx_gas_price.into(),
        tx_origin: call.tx_origin.into(),
        reentrant,
        storage_cache_limit,
        cached: cached != 0,
        tracing: false,
    };
    let host = &mut data.stylus;
    host.create_evm_data = Some(call);
    let handle = host.next_handle();
    host.evm_data.insert(handle, evm_data);
    handle
}

/// Links the program, consuming both handles; returns its 1-based index, as jit does.
fn new_program(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    module_hash_ptr: GuestPtr,
    calldata_ptr: GuestPtr,
    calldata_len: u32,
    config: u64,
    evm_data: u64,
    gas: u64,
) -> Result<u32, RuntimeError> {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    let module_hash: [u8; 32] = mem.read_fixed(module_hash_ptr);
    let calldata = mem.read_slice(calldata_ptr, calldata_len as usize);
    let host = &mut data.stylus;
    host.new_programs.push(NewProgramCall {
        module_hash,
        calldata: calldata.clone(),
        gas,
    });

    let config = host
        .configs
        .remove(&config)
        .ok_or_else(|| trap(format!("unknown stylus config handle {config}")))?;
    let evm_data = host
        .evm_data
        .remove(&evm_data)
        .ok_or_else(|| trap(format!("unknown evm data handle {evm_data}")))?;
    let activated = host.modules.get(&module_hash).ok_or_else(|| {
        trap(format!(
            "no activated program for module hash 0x{}",
            hex::encode(module_hash)
        ))
    })?;
    let compile = compile_config(config.version, activated.debug)
        .map_err(|error| trap(format!("cannot compile the program: {error}")))?;

    let (to_runner, from_program) = sync_channel(0);
    let (to_program, from_runner) = sync_channel(0);
    let requestor = EvmApiRequestor::new(
        ChannelRequestor {
            to_runner,
            from_runner,
        },
        evm_data.storage_cache_limit,
    );
    let instance =
        NativeInstance::from_bytes(&activated.wasm, requestor, evm_data, &compile, config)
            .map_err(|error| trap(format!("cannot link the program: {error}")))?;

    let module = host.programs.len() as u32 + 1;
    host.programs.push(Program {
        module,
        linked: Some(Linked {
            instance,
            calldata,
            config,
            ink: config.pricing.gas_to_ink(Gas(gas)),
        }),
        from_program,
        to_program,
        thread: None,
        request: None,
        response: None,
        finished: false,
    });
    Ok(module)
}

fn start_program(mut ctx: FunctionEnvMut<RunnerEnv>, module: u32) -> Result<u32, RuntimeError> {
    let host = &mut ctx.data_mut().stylus;
    let program = host.top()?;
    if program.module != module {
        return Err(trap(format!(
            "guest started program {module}, but program {} is innermost",
            program.module
        )));
    }
    let linked = program
        .linked
        .take()
        .ok_or_else(|| trap(format!("program {module} was already started")))?;
    let thread = thread::Builder::new()
        .name(format!("stylus program {module}"))
        .spawn(move || run_program(linked))
        .map_err(|error| trap(format!("cannot spawn program {module}: {error}")))?;
    program.thread = Some(thread);
    host.await_request()
}

pub(super) fn get_request(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    id: u32,
    len_ptr: GuestPtr,
) -> Result<u32, RuntimeError> {
    let (data, store) = ctx.data_and_store_mut();
    data.stylus.calls.push(Call::GetRequest(id));
    let issued = data.stylus.top()?.issued(id)?;
    let (req_type, len) = (issued.req_type, issued.len);
    // `user_host` skips a null length pointer.
    if len_ptr != GuestPtr::new(0) {
        WasmerMem::new(data.memory(), store).write_u32(len_ptr, len);
    }
    Ok(req_type)
}

fn get_request_data(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    id: u32,
    data_ptr: GuestPtr,
) -> Result<(), RuntimeError> {
    let (data, store) = ctx.data_and_store_mut();
    data.stylus.calls.push(Call::GetRequestData(id));
    let payload = data
        .stylus
        .top()?
        .issued(id)?
        .data
        .take()
        .ok_or_else(|| trap(format!("guest read request {id}'s data twice")))?;
    WasmerMem::new(data.memory(), store).write_slice(data_ptr, &payload);
    Ok(())
}

fn set_response(
    mut ctx: FunctionEnvMut<RunnerEnv>,
    id: u32,
    gas: u64,
    result_ptr: GuestPtr,
    result_len: u32,
    raw_data_ptr: GuestPtr,
    raw_data_len: u32,
) -> Result<(), RuntimeError> {
    let (data, store) = ctx.data_and_store_mut();
    let mem = WasmerMem::new(data.memory(), store);
    let result = mem.read_slice(result_ptr, result_len as usize);
    let raw_data = mem.read_slice(raw_data_ptr, raw_data_len as usize);
    data.stylus.calls.push(Call::SetResponse(SetResponseCall {
        id,
        gas,
        result: result.clone(),
        raw_data: raw_data.clone(),
    }));
    let program = data.stylus.top()?;
    program.issued(id)?;
    program.response = Some(Response {
        gas: Gas(gas),
        result,
        raw_data,
    });
    Ok(())
}

fn send_response(mut ctx: FunctionEnvMut<RunnerEnv>, id: u32) -> Result<u32, RuntimeError> {
    let host = &mut ctx.data_mut().stylus;
    host.calls.push(Call::SendResponse(id));
    let program = host.top()?;
    program.issued(id)?;
    let response = program.response.take().ok_or_else(|| {
        trap(format!(
            "guest sent request {id}'s response before setting it"
        ))
    })?;
    if program.to_program.send(response).is_err() {
        return Err(trap(format!(
            "program {} died: {}",
            program.module,
            join_panic(program.thread.take())
        )));
    }
    host.await_request()
}

/// Unlinks the innermost program, which must have finished.
fn pop(mut ctx: FunctionEnvMut<RunnerEnv>) -> Result<(), RuntimeError> {
    let host = &mut ctx.data_mut().stylus;
    host.calls.push(Call::Pop);
    let program = host
        .programs
        .pop()
        .ok_or_else(|| trap("guest popped with no program linked"))?;
    if !program.finished {
        return Err(trap(format!(
            "guest popped program {} before it finished",
            program.module
        )));
    }
    if let Some(Err(payload)) = program.thread.map(JoinHandle::join) {
        return Err(trap(format!(
            "program {} panicked after finishing: {}",
            program.module,
            panic_text(payload)
        )));
    }
    Ok(())
}
