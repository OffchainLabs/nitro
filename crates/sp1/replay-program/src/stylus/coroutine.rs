// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! A stylus user program parked in its own coroutine, resumable by replay's event loop.

use arbutil::evm::{EvmData, api::Gas, req::EvmApiRequestor};
use bytes::Bytes;
use corosensei::{Coroutine, CoroutineResult, stack::DefaultStack};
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

use super::{ReplayRequestor, StylusEnv, host};
use crate::{STACK_SIZE, yielder::Yielder};

/// Why a running stylus program handed control back to the event loop.
pub enum Suspend {
    /// An EVM API call for replay to answer; resume with the [`EvmResponse`].
    EvmRequest(EvmRequest),
    /// The program is unwinding out of wasm (a trap, or an early exit).
    Unwind(UnwindReason),
}

/// An EVM API call a stylus program needs replay to answer.
pub struct EvmRequest {
    pub req_type: u32,
    pub req_data: Vec<u8>,
}

/// Replay's answer, priced with the gas the operation cost.
pub struct EvmResponse {
    pub result: Vec<u8>,
    pub raw_data: Vec<u8>,
    pub cost: Gas,
}

/// What `user_entrypoint` ultimately returns: its status code, or the trap that ended it.
pub type EntrypointResult = Result<u32, RuntimeError>;

/// A stylus user program hosted in its own coroutine: one per program call.
pub struct StylusCoroutine {
    pub coroutine: Coroutine<ResumeInput, Suspend, EntrypointResult>,
    /// Boxed for a stable address: the coroutine body keeps borrows into it across suspends,
    /// so it must not move even when the owning `StylusCoroutine` does.
    instance: Box<StylusInstance>,
    /// Set once the program yields [`Suspend::Unwind`]: the coroutine is then parked inside
    /// wasmer's unwinder, which must never return, so resuming is forbidden forever.
    trapped: bool,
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
        let args_len = args.len() as u32;
        let env = StylusEnv::new(args, compile, config, evm_data);

        let mut instance = Box::new(StylusInstance::new(wasmu, env));
        instance.wire_meter(gas);
        instance.set_stack_limit();

        Self {
            coroutine: entrypoint_coroutine(args_len),
            instance,
            trapped: false,
        }
    }

    /// Runs the program until it suspends or returns. `response` answers the [`EvmRequest`]
    /// the coroutine suspended with, and is `None` on the first resume.
    pub fn resume(
        &mut self,
        response: Option<EvmResponse>,
    ) -> CoroutineResult<Suspend, EntrypointResult> {
        let input = ResumeInput {
            instance: &mut *self.instance as *mut StylusInstance as usize,
            response,
        };
        assert!(
            !self.trapped,
            "resuming a trapped stylus program would return from wasmer's unwinder"
        );
        // SAFETY: first entry, a mid-request suspend, completion and an abandoned trap
        // each leave the context stack balanced (the count seeded at first entry is
        // absorbed by the trampoline's pause).
        let _store_context = unsafe { self.instance.store.coroutine_store_guard() };
        let result = self.coroutine.resume(input);
        self.trapped = matches!(result, CoroutineResult::Yield(Suspend::Unwind(_)));
        result
    }
}

/// A suspended coroutine cannot be dropped: corosensei's `Drop` force-unwinds the stack,
/// and that unwind cannot cross wasmer's `extern "C"` trap frames, so the guest would
/// abort. Abandon the stack without running destructors instead.
impl Drop for StylusCoroutine {
    fn drop(&mut self) {
        if self.coroutine.started() && !self.coroutine.done() {
            // SAFETY: no skipped destructor on the abandoned stack is needed for
            // soundness. Wasmer's thread-local bookkeeping is already settled: the resume
            // guard removed the store-context entry wholesale, and the unwinder slot is
            // empty while a program is parked or trapped. Everything else only leaks.
            unsafe { self.coroutine.force_reset() };
        }
    }
}

/// The instantiated program the coroutine runs: owned here, lent to the coroutine's body
/// through a [`ResumeInput`] on every resume. [`InstanceView`](super::InstanceView) is its
/// hostio-time counterpart, borrowed out of a single host call's env.
struct StylusInstance {
    store: Store,
    instance: Instance,
    function_env: FunctionEnv<StylusEnv>,
}

impl StylusInstance {
    /// Deserializes the precompiled program and instantiates it against the `vm_hooks` host,
    /// handing the instance's memory to the env.
    fn new(wasmu: Bytes, env: StylusEnv) -> Self {
        let debug_funcs = env.compile.debug.debug_funcs;

        let mut store = Store::new(Engine::headless());
        store.set_stylus_version(env.compile.version);
        let module = unsafe { Module::deserialize(&store, wasmu) }.expect("creating module");
        let function_env = FunctionEnv::new(&mut store, env);
        let imports = host::build_imports(&mut store, &function_env, debug_funcs);
        let instance = Instance::new(&mut store, &module, &imports).expect("instantiating module");

        let memory = instance
            .exports
            .get_memory("memory")
            .expect("fetching memory");
        function_env.as_mut(&mut store).memory = Some(memory.clone());

        Self {
            store,
            instance,
            function_env,
        }
    }

    /// Points the env's meter at the instance's ink globals and funds them for `gas`: from
    /// here on, hostios and the program's own instrumentation spend from one shared balance.
    fn wire_meter(&mut self, gas: u64) {
        let mut ink_global = |name: &str| {
            let VMExtern::Global(handle) = self
                .instance
                .exports
                .get_extern(name)
                .unwrap_or_else(|| panic!("global {name} not found"))
                .to_vm_extern()
                .into_sys()
            else {
                panic!("export {name} is not a global");
            };
            let StoreObjects::Sys(objects) = self.store.objects_mut();
            handle.get(objects).vmglobal()
        };
        let mut meter = MeterData {
            ink_left: ink_global(STYLUS_INK_LEFT),
            ink_status: ink_global(STYLUS_INK_STATUS),
        };

        let env = self.function_env.as_mut(&mut self.store);
        meter.set_ink(env.config.pricing.gas_to_ink(Gas(gas)));
        meter.set_status(0);
        env.meter = Some(meter);
    }

    /// Sets the stack-depth global to the configured limit.
    fn set_stack_limit(&mut self) {
        let max_depth = self.function_env.as_mut(&mut self.store).config.max_depth;
        let global = self
            .instance
            .exports
            .get_global(STYLUS_STACK_LEFT)
            .unwrap_or_else(|_| panic!("global {STYLUS_STACK_LEFT} does not exist"));
        global
            .set(&mut self.store, max_depth.into())
            .expect("set stack left");
    }
}

/// The coroutine's body: wires the yielder into the requestor, installs the unwinder that
/// turns traps into cooperative suspends, and runs `user_entrypoint`. Nothing executes until
/// the first resume.
fn entrypoint_coroutine(args_len: u32) -> Coroutine<ResumeInput, Suspend, EntrypointResult> {
    Coroutine::with_stack(
        DefaultStack::new(STACK_SIZE).expect("create stylus default stack"),
        move |yielder: &corosensei::Yielder<ResumeInput, Suspend>, input: ResumeInput| {
            let StylusInstance {
                store,
                instance,
                function_env,
            } = input.instance_mut();

            let env = function_env.as_mut(store);
            env.evm_api = Some(EvmApiRequestor::new(
                ReplayRequestor::new(yielder),
                env.evm_data.storage_cache_limit,
            ));
            install_trap_unwinder(Yielder::new(yielder));

            let start = instance
                .exports
                .get_typed_function::<u32, u32>(&store, STYLUS_ENTRY_POINT)
                .expect("fetching stylus entrypoint function");

            let result = start.call(store, args_len);
            install_unwinder(None);
            result
        },
    )
}

pub(super) fn install_trap_unwinder(yielder: ReplayRequestor) {
    install_unwinder(Some(Box::new(move |reason| {
        yielder.suspend(Suspend::Unwind(reason));
    })));
}

/// What each resume carries in: the answer to the suspended [`EvmRequest`], if any, and the
/// [`StylusInstance`] to run against, smuggled as a raw pointer because it belongs to the
/// owning [`StylusCoroutine`] and so cannot move into its coroutine's closure. SP1 is
/// single-threaded, the owner outlives every resume, and the box keeps the address stable
/// even if the owner moves, so the smuggling is sound.
pub struct ResumeInput {
    pub(super) instance: usize,
    pub(super) response: Option<EvmResponse>,
}

impl ResumeInput {
    #[allow(clippy::mut_from_ref)]
    fn instance_mut(&self) -> &mut StylusInstance {
        unsafe { &mut *(self.instance as *mut _) }
    }
}
