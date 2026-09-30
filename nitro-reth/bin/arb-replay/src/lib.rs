// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Fixtures shared between the replay guest binary and its runner test.

use alloy_primitives::{Address, B256, address, b256, hex};
use arbos::programs::types::{EvmData, ProgParams};
use nitro_arbutil::evm::{
    api::{EvmApiMethod, Gas, VecReader},
    req::RequestHandler,
};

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
    debug: true,
    gas: 1_000_000,
};

/// The one `program_prepare` argument `ACTIVATION_PARAMS` does not supply.
pub const PREPARE_MAX_WASM_SIZE: u32 = 131_072;

/// Module hash the fixture program is linked under; `EVM_DATA` carries the same hash.
pub const MODULE_HASH: [u8; 32] = [0x42; 32];

/// Fixture `ProgParams`, sharing `ACTIVATION_PARAMS`'s debug mode as Go does.
pub const PROGRAM_PARAMS: ProgParams = ProgParams {
    version: 2,
    max_depth: 65_536,
    ink_price: 10_000,
    debug_mode: ACTIVATION_PARAMS.debug,
};

/// Fixture `EvmData`, each pointer-passed field with a distinctive fill.
pub const EVM_DATA: EvmData = EvmData {
    arbos_version: 60,
    block_basefee: B256::new([0x60; 32]),
    chain_id: 421_614,
    block_coinbase: Address::new([0x61; 20]),
    block_gas_limit: 0x4000_0000,
    block_number: 12_345_678,
    block_timestamp: 1_700_000_000,
    contract_address: Address::new([0x62; 20]),
    module_hash: B256::new(MODULE_HASH),
    msg_sender: Address::new([0x63; 20]),
    msg_value: B256::new([0x64; 32]),
    tx_gas_price: B256::new([0x65; 32]),
    tx_origin: Address::new([0x66; 20]),
    reentrant: 1,
    cached: false,
    tracing: false,
    storage_cache_limit: 0,
};

/// Fixture arguments for `programs.new_program`.
pub struct NewProgramParams {
    pub module_hash: [u8; 32],
    pub calldata: &'static [u8],
    pub gas: u64,
}

pub const NEW_PROGRAM_PARAMS: NewProgramParams = NewProgramParams {
    module_hash: MODULE_HASH,
    calldata: b"arb-replay new_program calldata",
    gas: 654_321,
};

/// Fixture arguments for `programs.set_response`.
pub struct SetResponseParams {
    pub gas: u64,
    pub result: &'static [u8],
    pub raw_data: &'static [u8],
}

pub const SET_RESPONSE_PARAMS: SetResponseParams = SetResponseParams {
    gas: 4_242,
    result: b"arb-replay set_response result",
    raw_data: b"arb-replay set_response raw data",
};

/// Echoes every request and answers each with the fixture response.
impl RequestHandler<VecReader> for SetResponseParams {
    fn request(
        &mut self,
        method: EvmApiMethod,
        data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        println!(
            "arb-replay stylus request: {method:?} {}",
            hex::encode(data.as_ref())
        );
        (
            self.result.to_vec(),
            VecReader::new(self.raw_data.to_vec()),
            Gas(self.gas),
        )
    }
}

/// The arguments the guest drives the wavmio smoke test with; the runner test
/// asserts exactly these arrive on the host side.
pub struct WavmioParams {
    /// Sequence number for the delayed-message read.
    pub delayed_seq_num: u64,
    /// Keccak preimage hash the guest resolves; the mock serves bytes under
    /// this key.
    pub preimage_hash: [u8; 32],
    /// DA certificate hash the guest validates.
    pub cert_hash: [u8; 32],
    /// Block hash the guest writes back at the end.
    pub next_block_hash: [u8; 32],
    /// Send root the guest writes back at the end.
    pub send_root: [u8; 32],
}

/// The canonical wavmio smoke-test arguments, each with a distinctive fill so
/// the runner can tell them apart when they land in the wrong place.
pub const WAVMIO_PARAMS: WavmioParams = WavmioParams {
    delayed_seq_num: 7,
    preimage_hash: [0x50; 32],
    cert_hash: [0x51; 32],
    next_block_hash: [0x52; 32],
    send_root: [0x53; 32],
};
