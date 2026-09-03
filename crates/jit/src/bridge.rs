// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The wire between the two stores: the messages, and the main thread's end.
//!
//! Neither store owns this module. It defines what the two threads say to each
//! other ([`ToCothread`], [`FromCothread`]), both ends of the channel they say
//! it over ([`StylusHostBridge`], [`WorkerChannel`]), and nothing else.
//!
//! The message types are named for the direction they travel, not as a
//! request/response pair: the loaded modules run a request protocol of their
//! own through this same path — `program_request`, `programs__get_request`,
//! `programs__set_response` — and the two have nothing to do with each other.
//!
//! The cothread's end of the *conversation* — the loop that receives a
//! [`ToCothread`], drives the store and replies — is
//! `StylusHostStore::main_loop`, because it is that store
//! it drives. Read the two together: `StylusHostBridge::exchange` sends and
//! blocks, `main_loop` receives and answers.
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
//! **everything in this file runs on the main thread** and only ever sends and
//! receives — nothing here touches the Stylus host store. The code that does
//! runs on the cothread and lives in [`crate::stylus_host`]. If something here
//! ever reaches that store directly, the boundary has been broken.

use std::sync::{
    Arc, Mutex,
    mpsc::{Receiver, SyncSender, sync_channel},
};

use eyre::{Result, bail};
use wasmer::{AsStoreRef, Memory, Value};

/// The replay memory a parked thread lends the cothread, as base and length.
///
/// `replay.wasm` lives in the main thread's store, but `user_host` runs on the
/// cothread and must read its calldata and write its results. The two threads
/// strictly alternate — the main thread is blocked in `recv` for the whole time
/// the cothread holds this — so the pointer cannot be invalidated by a
/// concurrent `memory.grow` while it is in use.
///
/// # Why not a `Memory` and its `Store`
///
/// Because neither survives the crossing, and it is worth saying so before
/// someone tries:
///
/// - A [`Memory`] is a `StoreHandle` — an index into *its own store's* arena.
///   The cothread holds the Stylus host store, not the replay store, so
///   resolving one there is the wrong-arena mispairing
///   [`crate::stylus_host::StylusHostStore`] exists to prevent.
/// - The replay `Store` cannot come along. It is mutably borrowed by the live
///   wasm call at the moment the window is captured, so it cannot be moved.
/// - Nor can a borrow of it. `Store` is `Send + Sync`, so `&Store` *would* be
///   `Send`, but it carries a lifetime — and this value has to be stored in
///   `StylusHostEnv` via `CallerModule::Parked`, where `FunctionEnv<T>`'s
///   `T: Any + 'static` bound admits nothing borrowed.
///
/// # Safety
///
/// Only valid while the thread that produced it is parked waiting for the
/// cothread's reply. It is captured afresh on every crossing rather than
/// cached, so a memory that grew between crossings is picked up.
#[derive(Clone, Copy)]
pub struct RawCallerMemory {
    ptr: *mut u8,
    len: usize,
    /// The thread that captured this, so a debug build can catch the one
    /// misuse that is mechanically checkable — see [`Self::check_owner`].
    #[cfg(debug_assertions)]
    owner: std::thread::ThreadId,
}

// SAFETY: see the type's documentation — the owning thread is quiesced for the
// entire lifetime of the window.
unsafe impl Send for RawCallerMemory {}

impl RawCallerMemory {
    /// Captures the current base and length of `memory`.
    ///
    /// # Safety
    ///
    /// The caller must park the thread owning `memory` before handing this
    /// over, and must not resume it until the window is out of use.
    pub unsafe fn capture(memory: &Memory, store: &impl wasmer::AsStoreRef) -> Self {
        let view = memory.view(store);
        Self {
            ptr: view.data_ptr(),
            len: view.data_size() as usize,
            #[cfg(debug_assertions)]
            owner: std::thread::current().id(),
        }
    }

    /// The real invariant — "the owning thread is parked" — cannot be observed
    /// from here. This checks the one consequence that can be: reaching the
    /// window *from* the owning thread means that thread is plainly running,
    /// so it is not parked. Debug-only, because `read` and `write` are the
    /// hottest functions on the hostio path.
    #[inline]
    fn check_owner(&self) {
        #[cfg(debug_assertions)]
        debug_assert_ne!(
            std::thread::current().id(),
            self.owner,
            "caller memory used on the thread that captured it, which therefore \
             is not parked; the pointer may have been invalidated by a grow",
        );
    }

    fn bounds(&self, ptr: u32, len: usize) -> Result<usize> {
        let start = ptr as usize;
        match start.checked_add(len) {
            Some(end) if end <= self.len => Ok(start),
            _ => bail!(
                "out of bounds access at {ptr} for {len} bytes in a {} byte memory",
                self.len
            ),
        }
    }

    // `pub(crate)` rather than private because the hostios that call these live
    // in `stylus_host`, on the other side of the wire.
    pub(crate) fn read(&self, ptr: u32, buf: &mut [u8]) -> Result<()> {
        self.check_owner();
        let start = self.bounds(ptr, buf.len())?;
        // SAFETY: bounds-checked above, and the owning thread is parked.
        unsafe { buf.copy_from_slice(std::slice::from_raw_parts(self.ptr.add(start), buf.len())) };
        Ok(())
    }

    pub(crate) fn write(&self, ptr: u32, buf: &[u8]) -> Result<()> {
        self.check_owner();
        let start = self.bounds(ptr, buf.len())?;
        // SAFETY: bounds-checked above, and the owning thread is parked.
        unsafe {
            std::slice::from_raw_parts_mut(self.ptr.add(start), buf.len()).copy_from_slice(buf)
        };
        Ok(())
    }
}

/// What the main thread asks the cothread to do.
///
/// Named for the direction it travels rather than for being a "request",
/// because the loaded modules have a request protocol of their own —
/// `program_request`, `programs__get_request`, `programs__set_response` — that
/// runs through this very call path and means something else entirely. These
/// three are jit's own thread-to-thread messages and mean nothing to those
/// modules.
pub(crate) enum ToCothread {
    /// Run an export of `user_host.wasm` on behalf of the parked caller.
    CallUserHost {
        export: String,
        args: Vec<Value>,
        caller: RawCallerMemory,
    },
    /// Enter a linked program's entry point.
    EnterProgram { module: u32, args_len: u32 },
    /// Resume the parked `program_request`, which returns this id.
    Resume(u32),
}

/// What the cothread reports back. The other direction of [`ToCothread`].
#[derive(Debug)]
pub(crate) enum FromCothread {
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
/// The caller-facing half of [`FromCothread`], with failures already turned
/// into `Err` and `Returned` — which cannot arise here — ruled out.
#[derive(Debug, PartialEq, Eq)]
pub enum Outcome {
    Parked(u32),
    Finished(u32),
}

/// The cothread's end of the rendezvous.
///
/// Its inbox carries [`ToCothread`] and its outbox [`FromCothread`]; the
/// [`StylusHostBridge`] holds the mirror image. The receiver sits behind a
/// mutex only so it can be reached through the shared environment; there is no
/// contention, since only the cothread ever receives. The lock is released
/// before dispatching, so the nested dispatch a parked `program_request` runs
/// can take it again.
pub(crate) struct WorkerChannel {
    inbox: Mutex<Receiver<ToCothread>>,
    outbox: SyncSender<FromCothread>,
}

impl WorkerChannel {
    // `pub(crate)` rather than private because the loop that drives this end
    // lives in `stylus_host`, a sibling module, which gets no access to private
    // items here. Nothing outside that loop should call either.
    pub(crate) fn recv(&self) -> Result<ToCothread> {
        let inbox = self.inbox.lock().map_err(|_| eyre::eyre!("poisoned"))?;
        Ok(inbox.recv()?)
    }

    pub(crate) fn send(&self, message: FromCothread) -> Result<()> {
        // SendError carries the undelivered value, and FromCothread holds
        // wasmer Values, so it is not Sync and cannot become an eyre::Report.
        self.outbox
            .send(message)
            .map_err(|_| eyre::eyre!("main thread is gone"))
    }
}

/// The main thread's handle on the cothread that runs the Stylus host.
///
/// Every method here sends a [`ToCothread`] and waits for a [`FromCothread`];
/// none of them touch the cothread's store. The code that does is
/// `StylusHostStore::main_loop`.
///
/// The inbox sits behind a mutex so the handle is `Sync` and can
/// live in a wasmer `FunctionEnv`, which is how `program_exec.wasm`'s imports
/// reach it. Only one thread ever receives, so the lock is never contended.
///
/// Dropping the handle stops the cothread. This is the only sender, so the
/// worker's next `recv` fails and its loop ends; a parked worker unwinds out
/// of the wasm it is suspended in and reaches the same place. No shutdown
/// message and no join: the thread cannot outlive its own store, and nothing
/// here waits on it.
pub struct StylusHostBridge {
    outbox: SyncSender<ToCothread>,
    inbox: Mutex<Receiver<FromCothread>>,
}

impl StylusHostBridge {
    /// Creates the rendezvous: this handle for the main thread, and the
    /// cothread's end to be installed in the store that is about to be moved
    /// over.
    ///
    /// Only [`crate::stylus_host::StylusHostStore::spawn`] should call this —
    /// a `WorkerChannel` with no cothread behind it is a deadlock waiting to
    /// happen. It lives here because both ends are defined here, and it exists
    /// at all so `spawn` can build the pair without reaching into this type's
    /// private fields.
    pub(crate) fn rendezvous() -> (Self, Arc<WorkerChannel>) {
        // Rendezvous channels: the two threads strictly alternate, and a zero
        // capacity is what makes "the other side is parked" true by
        // construction rather than by convention.
        let (to_tx, to_rx) = sync_channel::<ToCothread>(0);
        let (from_tx, from_rx) = sync_channel::<FromCothread>(0);

        let channel = Arc::new(WorkerChannel {
            inbox: Mutex::new(to_rx),
            outbox: from_tx,
        });
        let bridge = Self {
            outbox: to_tx,
            inbox: Mutex::new(from_rx),
        };
        (bridge, channel)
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
        caller: RawCallerMemory,
    ) -> Result<Vec<Value>> {
        match self.exchange(ToCothread::CallUserHost {
            export: export.to_owned(),
            args,
            caller,
        })? {
            FromCothread::Returned(values) => Ok(values),
            FromCothread::Failed(error) => bail!("{export}: {error}"),
            other => bail!("{export}: unexpected reply {other:?}"),
        }
    }

    /// Enters a program, returning once it parks or finishes.
    pub fn enter_program(&self, module: u32, args_len: u32) -> Result<Outcome> {
        self.expect_outcome(ToCothread::EnterProgram { module, args_len })
    }

    /// Resumes a parked program, returning once it parks again or finishes.
    pub fn resume(&self, id: u32) -> Result<Outcome> {
        self.expect_outcome(ToCothread::Resume(id))
    }

    /// Runs a `user_host` export on the cothread, lending it a window onto
    /// `memory` for the duration.
    ///
    /// The window is captured here rather than by the caller so that the one
    /// place it is taken is the one place it is used, and so that every
    /// crossing gets a fresh capture — a memory that grew since the last one
    /// is picked up.
    ///
    /// # Safety
    ///
    /// `memory` must belong to `store`, and both to the calling thread. That
    /// thread blocks for the whole crossing, which is what makes the window
    /// sound.
    pub(crate) unsafe fn call_lending_memory(
        &self,
        memory: &Memory,
        store: &impl AsStoreRef,
        export: &str,
        args: Vec<Value>,
    ) -> Result<Vec<Value>> {
        // SAFETY: the caller's obligation, discharged by the block below.
        let window = unsafe { RawCallerMemory::capture(memory, store) };
        // SAFETY: this thread blocks inside the call for the whole crossing,
        // so the window cannot be invalidated while the cothread holds it.
        unsafe { self.call_user_host(export, args, window) }
    }

    fn exchange(&self, message: ToCothread) -> Result<FromCothread> {
        self.outbox
            .send(message)
            .map_err(|_| eyre::eyre!("cothread is gone"))?;
        let inbox = self.inbox.lock().map_err(|_| eyre::eyre!("poisoned"))?;
        Ok(inbox.recv()?)
    }

    fn expect_outcome(&self, message: ToCothread) -> Result<Outcome> {
        match self.exchange(message)? {
            FromCothread::Parked(id) => Ok(Outcome::Parked(id)),
            FromCothread::Finished(status) => Ok(Outcome::Finished(status)),
            FromCothread::Failed(error) => bail!("cothread: {error}"),
            other => bail!("cothread: unexpected reply {other:?}"),
        }
    }
}
