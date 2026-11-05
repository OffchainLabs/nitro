// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! A stylus user program parked in its own coroutine, resumable by replay's event loop.

use std::sync::{Arc, Mutex};

use arbutil::evm::{EvmData, api::Gas};
use bytes::Bytes;
use corosensei::{Coroutine, stack::DefaultStack};
use prover::programs::{
    STYLUS_ENTRY_POINT,
    config::{CompileConfig, StylusConfig},
    depth::STYLUS_STACK_LEFT,
    meter::{MeterData, STYLUS_INK_LEFT, STYLUS_INK_STATUS},
};
use wasmer::{
    AsStoreMut, Engine, FunctionEnv, Instance, Module, RuntimeError, Store, StoreObjects,
    sys::NativeEngineExt,
};
use wasmer_vm::{UnwindReason, VMExtern, install_unwinder};

use super::{EvmChannel, StylusEnv, host};
use crate::{STACK_SIZE, yielder::Yielder};

/// Why a running stylus program handed control back to the event loop.
pub enum Suspend {
    /// An [`EvmRequest`](super::EvmRequest) is waiting in the channel; answer it and resume.
    EvmRequest,
    /// The program is unwinding out of wasm (a trap, or an early exit).
    Unwind(UnwindReason),
}

/// What `user_entrypoint` ultimately returns: its status code, or the trap that ended it.
pub type EntrypointResult = Result<u32, RuntimeError>;

/// A stylus user program hosted in its own coroutine: one per program call.
pub struct StylusCoroutine {
    pub channel: Arc<Mutex<EvmChannel>>,
    pub coroutine: Coroutine<ResumeInput, Suspend, EntrypointResult>,

    store: Store,
    instance: Instance,
    function_env: FunctionEnv<StylusEnv>,
}

impl StylusCoroutine {
    pub fn new(
        wasmu: Bytes,
        args: Vec<u8>,
        compile: CompileConfig,
        config: StylusConfig,
        evm_data: EvmData,
        gas: u64,
    ) -> Self {
        let channel = EvmChannel::new();
        let args_len = args.len() as u32;
        let env = StylusEnv::new(args, compile, config, evm_data, channel.clone());

        let (mut store, instance, function_env) = instantiate(wasmu, env);
        wire_meter(&mut store, &instance, &function_env, gas);
        set_stack_limit(&mut store, &instance, &function_env);

        Self {
            channel,
            coroutine: entrypoint_coroutine(args_len),
            store,
            instance,
            function_env,
        }
    }

    pub fn resume_input(&mut self) -> ResumeInput {
        ResumeInput::new(&mut self.store, &self.instance, &mut self.function_env)
    }
}

/// Deserializes the precompiled program and instantiates it against the `vm_hooks` host,
/// handing the instance's memory to the env.
fn instantiate(wasmu: Bytes, env: StylusEnv) -> (Store, Instance, FunctionEnv<StylusEnv>) {
    let debug_funcs = env.compile.debug.debug_funcs;

    let mut store = Store::new(Engine::headless());
    let module = unsafe { Module::deserialize(&store, wasmu) }.expect("creating module");
    let function_env = FunctionEnv::new(&mut store, env);
    let imports = host::build_imports(&mut store, &function_env, debug_funcs);
    let instance = Instance::new(&mut store, &module, &imports).expect("instantiating module");

    let memory = instance
        .exports
        .get_memory("memory")
        .expect("fetching memory");
    function_env.as_mut(&mut store).memory = Some(memory.clone());

    (store, instance, function_env)
}

/// Points the env's meter at the instance's ink globals and funds them for `gas`: from here
/// on, hostios and the program's own instrumentation spend from one shared balance.
fn wire_meter(
    store: &mut Store,
    instance: &Instance,
    function_env: &FunctionEnv<StylusEnv>,
    gas: u64,
) {
    let mut ink_global = |name: &str| {
        let VMExtern::Global(sh) = instance
            .exports
            .get_extern(name)
            .unwrap_or_else(|| panic!("global {name} not found"))
            .to_vm_extern()
            .into_sys()
        else {
            panic!("export {name} is not a global");
        };
        let StoreObjects::Sys(objects) = store.objects_mut();
        sh.get(objects).vmglobal()
    };
    let mut meter = MeterData {
        ink_left: ink_global(STYLUS_INK_LEFT),
        ink_status: ink_global(STYLUS_INK_STATUS),
    };

    let env = function_env.as_mut(store);
    meter.set_ink(env.config.pricing.gas_to_ink(Gas(gas)));
    meter.set_status(0);
    env.meter = Some(meter);
}

/// Sets the stack-depth global to the configured limit.
fn set_stack_limit(store: &mut Store, instance: &Instance, function_env: &FunctionEnv<StylusEnv>) {
    let max_depth = function_env.as_mut(store).config.max_depth;
    let global = instance
        .exports
        .get_global(STYLUS_STACK_LEFT)
        .unwrap_or_else(|_| panic!("global {STYLUS_STACK_LEFT} does not exist"));
    global.set(store, max_depth.into()).expect("set stack left");
}

/// The coroutine's body: wires the yielder into the requestor, installs the unwinder that
/// turns traps into cooperative suspends, and runs `user_entrypoint`. Nothing executes until
/// the first resume.
fn entrypoint_coroutine(args_len: u32) -> Coroutine<ResumeInput, Suspend, EntrypointResult> {
    Coroutine::with_stack(
        DefaultStack::new(STACK_SIZE).expect("create stylus default stack"),
        move |yielder: &corosensei::Yielder<ResumeInput, Suspend>, input: ResumeInput| {
            let store = input.store_mut();
            let function_env = input.function_env_mut();
            let instance = input.instance();

            function_env
                .as_mut(store)
                .evm_api
                .request_handler()
                .set_yielder(Yielder::new(yielder));
            let unwind_yielder = Yielder::new(yielder);
            install_unwinder(Some(Box::new(move |reason| {
                unwind_yielder.suspend(Suspend::Unwind(reason));
            })));

            let start = instance
                .exports
                .get_typed_function::<u32, u32>(&store, STYLUS_ENTRY_POINT)
                .expect("fetching stylus entrypoint function");

            start.call(store, args_len)
        },
    )
}

/// The handles a resumed coroutine needs, smuggled as raw pointers: they live in the owning
/// [`StylusCoroutine`], so they cannot move into its coroutine's closure. SP1 is
/// single-threaded and the owner outlives every resume, so the smuggling is sound.
#[derive(Clone)]
pub struct ResumeInput {
    store: usize,
    instance: usize,
    function_env: usize,
}

impl ResumeInput {
    pub fn new(
        store: &mut Store,
        instance: &Instance,
        function_env: &mut FunctionEnv<StylusEnv>,
    ) -> Self {
        Self {
            store: store as *mut _ as usize,
            instance: instance as *const _ as usize,
            function_env: function_env as *mut _ as usize,
        }
    }

    #[allow(clippy::mut_from_ref)]
    pub fn store_mut(&self) -> &mut Store {
        unsafe { &mut *(self.store as *mut _) }
    }

    #[allow(clippy::mut_from_ref)]
    pub fn function_env_mut(&self) -> &mut FunctionEnv<StylusEnv> {
        unsafe { &mut *(self.function_env as *mut _) }
    }

    pub fn instance(&self) -> &Instance {
        unsafe { &*(self.instance as *const _) }
    }
}
