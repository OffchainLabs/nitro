// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Runs a Stylus program on its own thread and relays its host requests.
//!
//! This used to live in `crates/jit`, back when jit implemented the Stylus
//! host itself. jit now runs the machine's own `user_host.wasm` instead, and
//! cannot report what this tool needs — the benchmark counters live inside
//! that module's linear memory — so the machinery moved to its only consumer.

#![allow(clippy::too_many_arguments)]

use std::{
    sync::{
        Arc,
        mpsc::{self, Receiver, SyncSender},
    },
    thread,
    thread::JoinHandle,
    time::Duration,
};

use arbutil::{
    benchmark::Benchmark,
    evm::{
        EvmData,
        api::{EVM_API_METHOD_REQ_OFFSET, EvmApiMethod, Gas, Ink, VecReader},
        req::{EvmApiRequestor, RequestHandler},
        user::UserOutcome,
    },
};
use eyre::{Result, bail, eyre};
use prover::programs::prelude::*;
use stylus::{native::NativeInstance, run::RunProgram};

struct MessageToCothread {
    result: Vec<u8>,
    raw_data: Vec<u8>,
    cost: Gas,
}

#[derive(Clone)]
pub struct MessageFromCothread {
    pub req_type: u32,
    pub req_data: Vec<u8>,
    pub benchmark: Benchmark,
}

struct CothreadRequestor {
    tx: SyncSender<MessageFromCothread>,
    rx: Receiver<MessageToCothread>,
}

impl RequestHandler<VecReader> for CothreadRequestor {
    fn request(
        &mut self,
        req_type: EvmApiMethod,
        req_data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        let msg = MessageFromCothread {
            req_type: req_type as u32 + EVM_API_METHOD_REQ_OFFSET,
            req_data: req_data.as_ref().to_vec(),
            benchmark: Benchmark::default(),
        };

        if let Err(error) = self.tx.send(msg) {
            panic!("failed sending request from cothread: {error}");
        }
        match self.rx.recv_timeout(Duration::from_secs(5)) {
            Ok(response) => (
                response.result,
                VecReader::new(response.raw_data),
                response.cost,
            ),
            Err(_) => panic!("no response from main thread"),
        }
    }
}

pub struct CothreadHandler {
    rx: Receiver<MessageFromCothread>,
    thread: Option<JoinHandle<Result<()>>>,
    last_request: Option<(MessageFromCothread, u32)>,
}

impl CothreadHandler {
    pub fn wait_next_message(&mut self) -> Result<()> {
        let msg = self.rx.recv_timeout(Duration::from_secs(10));
        let Ok(msg) = msg else {
            bail!("did not receive message");
        };
        self.last_request = Some((msg, 0x33333333)); // TODO: Ids
        Ok(())
    }

    pub fn wait_done(&mut self) -> Result<()> {
        let status = self.thread.take().ok_or_else(|| eyre!("no child"))?.join();
        match status {
            Ok(res) => res,
            Err(_) => bail!("failed joining child process"),
        }
    }

    pub fn last_message(&self) -> Result<(MessageFromCothread, u32)> {
        self.last_request
            .clone()
            .ok_or_else(|| eyre!("no message waiting"))
    }
}

/// Executes a wasm on a new thread
pub fn exec_wasm(
    module: Arc<[u8]>,
    calldata: Vec<u8>,
    compile: CompileConfig,
    config: StylusConfig,
    evm_data: EvmData,
    ink: Ink,
) -> Result<CothreadHandler> {
    let (tothread_tx, tothread_rx) = mpsc::sync_channel::<MessageToCothread>(0);
    let (fromthread_tx, fromthread_rx) = mpsc::sync_channel::<MessageFromCothread>(0);

    let cothread = CothreadRequestor {
        tx: fromthread_tx,
        rx: tothread_rx,
    };

    let evm_api = EvmApiRequestor::new(cothread, evm_data.storage_cache_limit);

    let mut instance =
        unsafe { NativeInstance::deserialize(&module, compile.clone(), evm_api, evm_data) }?;

    let thread = thread::spawn(move || {
        let outcome = instance.run_main(&calldata, config, ink);

        let ink_left = match outcome.as_ref() {
            Ok(UserOutcome::OutOfStack) | Ok(UserOutcome::NativeStackOverflow) => Ink(0), /* take all ink when out of stack */
            _ => instance.ink_left().into(),
        };

        let outcome = match outcome {
            Err(e) | Ok(UserOutcome::Failure(e)) => UserOutcome::Failure(e.wrap_err("call failed")),
            Ok(outcome) => outcome,
        };

        let (out_kind, data) = outcome.into_data();
        let gas_left = config.pricing.ink_to_gas(ink_left);

        let mut output = Vec::with_capacity(8 + data.len());
        output.extend(gas_left.to_be_bytes());
        output.extend(data);

        let msg = MessageFromCothread {
            req_data: output,
            req_type: out_kind as u32,
            benchmark: instance.env().benchmark,
        };
        instance
            .env_mut()
            .evm_api
            .request_handler()
            .tx
            .send(msg)
            .map_err(|_| eyre!("failed sending message to thread"))
    });

    // `tothread_tx` is deliberately dropped here. Answering a program's host
    // requests is not something this tool does — a scenario that called out
    // would panic in `run` — and dropping the sender makes the program's wait
    // for a reply fail at once instead of after a timeout.
    drop(tothread_tx);

    Ok(CothreadHandler {
        rx: fromthread_rx,
        thread: Some(thread),
        last_request: None,
    })
}
