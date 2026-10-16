// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::Bytes;
use arb_precompiles::{ArbPrecompileError, into_revm_result};
use arb_storage_errors::{DatabaseError, StorageError};
use revm::{
    handler::precompile_output_to_interpreter_result,
    interpreter::InstructionResult,
    precompile::{PrecompileError, PrecompileHalt, PrecompileOutput},
};

#[test]
fn revert_round_trips_through_revm_mapper() {
    let payload = Bytes::from_static(b"reason");
    let selector = [0x12u8, 0x34, 0x56, 0x78];
    let err = ArbPrecompileError::Revert {
        selector: Some(selector),
        data: payload.clone(),
        gas_used: 123,
    };

    let output = err.into_precompile_result(10_000).expect("ok-revert");
    assert!(output.is_revert());
    assert_eq!(output.gas_used, 123);
    let bytes = output.bytes.as_ref();
    assert_eq!(&bytes[..4], &selector);
    assert_eq!(&bytes[4..], payload.as_ref());
}

#[test]
fn revert_caps_gas_used_at_gas_limit() {
    let err = ArbPrecompileError::Revert {
        selector: None,
        data: Bytes::new(),
        gas_used: 5_000,
    };
    let output = err.into_precompile_result(1_000).expect("ok-revert");
    assert!(output.is_revert());
    assert_eq!(output.gas_used, 1_000);
}

#[test]
fn out_of_gas_maps_to_revm_out_of_gas_halt() {
    let output = into_revm_result(Err(ArbPrecompileError::OutOfGas), 10_000, 0).expect("ok-halt");
    assert_eq!(output.halt_reason(), Some(&PrecompileHalt::OutOfGas));
}

#[test]
fn propagated_revert_maps_to_revm_halt() {
    let output =
        into_revm_result(Err(ArbPrecompileError::empty_revert(7)), 10_000, 0).expect("ok-halt");
    assert!(output.is_halt());
    assert!(!output.halt_reason().unwrap().is_oog());
}

#[test]
fn reservoir_passes_through_unchanged() {
    let output = ArbPrecompileError::empty_revert(7).into_precompile_result(10_000);
    assert_eq!(into_revm_result(output, 10_000, 42).unwrap().reservoir, 42);
}

// revm charges nothing for an output over its limit, so it must burn all gas.
#[test]
fn output_over_gas_limit_burns_all_gas() {
    let limit = 1_000;
    for output in [
        PrecompileOutput::new(limit + 1, Bytes::from_static(b"out"), 0),
        PrecompileOutput::revert(limit + 1, Bytes::from_static(b"out"), 0),
    ] {
        let output = into_revm_result(Ok(output), limit, 0).expect("ok-halt");
        let result = precompile_output_to_interpreter_result(output, limit);
        assert_eq!(result.result, InstructionResult::PrecompileOOG);
        assert_eq!(result.gas.remaining(), 0);
        assert!(result.output.is_empty());
    }
}

#[test]
fn output_at_gas_limit_is_charged_in_full() {
    let limit = 1_000;
    let output = PrecompileOutput::new(limit, Bytes::from_static(b"out"), 0);
    let output = into_revm_result(Ok(output), limit, 0).expect("ok-success");
    let result = precompile_output_to_interpreter_result(output, limit);
    assert_eq!(result.result, InstructionResult::Return);
    assert_eq!(result.gas.remaining(), 0);
    assert_eq!(result.output.as_ref(), b"out");
}

#[test]
fn fatal_propagates_source_via_display() {
    #[derive(Debug, thiserror::Error)]
    #[error("disk on fire: {0}")]
    struct DiskFire(&'static str);

    let err = ArbPrecompileError::fatal(DiskFire("hot"));
    let display = format!("{err}");
    assert!(display.contains("disk on fire: hot"));

    match into_revm_result(Err(err), 10_000, 0).expect_err("fatal") {
        PrecompileError::Fatal(msg) => assert!(msg.contains("disk on fire: hot")),
        other => panic!("expected Fatal, got {other:?}"),
    }
}

#[test]
fn storage_error_converts_to_fatal() {
    let storage_err = StorageError::Invariant("queue read past next_put");
    let arb_err: ArbPrecompileError = storage_err.into();
    assert!(matches!(arb_err, ArbPrecompileError::Fatal(_)));
    let display = format!("{arb_err}");
    assert!(display.contains("queue read past next_put"));
}

#[test]
fn database_error_chain_surfaces_in_fatal_display() {
    let db_err = DatabaseError::custom(std::io::Error::other("db gone"));
    let arb_err: ArbPrecompileError = StorageError::Database(db_err).into();
    let display = format!("{arb_err}");
    assert!(display.contains("db gone"));
}
