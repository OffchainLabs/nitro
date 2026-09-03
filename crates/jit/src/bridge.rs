// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The boundary between the two stores, and the dispatcher that drives it.
//!
//! Neither store owns this module: it is what lets the replay store, on the
//! main thread, drive the Stylus host store, on a cothread.
//!
//! # Why there are two stores at all
//!
//! A Stylus program calls back into Go part-way through executing — a storage
//! read, say — and Go must regain control while the program's frames stay
//! live. The proof machine does this with cothreads: `program_call_main`
//! switches stacks before entering the program, and `program_request` switches
//! back, leaving the program parked (`prover::host::Hostio::body`).
//!
//! Wasmer cannot suspend a call, and a `Store` can be touched by only one
//! thread and cannot move while a call into it is live. So jit parks on a real
//! thread: the cothread owns the Stylus host store, and the main thread — which
//! owns the replay store — talks to it over a rendezvous.
//!
//! The dispatcher is a *primitive*, not a protocol. It knows two requests, run
//! an export and resume, and never inspects a program's request type, status
//! code or gas value. All of that logic lives in the loaded `program_exec.wasm`
//! and `user_host.wasm`, which is the entire point of loading them.
//!
//! # Which thread am I on?
//!
//! The split is load-bearing and easy to blur, so it is a module boundary:
//! [`StylusHostBridge`] and its methods are the **main thread's** handle on the
//! Stylus host store and only ever send and receive, while everything in the
//! `worker` module runs **on the cothread** and is the only code that touches
//! that store.

use std::sync::{
    Arc, Mutex,
    mpsc::{Receiver, SyncSender, sync_channel},
};

use eyre::{Result, bail};
use wasmer::Value;

use crate::stylus_host::{RawWindow, StylusHostStore};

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
///
/// Dropping the handle stops the cothread. This is the only sender, so the
/// worker's next `recv` fails and its loop ends; a parked worker unwinds out
/// of the wasm it is suspended in and reaches the same place. No shutdown
/// message and no join: the thread cannot outlive its own store, and nothing
/// here waits on it.
pub struct StylusHostBridge {
    request_tx: SyncSender<Request>,
    response_rx: Mutex<Receiver<Response>>,
}

impl StylusHostBridge {
    /// Moves the Stylus host store onto a new thread and starts its dispatcher.
    ///
    /// Takes the whole [`StylusHostStore`] rather than a store and an env: the
    /// env is a handle resolved against that particular store, and taking them
    /// as two arguments would let a caller pair mismatched halves.
    ///
    /// The store is built on the calling thread and handed over; `Store` is
    /// `Send`.
    pub fn spawn(host: StylusHostStore) -> Result<Self> {
        let StylusHostStore { mut store, env, .. } = host;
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

        std::thread::Builder::new()
            .name("jit-stylus-host".into())
            // A parked program_request nests another dispatcher on this stack,
            // and a Stylus program may recurse to its configured depth, so the
            // default stack is not enough.
            .stack_size(64 * 1024 * 1024)
            .spawn(move || worker::main_loop(&mut store, &env, &channel))?;

        Ok(Self {
            request_tx,
            response_rx: Mutex::new(response_rx),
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

/// Everything that runs **on** the cothread.
///
/// This module is the only code that touches the cothread's store. Its
/// counterpart above only sends and receives, so if something here is ever
/// reachable from the main thread, the boundary has been broken.
pub(crate) mod worker {
    use eyre::Result;
    use wasmer::{AsStoreMut, FunctionEnv, Store};

    use super::{Request, Response, WorkerChannel};
    use crate::stylus_host::{CallerModule, StylusHostEnv, call_program, call_user_host};

    /// The cothread's top-level loop, with nothing parked.
    pub(super) fn main_loop(
        store: &mut Store,
        env: &FunctionEnv<StylusHostEnv>,
        channel: &WorkerChannel,
    ) {
        // Ends when the handle drops: it holds the only sender, so `recv`
        // then fails.
        while let Ok(request) = channel.recv_request() {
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
    pub(crate) fn park(env: &mut wasmer::FunctionEnvMut<StylusHostEnv>, id: u32) -> Result<u32> {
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
        env: &FunctionEnv<StylusHostEnv>,
        request: Request,
    ) -> Result<Dispatched> {
        match request {
            Request::CallUserHost {
                export,
                args,
                caller,
            } => Ok(Dispatched::Respond(
                match call_user_host(store, env, &export, &args, CallerModule::Parked(caller)) {
                    Ok(values) => Response::Returned(values),
                    Err(error) => Response::Failed(error.to_string()),
                },
            )),
            // A program entered while another is parked nests on this stack,
            // which is how the proof machine's FIFO cothreads behave: the inner
            // program runs to its own park or completion before the outer one
            // resumes.
            Request::EnterProgram { module, args_len } => Ok(Dispatched::Respond(
                Response::Finished(call_program(store, env, module, args_len)?),
            )),
            Request::Resume(id) => Ok(Dispatched::Resume(id)),
        }
    }
}
