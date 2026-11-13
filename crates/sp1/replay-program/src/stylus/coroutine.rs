// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! A stylus user program parked in its own coroutine, resumable by replay's event loop.

use arbutil::evm::{EvmData, api::Gas, req::EvmApiRequestor, user::UserOutcomeKind};
use bytes::Bytes;
use corosensei::{Coroutine, CoroutineResult, stack::DefaultStack};
use prover::programs::{
    STYLUS_ENTRY_POINT,
    config::{CompileConfig, StylusConfig},
    depth::{DepthCheckedMachine, STYLUS_STACK_LEFT},
    meter::{GasMeteredMachine, MeterData, STYLUS_INK_LEFT, STYLUS_INK_STATUS},
};
use wasmer::{
    AsStoreMut, Engine, FunctionEnv, Global, Instance, Module, RuntimeError, Store, StoreObjects,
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

/// What `user_entrypoint` ultimately returns: its status code. The error arm stays empty
/// on baremetal, where a trap leaves through [`Suspend::Unwind`] instead of returning.
pub type EntrypointResult = Result<u32, RuntimeError>;

/// What one resume of a stylus program did: suspended with a [`Suspend`], or ran out.
pub type ProgramResult = CoroutineResult<Suspend, EntrypointResult>;

/// A stylus user program hosted in its own coroutine: one per program call.
pub struct StylusCoroutine {
    coroutine: Coroutine<Option<EvmResponse>, Suspend, EntrypointResult>,
    /// Boxed for a stable address: the coroutine body keeps borrows into it across suspends,
    /// so it must not move even when the owning `StylusCoroutine` does.
    instance: Box<StylusInstance>,
    /// Set once the program yields [`Suspend::Unwind`]: the coroutine is then parked inside
    /// wasmer's unwinder, which must never return, so resuming is forbidden forever.
    trapped: bool,
}

// SAFETY: not truly `Send` (the coroutine's closure holds a raw pointer into the box), but
// the stack of launched programs lives in replay's `HostEnv`, whose wasmer `FunctionEnv`
// demands `Send`. SP1 is single-threaded, so the claim is never exercised.
unsafe impl Send for StylusCoroutine {}

impl StylusCoroutine {
    /// # Safety
    ///
    /// `wasmu` is loaded as executable code without validation: it must be a trusted
    /// artifact, serialized by this target's stylus compilation of the activated program.
    pub unsafe fn new(
        wasmu: Bytes,
        args: Vec<u8>,
        compile: CompileConfig,
        config: StylusConfig,
        evm_data: EvmData,
        gas: u64,
    ) -> Self {
        assert_eq!(
            compile.version, config.version,
            "a program compiles and prices at one stylus version"
        );
        assert!(
            !evm_data.tracing,
            "SP1 runs stylus programs without hostio tracing"
        );
        let args_len = args.len() as u32;
        let env = StylusEnv::new(args, compile, config, evm_data);

        // SAFETY: the caller promises `wasmu` is a trusted artifact.
        let mut instance = Box::new(unsafe { StylusInstance::new(wasmu, env) });
        instance.wire_meter(gas);
        instance.set_stack_limit();

        Self {
            coroutine: entrypoint_coroutine(args_len, &mut *instance),
            instance,
            trapped: false,
        }
    }

    /// Runs the program until it suspends or returns. `response` answers the [`EvmRequest`]
    /// the coroutine suspended with, and is `None` on the first resume.
    pub fn resume(&mut self, response: Option<EvmResponse>) -> ProgramResult {
        assert!(
            !self.trapped,
            "resuming a trapped stylus program would return from wasmer's unwinder"
        );
        // SAFETY: first entry, a mid-request suspend, completion and an abandoned trap
        // each leave the context stack balanced (the count seeded at first entry is
        // absorbed by the trampoline's pause).
        let _store_context = unsafe { self.instance.store.coroutine_store_guard() };
        let result = self.coroutine.resume(response);
        self.trapped = matches!(result, CoroutineResult::Yield(Suspend::Unwind(_)));
        result
    }

    /// What the resume leaves the program waiting on: the call it made, or the terminal
    /// request its result takes the shape of.
    pub fn pending_request(&mut self, result: ProgramResult) -> EvmRequest {
        match result {
            ProgramResult::Yield(Suspend::EvmRequest(request)) => request,
            ProgramResult::Yield(Suspend::Unwind(_)) => self.done_request(UserOutcomeKind::Failure),
            ProgramResult::Return(Ok(status)) => self.done_request(outcome_of_status(status)),
            ProgramResult::Return(Err(err)) => {
                unreachable!("a trapped program suspends rather than returning: {err}")
            }
        }
    }

    /// The program's result, shaped as the request replay's loop ends on: the outcome kind as
    /// the request type, and gas left followed by the program's output as the data. `status`
    /// is what the program's way out implies; an `exit_early` status and the resource globals
    /// override it, exactly as wavm's `program_internal__set_done` does.
    fn done_request(&mut self, status: UserOutcomeKind) -> EvmRequest {
        let stack_left = self.instance.stack_left();
        let StylusInstance {
            store,
            function_env,
            ..
        } = &mut *self.instance;

        let env = function_env.as_mut(store);
        let mut status = env.early_exit.unwrap_or(status);
        let mut outs = env.outs.as_slice();

        // A program stopped by its own instrumentation reports nothing: the output it had
        // written is not a result, and the resource it ran out of names the outcome.
        let mut gas_left = match env.gas_left() {
            Ok(gas_left) => gas_left,
            Err(_) => {
                status = UserOutcomeKind::OutOfInk;
                outs = &[];
                Gas(0)
            }
        };
        if stack_left == 0 {
            status = UserOutcomeKind::OutOfStack;
            gas_left = Gas(0);
            outs = &[];
        }

        let mut req_data = Vec::with_capacity(size_of::<u64>() + outs.len());
        req_data.extend(gas_left.to_be_bytes());
        req_data.extend(outs);
        EvmRequest {
            req_type: status as u32,
            req_data,
        }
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

/// What a stylus status code says about the program's outcome, as both the entrypoint's
/// return value and `exit_early`'s argument are read.
pub(super) fn outcome_of_status(status: u32) -> UserOutcomeKind {
    match status {
        0 => UserOutcomeKind::Success,
        _ => UserOutcomeKind::Revert,
    }
}

/// The instantiated program the coroutine runs: owned here, its boxed address captured
/// once by the coroutine's closure. [`InstanceView`](super::InstanceView) is its
/// hostio-time counterpart, borrowed out of a single host call's env.
struct StylusInstance {
    store: Store,
    instance: Instance,
    function_env: FunctionEnv<StylusEnv>,
}

impl StylusInstance {
    /// Deserializes the precompiled program and instantiates it against the `vm_hooks` host,
    /// handing the instance's memory to the env.
    ///
    /// # Safety
    ///
    /// See [`StylusCoroutine::new`].
    unsafe fn new(wasmu: Bytes, env: StylusEnv) -> Self {
        let debug_funcs = env.compile.debug.debug_funcs;

        let mut store = Store::new(Engine::headless());
        store.set_stylus_version(env.compile.version);
        let module = unsafe { Module::deserialize(&store, wasmu) }
            .expect("wasmu is a trusted artifact for this target");
        let function_env = FunctionEnv::new(&mut store, env);
        let imports = host::build_imports(&mut store, &function_env, debug_funcs);
        let instance = Instance::new(&mut store, &module, &imports)
            .expect("the vm_hooks host supplies every import of an activated program");

        let memory = instance
            .exports
            .get_memory("memory")
            .expect("activated programs export their linear memory");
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
        self.set_stack(max_depth);
    }

    fn stack_global(&self) -> Global {
        self.instance
            .exports
            .get_global(STYLUS_STACK_LEFT)
            .unwrap_or_else(|_| panic!("global {STYLUS_STACK_LEFT} does not exist"))
            .clone()
    }
}

impl DepthCheckedMachine for StylusInstance {
    fn stack_left(&mut self) -> u32 {
        self.stack_global()
            .get(&mut self.store)
            .try_into()
            .expect("the stack-left global is an i32")
    }

    fn set_stack(&mut self, size: u32) {
        self.stack_global()
            .set(&mut self.store, size.into())
            .expect("set stack left");
    }
}

/// The coroutine's body: wires the yielder into the requestor, installs the unwinder that
/// turns traps into cooperative suspends, and runs `user_entrypoint`. Nothing executes until
/// the first resume.
fn entrypoint_coroutine(
    args_len: u32,
    instance_pointer: *mut StylusInstance,
) -> Coroutine<Option<EvmResponse>, Suspend, EntrypointResult> {
    Coroutine::with_stack(
        DefaultStack::new(STACK_SIZE).expect("create stylus default stack"),
        move |yielder: &corosensei::Yielder<Option<EvmResponse>, Suspend>,
              _: Option<EvmResponse>| {
            // SAFETY: the pointer targets the box owned by the same `StylusCoroutine` that
            // owns this coroutine: its address survives owner moves, the owner outlives
            // every resume, and no borrow of the instance exists outside the coroutine
            // while the coroutine runs. SP1 is single-threaded.
            let StylusInstance {
                store,
                instance,
                function_env,
            } = unsafe { &mut *instance_pointer };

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
