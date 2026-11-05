// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! The env a stylus instance's host functions share, and the per-hostio view over it.

use std::{
    ops::{Deref, DerefMut},
    sync::{Arc, Mutex},
};

use arbutil::{
    benchmark::Benchmark,
    evm::{EvmData, api::VecReader, req::EvmApiRequestor},
};
use prover::programs::{
    config::{CompileConfig, PricingParams, StylusConfig},
    meter::{GasMeteredMachine, MachineMeter, MeterData, MeteredMachine},
};
use wasmer::{FunctionEnvMut, Memory, MemoryView, StoreMut};

use super::{EvmChannel, ReplayRequestor};

/// Data attached to a stylus program's wasmer `FunctionEnv`, shared by its host functions.
pub struct StylusEnv {
    pub memory: Option<Memory>,
    pub meter: Option<MeterData>,
    pub args: Vec<u8>,
    pub outs: Vec<u8>,
    pub compile: CompileConfig,
    pub config: StylusConfig,
    pub evm_data: EvmData,
    pub evm_api: EvmApiRequestor<VecReader, ReplayRequestor>,
    pub benchmark: Benchmark,
}

impl StylusEnv {
    pub(super) fn new(
        args: Vec<u8>,
        compile: CompileConfig,
        config: StylusConfig,
        evm_data: EvmData,
        channel: Arc<Mutex<EvmChannel>>,
    ) -> Self {
        let requestor = ReplayRequestor::new(channel);
        Self {
            memory: None,
            meter: None,
            args,
            outs: Vec::new(),
            compile,
            config,
            evm_api: EvmApiRequestor::new(requestor, evm_data.storage_cache_limit),
            evm_data,
            benchmark: Benchmark::default(),
        }
    }

    /// Wraps a hostio invocation's env into the [`HostioInfo`] serving the `UserHost` methods.
    pub(crate) fn program<'a>(env: &'a mut FunctionEnvMut<'_, StylusEnv>) -> HostioInfo<'a> {
        let (env, store) = env.data_and_store_mut();
        let memory = env.memory.clone().expect("memory not set in StylusEnv");
        HostioInfo { env, memory, store }
    }
}

/// A hostio invocation's view of its instance: the env plus the memory and store borrows
/// needed to read and write guest memory.
pub struct HostioInfo<'a> {
    pub env: &'a mut StylusEnv,
    pub memory: Memory,
    pub store: StoreMut<'a>,
}

impl HostioInfo<'_> {
    pub fn view(&self) -> MemoryView<'_> {
        self.memory.view(&self.store)
    }
}

impl Deref for HostioInfo<'_> {
    type Target = StylusEnv;

    fn deref(&self) -> &Self::Target {
        self.env
    }
}

impl DerefMut for HostioInfo<'_> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        self.env
    }
}

impl MeteredMachine for HostioInfo<'_> {
    fn ink_left(&self) -> MachineMeter {
        let vm = self.env.meter.as_ref().expect("not metered");
        match vm.status() {
            0 => MachineMeter::Ready(vm.ink()),
            _ => MachineMeter::Exhausted,
        }
    }

    fn set_meter(&mut self, meter: MachineMeter) {
        let vm = self.env.meter.as_mut().expect("not metered");
        vm.set_ink(meter.ink());
        vm.set_status(meter.status());
    }
}

impl GasMeteredMachine for HostioInfo<'_> {
    fn pricing(&self) -> PricingParams {
        self.env.config.pricing
    }
}
