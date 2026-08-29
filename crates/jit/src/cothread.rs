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
//! The dispatcher is a *primitive*, not a protocol. It knows two commands, run
//! an export and resume, and never inspects a request type, a status code or a
//! gas value. All of that logic lives in the loaded `program_exec.wasm` and
//! `user_host.wasm`, which is the entire point of loading them.

use std::sync::{
    Arc, Mutex,
    mpsc::{Receiver, SyncSender, sync_channel},
};

use eyre::{Result, bail};
use wasmer::{AsStoreMut, FunctionEnv, Store, Value};

use crate::wavm_env::{Caller, RawWindow, WavmEnv};

/// What the main thread asks the cothread to do.
pub enum Cmd {
    /// Run an export of `user_host.wasm` on behalf of the parked caller.
    Call {
        export: String,
        args: Vec<Value>,
        caller: RawWindow,
    },
    /// Enter a linked program's entry point.
    CallMain { module: u32, args_len: u32 },
    /// Resume the parked `program_request`, which returns this id.
    Continue(u32),
    /// Stop the cothread.
    Shutdown,
}

/// What the cothread reports back.
#[derive(Debug)]
pub enum Reply {
    /// A `Call` finished with these results.
    Returned(Vec<Value>),
    /// The program parked inside `program_request` with this request id.
    Req(u32),
    /// The program ran to completion with this status.
    Done(u32),
    Failed(String),
}

/// How a `CallMain` or `Continue` ended.
#[derive(Debug, PartialEq, Eq)]
pub enum Outcome {
    /// Parked; the program wants the host to service this request.
    Req(u32),
    /// Finished.
    Done(u32),
}

/// The endpoints the cothread itself holds.
///
/// The receiver sits behind a mutex only so it can be reached through the
/// shared environment; there is no contention, since only the cothread ever
/// receives. The lock is released before dispatching, so the nested dispatch a
/// parked `program_request` runs can take it again.
pub struct Channels {
    commands: Mutex<Receiver<Cmd>>,
    replies: SyncSender<Reply>,
}

impl Channels {
    fn recv(&self) -> Result<Cmd> {
        let commands = self.commands.lock().map_err(|_| eyre::eyre!("poisoned"))?;
        Ok(commands.recv()?)
    }

    fn send(&self, reply: Reply) -> Result<()> {
        // SendError carries the undelivered value, and Cmd holds a raw pointer,
        // so it is not Sync and cannot become an eyre::Report directly.
        self.replies
            .send(reply)
            .map_err(|_| eyre::eyre!("main thread is gone"))
    }
}

/// The main thread's handle on the cothread.
///
/// The reply receiver sits behind a mutex so the handle is `Sync` and can live
/// in a wasmer `FunctionEnv`, which is how `program_exec.wasm`'s imports reach
/// it. Only one thread ever receives, so the lock is never contended.
pub struct Cothread {
    commands: SyncSender<Cmd>,
    replies: Mutex<Receiver<Reply>>,
    thread: Option<std::thread::JoinHandle<()>>,
}

impl Cothread {
    /// Moves `store` onto a new thread and starts its dispatcher.
    ///
    /// The store is built on the calling thread and handed over; `Store` is
    /// `Send`, and jit already relies on that today when it spawns a Stylus
    /// program.
    pub fn spawn(mut store: Store, env: FunctionEnv<WavmEnv>) -> Result<Self> {
        // Rendezvous channels: the two threads strictly alternate, and a zero
        // capacity is what makes "the other side is parked" true by
        // construction rather than by convention.
        let (commands_tx, commands_rx) = sync_channel::<Cmd>(0);
        let (replies_tx, replies_rx) = sync_channel::<Reply>(0);

        let channels = Arc::new(Channels {
            commands: Mutex::new(commands_rx),
            replies: replies_tx,
        });
        env.as_mut(&mut store).set_channels(channels.clone());

        let thread = std::thread::Builder::new()
            .name("jit-cothread".into())
            // A parked program_request nests another dispatcher on this stack,
            // and a Stylus program may recurse to its configured depth, so the
            // default stack is not enough.
            .stack_size(64 * 1024 * 1024)
            .spawn(move || {
                while let Ok(cmd) = channels.recv() {
                    if matches!(cmd, Cmd::Shutdown) {
                        break;
                    }
                    let reply = match dispatch(&mut store, &env, cmd) {
                        // Nothing is parked, so there is nothing to resume:
                        // the two sides disagree about the machine's state.
                        Ok(Handled::Resume(_)) => {
                            Reply::Failed("resume with no program parked".into())
                        }
                        Ok(Handled::Reply(reply)) => reply,
                        Err(error) => Reply::Failed(error.to_string()),
                    };
                    if channels.send(reply).is_err() {
                        break; // the main thread is gone
                    }
                }
            })?;

        Ok(Self {
            commands: commands_tx,
            replies: Mutex::new(replies_rx),
            thread: Some(thread),
        })
    }

    fn exchange(&self, cmd: Cmd) -> Result<Reply> {
        self.commands
            .send(cmd)
            .map_err(|_| eyre::eyre!("cothread is gone"))?;
        let replies = self.replies.lock().map_err(|_| eyre::eyre!("poisoned"))?;
        Ok(replies.recv()?)
    }

    /// Runs a `user_host` export on the cothread, letting it read and write
    /// `caller` — the memory of this, the now-parked, thread.
    ///
    /// # Safety
    ///
    /// `caller` must be a window onto a memory this thread owns. The thread
    /// blocks for the whole call, which is what makes the window sound.
    pub unsafe fn call(
        &self,
        export: &str,
        args: Vec<Value>,
        caller: RawWindow,
    ) -> Result<Vec<Value>> {
        match self.exchange(Cmd::Call {
            export: export.to_owned(),
            args,
            caller,
        })? {
            Reply::Returned(values) => Ok(values),
            Reply::Failed(error) => bail!("{export}: {error}"),
            other => bail!("{export}: unexpected reply {other:?}"),
        }
    }

    /// Enters a program, returning once it parks or finishes.
    pub fn call_main(&self, module: u32, args_len: u32) -> Result<Outcome> {
        self.outcome(Cmd::CallMain { module, args_len })
    }

    /// Resumes a parked program, returning once it parks again or finishes.
    pub fn resume(&self, id: u32) -> Result<Outcome> {
        self.outcome(Cmd::Continue(id))
    }

    fn outcome(&self, cmd: Cmd) -> Result<Outcome> {
        match self.exchange(cmd)? {
            Reply::Req(id) => Ok(Outcome::Req(id)),
            Reply::Done(status) => Ok(Outcome::Done(status)),
            Reply::Failed(error) => bail!("cothread: {error}"),
            other => bail!("cothread: unexpected reply {other:?}"),
        }
    }
}

impl Drop for Cothread {
    fn drop(&mut self) {
        // Non-blocking on purpose. If a program is parked — which is where an
        // error mid-execution leaves things — the cothread is not waiting at
        // its top-level loop and will never take a Shutdown, so a blocking
        // send followed by a join would hang the process instead of reporting
        // the error that got us here. Detaching is safe: the thread owns its
        // store, and dropping the command sender wakes it with a disconnect.
        if self.commands.try_send(Cmd::Shutdown).is_ok()
            && let Some(thread) = self.thread.take()
        {
            let _ = thread.join();
        }
    }
}

/// What handling a command produced.
enum Handled {
    Reply(Reply),
    /// Told to resume; only the parked dispatcher can act on this.
    Resume(u32),
}

/// Handles one command.
/// Both loops share this so that a nested program — a Stylus contract
/// calling another — is entered the same way whether or not something is
/// already parked.
fn dispatch(store: &mut impl AsStoreMut, env: &FunctionEnv<WavmEnv>, cmd: Cmd) -> Result<Handled> {
    match cmd {
        Cmd::Call {
            export,
            args,
            caller,
        } => Ok(Handled::Reply(call_export(
            store,
            env,
            &export,
            &args,
            Caller::Parked(caller),
        ))),
        // A program entered while another is parked nests on this stack, which
        // is how the proof machine's FIFO cothreads behave: the inner program
        // runs to its own park or completion before the outer one resumes.
        Cmd::CallMain { module, args_len } => {
            Ok(Handled::Reply(call_main(store, env, module, args_len)?))
        }
        Cmd::Continue(id) => Ok(Handled::Resume(id)),
        Cmd::Shutdown => bail!("shutdown is handled by the caller"),
    }
}

/// Runs a `user_host` export with `caller` in effect, restoring the previous
/// caller afterwards so nested entries unwind correctly.
fn call_export(
    store: &mut impl AsStoreMut,
    env: &FunctionEnv<WavmEnv>,
    export: &str,
    args: &[Value],
    caller: Caller,
) -> Reply {
    let func = match env.as_ref(store).user_host_export(export) {
        Ok(func) => func.clone(),
        Err(error) => return Reply::Failed(error.to_string()),
    };
    let previous = env.as_mut(store).set_caller(Some(caller));
    let result = func.call(&mut store.as_store_mut(), args);
    env.as_mut(store).set_caller(previous);

    match result {
        Ok(values) => Reply::Returned(values.into()),
        Err(error) => Reply::Failed(error.to_string()),
    }
}

/// Enters a program's entry point. Returns once it parks or finishes; the
/// parking itself happens inside `program_request`, further down this stack.
fn call_main(
    store: &mut impl AsStoreMut,
    env: &FunctionEnv<WavmEnv>,
    module: u32,
    args_len: u32,
) -> Result<Reply> {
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

    // A trap becomes Failure, matching the recovery landing pad WAVM jumps to
    // when its cothread errors.
    Ok(Reply::Done(status.unwrap_or(
        arbutil::evm::user::UserOutcomeKind::Failure as u32,
    )))
}

/// The parked dispatcher, run from inside `program_request`.
///
/// Services calls from the main thread — `get_request`, `set_response` and the
/// rest — by re-entering this store, and returns when told to resume. That
/// re-entry is safe by construction: `user_host::send_request` deliberately
/// holds no Rust borrows across the boundary so that exactly these callbacks
/// can run (`crates/wasm-libraries/user-host/src/program.rs`).
pub fn park(env: &mut wasmer::FunctionEnvMut<WavmEnv>, id: u32) -> Result<u32> {
    let channels = env.data().channels()?;
    channels.send(Reply::Req(id))?;

    let handle = env.as_ref();
    loop {
        let cmd = channels.recv()?;
        match dispatch(env, &handle, cmd) {
            Ok(Handled::Resume(id)) => return Ok(id),
            Ok(Handled::Reply(reply)) => channels.send(reply)?,
            Err(error) => channels.send(Reply::Failed(error.to_string()))?,
        }
    }
}
