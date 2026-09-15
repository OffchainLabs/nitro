//! Fixtures shared between the replay guest binary and its runner test.

use alloy_primitives::{Address, B256, address, b256};

/// Payload hashed by the keccak section; the wasm runner asserts the host saw
/// exactly these bytes.
pub const KECCAK_PAYLOAD: &[u8] = b"arb-replay keccak fixture payload";

/// Inputs and expected signer for the ecrecovery section. Deterministically
/// generated: key = keccak("arb-replay ecrecovery fixture key"), message =
/// keccak("arb-replay ecrecovery fixture message"), RFC 6979 signing (low-S).
pub struct EcRecoverFixture {
    pub hash: B256,
    pub r: B256,
    pub s: B256,
    pub odd_y_parity: bool,
    pub signer: Address,
}

/// The canonical ecrecovery fixture; the native run asserts real recovery
/// reproduces `signer`, which keeps every field honest.
pub const ECRECOVER_FIXTURE: EcRecoverFixture = EcRecoverFixture {
    hash: b256!("0xff92d5e771bfe546d29d0555b07d3748c5ed6e9e9c0e554bc75950c15f3783d8"),
    r: b256!("0x6ac129afc52bd1f533216106a8691f23ac97005febcad917184fce855582dc68"),
    s: b256!("0x733d75149b8abadda3674621520f172d6ccd6ad3cedb558d1952a42e23daf97b"),
    odd_y_parity: false,
    signer: address!("0x7cA931D6B377A645ACb1357B568CCfF34f6550Ce"),
};

/// A minimal activatable Stylus program: an exported memory and the entrypoint.
/// The guest compiles and activates it; the runner test recompiles it to assert
/// the guest marshaled exactly these bytes to `programs.activate_v2`.
pub const ACTIVATE_FIXTURE_WAT: &str = r#"
(module
    (memory (export "memory") 1 1)
    (func (export "user_entrypoint") (param i32) (result i32)
        (i32.const 0)))
"#;

/// The arguments the guest activates the fixture with; the runner test asserts
/// exactly these arrive on the host side.
pub struct ActivationParams {
    /// Opaque identity label: activation embeds it in the module without
    /// validating it (it hashes the on-chain code, which activation never sees).
    pub codehash: [u8; 32],
    pub stylus_version: u16,
    pub arbos_version: u64,
    pub page_limit: u16,
    pub debug: bool,
    pub gas: u64,
}

/// The canonical fixture-activation arguments.
pub const ACTIVATION_PARAMS: ActivationParams = ActivationParams {
    codehash: [0x41; 32],
    stylus_version: 2,
    arbos_version: 60,
    page_limit: 128,
    debug: false,
    gas: 1_000_000,
};
