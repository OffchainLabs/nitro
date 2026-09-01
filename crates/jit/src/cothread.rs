// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The second stack the library modules need, and the dispatcher that drives it.
//!
//! A Stylus program calls back into Go part-way through executing — a storage
//! read, say — and Go must regain control while the program's frames stay
//! live. The proof machine does this with cothreads: `program_call_main`
//! switches stacks before entering the program, and `program_request` switches
//! back, leaving the program parked (`prover::host::Hostio::body`).
//!
//! Wasmer cannot suspend a call, and a `Store` can be touched by only one
//! thread and cannot move while a call into it is live. So jit parks on a real
//! thread: the cothread owns the store holding `user_host.wasm`,
//! `forward.wasm` and the linked programs, and the main thread — which owns
//! `replay.wasm` and `program_exec.wasm` — talks to it over a rendezvous.
//!
//! The dispatcher is a *primitive*, not a protocol. It knows two requests, run
//! an export and resume, and never inspects a program's request type, status
//! code or gas value. All of that logic lives in the loaded `program_exec.wasm`
//! and `user_host.wasm`, which is the entire point of loading them.
//!
//! # Which thread am I on?
//!
//! The split is load-bearing and easy to blur, so it is a module boundary:
//! [`StylusHostCothread`] and its methods are the **main thread's** handle and
//! only ever send and receive, while everything in the `worker` module runs **on the
//! cothread** and is the only code that touches its store.

use std::sync::{
    Arc, Mutex,
    mpsc::{Receiver, SyncSender, sync_channel},
};

use eyre::{Result, bail};
use wasmer::{FunctionEnv, Store, Value};

use crate::wavm_env::{RawWindow, WavmEnv};

/// What the main thread asks the cothread to do.
///
/// Not to be confused with a *program's* request: [`Response::Parked`] carries
/// the id of one of those, which `programs__get_request` reads. These four are
/// jit's own thread-to-thread messages and mean nothing to the loaded modules.
pub enum Request {
    /// Run an export of `user_host.wasm` on behalf of the parked caller.
    CallUserHost {
        export: String,
        args: Vec<Value>,
        caller: RawWindow,
    },
    /// Enter a linked program's entry point.
    EnterProgram { module: u32, args_len: u32 },
    /// Resume the parked `program_request`, which returns this id.
    Resume(u32),
    /// Stop the cothread.
    Shutdown,
}

/// What the cothread reports back.
#[derive(Debug)]
pub enum Response {
    /// A `CallUserHost` finished with these results.
    Returned(Vec<Value>),
    /// The program stopped inside `program_request` and wants the host to
    /// service the program request with this id.
    Parked(u32),
    /// The program ran to completion with this status.
    Finished(u32),
    Failed(String),
}

/// How entering or resuming a program ended.
///
/// The caller-facing half of [`Response`], with failures already turned into
/// `Err` and `Returned` — which cannot arise here — ruled out.
#[derive(Debug, PartialEq, Eq)]
pub enum Outcome {
    Parked(u32),
    Finished(u32),
}

/// The cothread's end of the rendezvous: it receives requests and sends
/// responses.
///
/// The receiver sits behind a mutex only so it can be reached through the
/// shared environment; there is no contention, since only the cothread ever
/// receives. The lock is released before dispatching, so the nested dispatch a
/// parked `program_request` runs can take it again.
pub struct WorkerChannel {
    request_rx: Mutex<Receiver<Request>>,
    response_tx: SyncSender<Response>,
}

impl WorkerChannel {
    fn recv_request(&self) -> Result<Request> {
        let request_rx = self
            .request_rx
            .lock()
            .map_err(|_| eyre::eyre!("poisoned"))?;
        Ok(request_rx.recv()?)
    }

    fn send_response(&self, response: Response) -> Result<()> {
        // SendError carries the undelivered value, and Request holds a raw
        // pointer, so it is not Sync and cannot become an eyre::Report.
        self.response_tx
            .send(response)
            .map_err(|_| eyre::eyre!("main thread is gone"))
    }
}

/// The main thread's handle on the cothread that runs the Stylus host.
///
/// Every method here sends a [`Request`] and waits for a [`Response`]; none of
/// them touch the cothread's store. The code that does is in `worker`.
///
/// The response receiver sits behind a mutex so the handle is `Sync` and can
/// live in a wasmer `FunctionEnv`, which is how `program_exec.wasm`'s imports
/// reach it. Only one thread ever receives, so the lock is never contended.
pub struct StylusHostCothread {
    request_tx: SyncSender<Request>,
    response_rx: Mutex<Receiver<Response>>,
    thread: Option<std::thread::JoinHandle<()>>,
}

impl StylusHostCothread {
    /// Moves `store` onto a new thread and starts its dispatcher.
    ///
    /// The store is built on the calling thread and handed over; `Store` is
    /// `Send`, and jit already relies on that today when it spawns a Stylus
    /// program.
    pub fn spawn(mut store: Store, env: FunctionEnv<WavmEnv>) -> Result<Self> {
        // Rendezvous channels: the two threads strictly alternate, and a zero
        // capacity is what makes "the other side is parked" true by
        // construction rather than by convention.
        let (request_tx, request_rx) = sync_channel::<Request>(0);
        let (response_tx, response_rx) = sync_channel::<Response>(0);

        let channel = Arc::new(WorkerChannel {
            request_rx: Mutex::new(request_rx),
            response_tx,
        });
        env.as_mut(&mut store).set_channel(channel.clone());

        let thread = std::thread::Builder::new()
            .name("jit-stylus-host".into())
            // A parked program_request nests another dispatcher on this stack,
            // and a Stylus program may recurse to its configured depth, so the
            // default stack is not enough.
            .stack_size(64 * 1024 * 1024)
            .spawn(move || worker::main_loop(&mut store, &env, &channel))?;

        Ok(Self {
            request_tx,
            response_rx: Mutex::new(response_rx),
            thread: Some(thread),
        })
    }

    /// Runs a `user_host` export on the cothread, letting it read and write
    /// `caller` — the memory of this, the now-parked, thread.
    ///
    /// # Safety
    ///
    /// `caller` must be a window onto a memory this thread owns. The thread
    /// blocks for the whole call, which is what makes the window sound.
    pub unsafe fn call_user_host(
        &self,
        export: &str,
        args: Vec<Value>,
        caller: RawWindow,
    ) -> Result<Vec<Value>> {
        match self.exchange(Request::CallUserHost {
            export: export.to_owned(),
            args,
            caller,
        })? {
            Response::Returned(values) => Ok(values),
            Response::Failed(error) => bail!("{export}: {error}"),
            other => bail!("{export}: unexpected response {other:?}"),
        }
    }

    /// Enters a program, returning once it parks or finishes.
    pub fn enter_program(&self, module: u32, args_len: u32) -> Result<Outcome> {
        self.expect_outcome(Request::EnterProgram { module, args_len })
    }

    /// Resumes a parked program, returning once it parks again or finishes.
    pub fn resume(&self, id: u32) -> Result<Outcome> {
        self.expect_outcome(Request::Resume(id))
    }

    fn exchange(&self, request: Request) -> Result<Response> {
        self.request_tx
            .send(request)
            .map_err(|_| eyre::eyre!("cothread is gone"))?;
        let response_rx = self
            .response_rx
            .lock()
            .map_err(|_| eyre::eyre!("poisoned"))?;
        Ok(response_rx.recv()?)
    }

    fn expect_outcome(&self, request: Request) -> Result<Outcome> {
        match self.exchange(request)? {
            Response::Parked(id) => Ok(Outcome::Parked(id)),
            Response::Finished(status) => Ok(Outcome::Finished(status)),
            Response::Failed(error) => bail!("cothread: {error}"),
            other => bail!("cothread: unexpected response {other:?}"),
        }
    }
}

impl Drop for StylusHostCothread {
    fn drop(&mut self) {
        // Non-blocking on purpose. If a program is parked — which is where an
        // error mid-execution leaves things — the cothread is not waiting at
        // its top-level loop and will never take a Shutdown, so a blocking
        // send followed by a join would hang the process instead of reporting
        // the error that got us here. Detaching is safe: the thread owns its
        // store, and dropping the request sender wakes it with a disconnect.
        if self.request_tx.try_send(Request::Shutdown).is_ok()
            && let Some(thread) = self.thread.take()
        {
            let _ = thread.join();
        }
    }
}

/// Everything that runs **on** the cothread.
///
/// This module is the only code that touches the cothread's store. Its
/// counterpart above only sends and receives, so if something here is ever
/// reachable from the main thread, the boundary has been broken.
pub(crate) mod worker {
    use eyre::{Result, bail};
    use wasmer::{AsStoreMut, FunctionEnv, Store, Value};

    use super::{Request, Response, WorkerChannel};
    use crate::wavm_env::{Caller, WavmEnv};

    /// The cothread's top-level loop, with nothing parked.
    pub(super) fn main_loop(
        store: &mut Store,
        env: &FunctionEnv<WavmEnv>,
        channel: &WorkerChannel,
    ) {
        while let Ok(request) = channel.recv_request() {
            if matches!(request, Request::Shutdown) {
                break;
            }
            let response = match dispatch(store, env, request) {
                // Nothing is parked, so there is nothing to resume: the two
                // sides disagree about the state of the machine.
                Ok(Dispatched::Resume(_)) => {
                    Response::Failed("resume with no program parked".into())
                }
                Ok(Dispatched::Respond(response)) => response,
                Err(error) => Response::Failed(error.to_string()),
            };
            if channel.send_response(response).is_err() {
                break; // the main thread is gone
            }
        }
    }

    /// The dispatcher a parked program runs, entered from `program_request`.
    ///
    /// Services calls from the main thread — `get_request`, `set_response` and
    /// the rest — by re-entering this store, and returns when told to resume.
    /// That re-entry is safe by construction: `user_host::send_request`
    /// deliberately holds no Rust borrows across the boundary so that exactly
    /// these callbacks can run
    /// (`crates/wasm-libraries/user-host/src/program.rs`).
    pub(crate) fn park(env: &mut wasmer::FunctionEnvMut<WavmEnv>, id: u32) -> Result<u32> {
        let channel = env.data().channel()?;
        channel.send_response(Response::Parked(id))?;

        let handle = env.as_ref();
        loop {
            let request = channel.recv_request()?;
            match dispatch(env, &handle, request) {
                Ok(Dispatched::Resume(id)) => return Ok(id),
                Ok(Dispatched::Respond(response)) => channel.send_response(response)?,
                Err(error) => channel.send_response(Response::Failed(error.to_string()))?,
            }
        }
    }

    /// What handling one request produced.
    enum Dispatched {
        /// Reply with this and keep serving.
        Respond(Response),
        /// Told to resume; only a parked dispatcher can act on this.
        Resume(u32),
    }

    /// Handles one request.
    ///
    /// Both loops share this so that a nested program — a Stylus contract
    /// calling another — is entered the same way whether or not something is
    /// already parked.
    fn dispatch(
        store: &mut impl AsStoreMut,
        env: &FunctionEnv<WavmEnv>,
        request: Request,
    ) -> Result<Dispatched> {
        match request {
            Request::CallUserHost {
                export,
                args,
                caller,
            } => Ok(Dispatched::Respond(run_export(
                store,
                env,
                &export,
                &args,
                Caller::Parked(caller),
            ))),
            // A program entered while another is parked nests on this stack,
            // which is how the proof machine's FIFO cothreads behave: the inner
            // program runs to its own park or completion before the outer one
            // resumes.
            Request::EnterProgram { module, args_len } => Ok(Dispatched::Respond(run_program(
                store, env, module, args_len,
            )?)),
            Request::Resume(id) => Ok(Dispatched::Resume(id)),
            Request::Shutdown => bail!("shutdown is handled by the caller"),
        }
    }

    /// Runs a `user_host` export with `caller` in effect, restoring the
    /// previous caller afterwards so nested entries unwind correctly.
    fn run_export(
        store: &mut impl AsStoreMut,
        env: &FunctionEnv<WavmEnv>,
        export: &str,
        args: &[Value],
        caller: Caller,
    ) -> Response {
        let func = match env.as_ref(store).user_host_export(export) {
            Ok(func) => func.clone(),
            Err(error) => return Response::Failed(error.to_string()),
        };
        let previous = env.as_mut(store).set_caller(Some(caller));
        let result = func.call(&mut store.as_store_mut(), args);
        env.as_mut(store).set_caller(previous);

        match result {
            Ok(values) => Response::Returned(values.into()),
            Err(error) => Response::Failed(error.to_string()),
        }
    }

    /// Enters a program's entry point. Returns once it parks or finishes; the
    /// parking itself happens inside [`park`], further down this stack.
    fn run_program(
        store: &mut impl AsStoreMut,
        env: &FunctionEnv<WavmEnv>,
        module: u32,
        args_len: u32,
    ) -> Result<Response> {
        let entry = {
            let data = env.as_ref(store);
            data.program_instance(module as usize)?
                .exports
                .get_typed_function::<u32, u32>(store, prover::programs::STYLUS_ENTRY_POINT)?
        };

        let previous = env
            .as_mut(store)
            .set_caller(Some(Caller::Program(module as usize)));
        let status = entry.call(&mut store.as_store_mut(), args_len);
        env.as_mut(store).set_caller(previous);

        // A trap becomes Failure, matching the recovery landing pad WAVM jumps
        // to when its cothread errors.
        Ok(Response::Finished(status.unwrap_or(
            arbutil::evm::user::UserOutcomeKind::Failure as u32,
        )))
    }
}
