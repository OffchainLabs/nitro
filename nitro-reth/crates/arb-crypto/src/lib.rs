// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Guest-side band for the `arbcrypto` host module.
//!
//! On wasm, signature recovery leaves the replay binary through the
//! runner-resolved `arbcrypto.ecrecovery` import (the ABI Go's replay binary
//! consumes). [`install`] registers a provider with the two upstream
//! hooks on the execution path: alloy-consensus's [`CryptoProvider`] (sender
//! recovery) and revm's [`Crypto`] (the ECRECOVER precompile).
//!
//! Natively this crate is empty: with no provider installed, alloy and revm use
//! their built-ins, which share the host's normalize-high-S-then-recover
//! algorithm. Results are identical on both targets.

#![cfg(target_family = "wasm")]

use std::sync::Arc;

use alloy_consensus::crypto::{RecoveryError, backend, backend::CryptoProvider};
use alloy_primitives::{Address, keccak256};
use revm::precompile::{Crypto, PrecompileError, install_crypto};

/// Installs the arbcrypto-backed provider into alloy-consensus and revm.
///
/// Call once at replay startup, before any recovery happens. Panics if either
/// registry already holds a provider: both are set-once globals, and silently
/// leaving a different provider in charge of consensus recovery is the one
/// failure mode this seam must never allow.
pub fn install() {
    backend::install_default_provider(Arc::new(ArbCryptoProvider))
        .unwrap_or_else(|_| panic!("alloy crypto provider already installed"));
    assert!(
        install_crypto(ArbCryptoProvider),
        "revm crypto provider already installed"
    );
}

/// Failure statuses of `arbcrypto.ecrecovery`, mirroring the host's enum
/// (`crates/caller-env/src/arbcrypto.rs`; status 0 is success).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum EcRecoveryError {
    InvalidHashLength,
    InvalidSignatureLength,
    InvalidRecoveryId,
    RecoveryFailed,
    /// The host returned a status this binary doesn't know.
    Unknown(u32),
}

/// Safe wrapper over the raw `arbcrypto.ecrecovery` import.
fn ecrecover(hash: &[u8; 32], sig_with_id: &[u8; 65]) -> Result<[u8; 65], EcRecoveryError> {
    let mut pubkey = [0u8; 65];
    let status = unsafe {
        ecrecovery(
            hash.as_ptr(),
            hash.len() as u32,
            sig_with_id.as_ptr(),
            sig_with_id.len() as u32,
            pubkey.as_mut_ptr(),
        )
    };
    match status {
        0 => Ok(pubkey),
        1 => Err(EcRecoveryError::InvalidHashLength),
        2 => Err(EcRecoveryError::InvalidSignatureLength),
        3 => Err(EcRecoveryError::InvalidRecoveryId),
        4 => Err(EcRecoveryError::RecoveryFailed),
        s => Err(EcRecoveryError::Unknown(s)),
    }
}

#[link(wasm_import_module = "arbcrypto")]
unsafe extern "C" {
    /// Recovers the 65-byte uncompressed public key for `sig` (r ‖ s ‖ recid,
    /// recid 0–3) over the 32-byte prehash, writing it through `pub_ptr` and
    /// returning status 0. High-S signatures are normalized host-side
    /// (ECRECOVER-precompile semantics); EIP-2 strictness is the caller's job.
    fn ecrecovery(
        hash_ptr: *const u8,
        hash_len: u32,
        sig_ptr: *const u8,
        sig_len: u32,
        pub_ptr: *mut u8,
    ) -> u32;
}

/// Routes alloy and revm signature recovery through the `arbcrypto` host module.
#[derive(Debug)]
struct ArbCryptoProvider;

impl CryptoProvider for ArbCryptoProvider {
    fn recover_signer_unchecked(
        &self,
        sig: &[u8; 65],
        msg: &[u8; 32],
    ) -> Result<Address, RecoveryError> {
        let pubkey = ecrecover(msg, sig).map_err(|_| RecoveryError::new())?;
        Ok(Address::from_raw_public_key(&pubkey[1..]))
    }

    fn verify_and_compute_signer_unchecked(
        &self,
        pubkey: &[u8; 65],
        sig: &[u8; 64],
        msg: &[u8; 32],
    ) -> Result<Address, RecoveryError> {
        // The host ABI only recovers; verification = "some recovery id yields
        // this key". Both the host and alloy's built-in path normalize high-S,
        // so results agree across targets. Recids 2/3 (x-reduced r) are
        // astronomically rare but valid, so they are included.
        let mut sig_with_id = [0u8; 65];
        sig_with_id[..64].copy_from_slice(sig);
        for recid in 0..=3u8 {
            sig_with_id[64] = recid;
            if matches!(ecrecover(msg, &sig_with_id), Ok(recovered) if recovered == *pubkey) {
                return Ok(Address::from_raw_public_key(&pubkey[1..]));
            }
        }
        Err(RecoveryError::new())
    }
}

impl Crypto for ArbCryptoProvider {
    fn secp256k1_ecrecover(
        &self,
        sig: &[u8; 64],
        recid: u8,
        msg: &[u8; 32],
    ) -> Result<[u8; 32], PrecompileError> {
        let mut sig_with_id = [0u8; 65];
        sig_with_id[..64].copy_from_slice(sig);
        sig_with_id[64] = recid;
        let pubkey =
            ecrecover(msg, &sig_with_id).map_err(|_| PrecompileError::Secp256k1RecoverFailed)?;
        // Match revm's built-in `ecrecover`: the address as a 32-byte word.
        let mut hash = keccak256(&pubkey[1..]);
        hash[..12].fill(0);
        Ok(hash.0)
    }
}
