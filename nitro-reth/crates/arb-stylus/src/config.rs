// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
#[cfg(not(target_family = "wasm"))]
pub use nitro_prover::programs::config::CompileConfig;

use super::Gas;
use crate::Ink;
#[cfg(not(target_family = "wasm"))]
use crate::error::StylusError;

/// Runtime configuration for a Stylus program execution.
#[derive(Clone, Copy, Debug)]
pub struct StylusConfig {
    /// Version the program was compiled against.
    pub version: u16,
    /// Maximum stack depth in words.
    pub max_depth: u32,
    /// Pricing parameters for ink/gas conversion.
    pub pricing: PricingParams,
}

impl Default for StylusConfig {
    fn default() -> Self {
        Self {
            version: 0,
            max_depth: u32::MAX,
            pricing: PricingParams::default(),
        }
    }
}

impl StylusConfig {
    pub const fn new(version: u16, max_depth: u32, ink_price: u32) -> Self {
        Self {
            version,
            max_depth,
            pricing: PricingParams::new(ink_price),
        }
    }
}

/// Pricing parameters for ink/gas conversion.
#[derive(Clone, Copy, Debug)]
pub struct PricingParams {
    /// The price of ink, measured in bips of an EVM gas.
    pub ink_price: u32,
}

impl Default for PricingParams {
    fn default() -> Self {
        Self { ink_price: 1 }
    }
}

impl PricingParams {
    pub const fn new(ink_price: u32) -> Self {
        Self { ink_price }
    }

    /// Convert EVM gas to ink.
    pub fn gas_to_ink(&self, gas: Gas) -> Ink {
        Ink(gas.0.saturating_mul(self.ink_price as u64))
    }

    /// Convert ink to EVM gas.
    pub fn ink_to_gas(&self, ink: Ink) -> Gas {
        Gas(ink.0 / self.ink_price as u64)
    }
}

/// Create a versioned compile config.
///
/// Returns [`StylusError::UnsupportedDictionaryVersion`] when `version`
/// falls outside the range this build understands. The version is read
/// from contract storage and therefore must not panic the executor.
#[cfg(not(target_family = "wasm"))]
pub fn compile_config(version: u16, debug_chain: bool) -> Result<CompileConfig, StylusError> {
    match version {
        0..=3 => Ok(CompileConfig::version(version, debug_chain)),
        _ => Err(StylusError::UnsupportedDictionaryVersion(version)),
    }
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;

    #[test]
    fn unsupported_version_returns_typed_error() {
        let err = compile_config(99, false).expect_err("v99 must be unsupported");
        assert!(
            matches!(err, StylusError::UnsupportedDictionaryVersion(99)),
            "expected UnsupportedDictionaryVersion(99), got {err:?}",
        );
    }

    #[test]
    fn supported_versions_succeed() {
        for v in 0u16..=3 {
            let cfg = compile_config(v, false)
                .unwrap_or_else(|e| panic!("version {v} must be supported, got {e:?}"));
            assert_eq!(cfg.version, v);
        }
    }

    #[test]
    fn version_boundary_above_supported_is_rejected() {
        let err = compile_config(4, false).expect_err("v4 must be unsupported");
        assert!(matches!(err, StylusError::UnsupportedDictionaryVersion(4)));
    }
}
