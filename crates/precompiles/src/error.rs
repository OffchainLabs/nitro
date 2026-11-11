// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use core::error::Error;

use alloy_primitives::Bytes;
use arb_storage_errors::StorageError;
use revm::precompile::{PrecompileError, PrecompileHalt, PrecompileOutput, PrecompileResult};

/// Result of an Arbitrum precompile handler. Lowered to revm's
/// [`PrecompileResult`] by [`into_revm_result`].
pub type ArbPrecompileResult = Result<PrecompileOutput, ArbPrecompileError>;

/// Errors raised by Arbitrum precompiles.
///
/// `Revert` and `OutOfGas` are user-visible: the transaction reverts and the
/// surrounding block continues. `Fatal` indicates an infrastructure failure
/// (database error, broken storage invariant) and must abort the block.
#[derive(thiserror::Error, Debug)]
pub enum ArbPrecompileError {
    /// User-visible revert. The block continues; the tx reverts.
    #[error("revert: {data:?}")]
    Revert {
        /// Optional Solidity custom-error selector that prefixes `data`.
        selector: Option<[u8; 4]>,
        /// ABI-encoded revert payload returned to the caller.
        data: Bytes,
        /// Precompile gas accounted up to the point of the revert.
        gas_used: u64,
    },

    /// Out of gas during precompile execution. User-visible.
    #[error("out of gas")]
    OutOfGas,

    /// Infrastructure failure. Maps to `PrecompileError::Fatal` so the block
    /// aborts instead of producing a user-visible revert.
    #[error("fatal precompile error: {0}")]
    Fatal(#[source] Box<dyn Error + Send + Sync>),
}

impl ArbPrecompileError {
    /// Wraps any [`Error`] as a [`ArbPrecompileError::Fatal`].
    pub fn fatal<E>(err: E) -> Self
    where
        E: Error + Send + Sync + 'static,
    {
        Self::Fatal(Box::new(err))
    }

    /// Builds a [`Revert`](Self::Revert) carrying empty data and the
    /// current precompile-gas accumulator.
    pub fn empty_revert(gas_used: u64) -> Self {
        Self::Revert {
            selector: None,
            data: Bytes::new(),
            gas_used,
        }
    }

    /// Converts this error into a [`ArbPrecompileResult`], capped by `gas_limit`.
    ///
    /// `Revert` produces a reverted `PrecompileOutput` carrying the configured
    /// selector and payload. `OutOfGas` and `Fatal` stay errors.
    pub fn into_precompile_result(self, gas_limit: u64) -> ArbPrecompileResult {
        match self {
            Self::Revert {
                selector,
                data,
                gas_used,
            } => {
                let payload = match selector {
                    Some(sel) => {
                        let mut bytes = Vec::with_capacity(4 + data.len());
                        bytes.extend_from_slice(&sel);
                        bytes.extend_from_slice(&data);
                        Bytes::from(bytes)
                    }
                    None => data,
                };
                Ok(PrecompileOutput::revert(
                    gas_used.min(gas_limit),
                    payload,
                    0,
                ))
            }
            other => Err(other),
        }
    }
}

impl From<StorageError> for ArbPrecompileError {
    fn from(err: StorageError) -> Self {
        Self::Fatal(Box::new(err))
    }
}

/// Lowers a handler result to revm's: an `Err` `Revert` or `OutOfGas`, or an
/// output spending more than `gas_limit`, halts the frame consuming all gas,
/// and `Fatal` aborts the block. `reservoir` is passed through untouched since
/// Arbitrum precompiles spend no state gas.
pub fn into_revm_result(
    result: ArbPrecompileResult,
    gas_limit: u64,
    reservoir: u64,
) -> PrecompileResult {
    match result {
        // revm charges nothing for an output over its limit.
        Ok(output) if output.status.is_success_or_revert() && output.gas_used > gas_limit => {
            Ok(PrecompileOutput::halt(PrecompileHalt::OutOfGas, reservoir))
        }
        Ok(output) => Ok(PrecompileOutput {
            reservoir,
            ..output
        }),
        Err(ArbPrecompileError::Revert { .. }) => Ok(PrecompileOutput::halt(
            PrecompileHalt::other_static("revert"),
            reservoir,
        )),
        Err(ArbPrecompileError::OutOfGas) => {
            Ok(PrecompileOutput::halt(PrecompileHalt::OutOfGas, reservoir))
        }
        Err(ArbPrecompileError::Fatal(source)) => Err(PrecompileError::Fatal(source.to_string())),
    }
}
