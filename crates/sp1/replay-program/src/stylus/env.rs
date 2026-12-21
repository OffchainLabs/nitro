// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The env a stylus instance's host functions share, and the per-hostio view over it.

use std::ops::{Deref, DerefMut};

use arbutil::{
    benchmark::Benchmark,
    evm::{EvmData, api::VecReader, req::EvmApiRequestor, user::UserOutcomeKind},
};
use prover::programs::{
    config::{CompileConfig, PricingParams, StylusConfig},
    meter::{GasMeteredMachine, MachineMeter, MeterData, MeteredMachine},
};
use wasmer::{FunctionEnvMut, Memory, MemoryView, StoreMut};

use super::ReplayRequestor;

/// Data attached to a stylus program's wasmer `FunctionEnv`, shared by its host functions.
pub struct StylusEnv {
    pub memory: Option<Memory>,
    pub meter: Option<MeterData>,
    pub args: Vec<u8>,
    pub outs: Vec<u8>,
    pub compile: CompileConfig,
    pub config: StylusConfig,
    pub evm_data: EvmData,
    /// `None` until the coroutine's first resume creates the yielder it suspends through.
    pub evm_api: Option<EvmApiRequestor<VecReader, ReplayRequestor>>,
    pub benchmark: Benchmark,
    pub early_exit: Option<UserOutcomeKind>,
}

impl MeteredMachine for StylusEnv {
    fn ink_left(&self) -> MachineMeter {
        let meter = self.meter.as_ref().expect("not metered");
        match meter.status() {
            0 => MachineMeter::Ready(meter.ink()),
            _ => MachineMeter::Exhausted,
        }
    }

    fn set_meter(&mut self, meter: MachineMeter) {
        let vm = self.meter.as_mut().expect("not metered");
        vm.set_ink(meter.ink());
        vm.set_status(meter.status());
    }
}

impl GasMeteredMachine for StylusEnv {
    fn pricing(&self) -> PricingParams {
        self.config.pricing
    }
}

impl StylusEnv {
    pub(super) fn new(
        args: Vec<u8>,
        compile: CompileConfig,
        config: StylusConfig,
        evm_data: EvmData,
    ) -> Self {
        Self {
            memory: None,
            meter: None,
            args,
            outs: Vec::new(),
            compile,
            config,
            evm_api: None,
            evm_data,
            benchmark: Benchmark::default(),
            early_exit: None,
        }
    }
}

/// A hostio's view of the running instance: the env plus the memory and store borrows needed
/// to read and write guest memory. This is what serves the `UserHost` methods.
pub struct InstanceView<'a> {
    env: &'a mut StylusEnv,
    memory: Memory,
    store: StoreMut<'a>,
}

impl<'a> InstanceView<'a> {
    /// The view over the instance currently being invoked, reassembled from its hostio's env.
    pub(crate) fn current(env: &'a mut FunctionEnvMut<'_, StylusEnv>) -> Self {
        let (env, store) = env.data_and_store_mut();
        let memory = env.memory.clone().expect("memory not set in StylusEnv");
        Self { env, memory, store }
    }

    pub fn view(&self) -> MemoryView<'_> {
        self.memory.view(&self.store)
    }
}

impl Deref for InstanceView<'_> {
    type Target = StylusEnv;

    fn deref(&self) -> &Self::Target {
        self.env
    }
}

impl DerefMut for InstanceView<'_> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        self.env
    }
}

impl MeteredMachine for InstanceView<'_> {
    fn ink_left(&self) -> MachineMeter {
        self.env.ink_left()
    }

    fn set_meter(&mut self, meter: MachineMeter) {
        self.env.set_meter(meter);
    }
}

impl GasMeteredMachine for InstanceView<'_> {
    fn pricing(&self) -> PricingParams {
        self.env.pricing()
    }
}
