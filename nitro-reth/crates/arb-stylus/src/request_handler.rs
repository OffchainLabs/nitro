// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use nitro_arbutil::evm::api::Gas;

/// A request handler's answer: what `set_response` sends back to the program.
pub struct Response {
    pub result: Vec<u8>,
    pub raw_data: Vec<u8>,
    pub cost: Gas,
}
