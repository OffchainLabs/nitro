// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Fixtures for the `arbcrypto` host imports

use alloy_primitives::{Address, B256, address, b256};

/// Payload hashed by the keccak section; the wasm runner asserts the host saw
/// exactly these bytes.
pub const KECCAK_PAYLOAD: &[u8] = b"arb-replay keccak fixture payload";

/// Inputs and expected signer for the ecrecovery section. Deterministically
/// generated: key = keccak("arb-replay ecrecovery fixture key"), message =
/// keccak("arb-replay ecrecovery fixture message"), RFC 6979 signing (low-S).
/// The native run asserts real recovery reproduces `signer`, which keeps
/// every field honest.
pub const ECRECOVER_FIXTURE: EcRecoverFixture = EcRecoverFixture {
    hash: b256!("0xff92d5e771bfe546d29d0555b07d3748c5ed6e9e9c0e554bc75950c15f3783d8"),
    r: b256!("0x6ac129afc52bd1f533216106a8691f23ac97005febcad917184fce855582dc68"),
    s: b256!("0x733d75149b8abadda3674621520f172d6ccd6ad3cedb558d1952a42e23daf97b"),
    odd_y_parity: false,
    signer: address!("0x7cA931D6B377A645ACb1357B568CCfF34f6550Ce"),
};

pub struct EcRecoverFixture {
    pub hash: B256,
    pub r: B256,
    pub s: B256,
    pub odd_y_parity: bool,
    pub signer: Address,
}
