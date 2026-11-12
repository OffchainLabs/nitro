// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use core::time::Duration;
use std::str;

use arbutil::evm::{
    EvmData,
    api::{Gas, Ink},
};
use prover::programs::{
    DEFAULT_SINGLEPASS_OUTPUT_SIZE_LIMIT,
    config::{CompileConfig, PricingParams},
    prelude::StylusConfig,
};
use stylus::native;
use wasmer::sys::Target;

use crate::stylus_backend::exec_wasm;

const EVM_API_METHOD_REQ_OFFSET: u32 = 0x10000000;

const STYLUS_VERSION: u16 = 4;

const NUMBER_OF_BENCHMARK_RUNS: u32 = 7;
const NUMBER_OF_TOP_AND_BOTTOM_RUNS_TO_DISCARD: u32 = 2;

fn check_result(req_type: u32, req_data: &[u8]) {
    let _ = match str::from_utf8(req_data) {
        Ok(v) => v,
        Err(e) => panic!("Invalid UTF-8 sequence: {}", e),
    };

    match req_type {
        0 => return,
        1 => panic!("ErrExecutionReverted user revert"),
        2 => panic!("ErrExecutionReverted user failure"),
        3 => panic!("ErrOutOfGas user out of ink"),
        4 => panic!("ErrDepth user out of stack"),
        _ => panic!("ErrExecutionReverted user unknown"),
    }
}

fn run(compiled_module: Vec<u8>) -> (Duration, Ink) {
    let stylus = StylusConfig {
        version: STYLUS_VERSION,
        max_depth: 10000,
        pricing: PricingParams { ink_price: 1 },
    };

    // The whole gas allowance, so a scenario is never cut short by metering.
    let ink = stylus.pricing.gas_to_ink(Gas(u64::MAX));

    let mut program = exec_wasm(
        compiled_module.into(),
        Vec::from([0u8; 32]),
        CompileConfig::version(STYLUS_VERSION, true),
        stylus,
        EvmData::default(),
        ink,
    )
    .unwrap();

    program.wait_next_message().unwrap();
    let (msg, _) = program.last_message().unwrap();
    if msg.req_type >= EVM_API_METHOD_REQ_OFFSET {
        // Scenarios are self-contained: a program that called out to the host
        // would need its request answered before it could finish.
        panic!("unsupported request type {:?}", msg.req_type);
    }
    program.wait_done().unwrap();

    // A terminal request is gas_left followed by the program's return data.
    check_result(msg.req_type, &msg.req_data[8..]);

    (msg.benchmark.elapsed_total, msg.benchmark.ink_total)
}

pub fn benchmark(wat: Vec<u8>) -> eyre::Result<()> {
    let wasm = wasmer::wat2wasm(&wat)?;

    let compiled_module = native::compile(
        &wasm,
        STYLUS_VERSION,
        true,
        Target::default(),
        false,
        Some(DEFAULT_SINGLEPASS_OUTPUT_SIZE_LIMIT),
    )?;

    let mut durations: Vec<Duration> = Vec::new();
    let mut ink_spent = Ink(0);
    for i in 0..NUMBER_OF_BENCHMARK_RUNS {
        print!("Run {:?}, ", i);
        let (duration_run, ink_spent_run) = run(compiled_module.clone());
        durations.push(duration_run);
        ink_spent = ink_spent_run;
        println!(
            "duration: {:?}, ink_spent: {:?}",
            duration_run, ink_spent_run
        );
    }

    // discard top and bottom runs
    durations.sort();
    let l = NUMBER_OF_TOP_AND_BOTTOM_RUNS_TO_DISCARD as usize;
    let r = NUMBER_OF_BENCHMARK_RUNS as usize - NUMBER_OF_TOP_AND_BOTTOM_RUNS_TO_DISCARD as usize;
    durations = durations[l..r].to_vec();

    let avg_duration = durations.iter().sum::<Duration>() / (r - l) as u32;
    let avg_ink_spent_per_nano_second = ink_spent.0 / avg_duration.as_nanos() as u64;
    println!("After discarding top and bottom runs: ");
    println!(
        "avg_duration: {:?}, avg_ink_spent_per_nano_second: {:?}",
        avg_duration, avg_ink_spent_per_nano_second
    );

    Ok(())
}
