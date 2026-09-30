// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::Address;
use nitro_arbutil::{
    Bytes20, Bytes32,
    evm::{
        api::{CreateResponse, EvmApi, EvmApiMethod, EvmApiStatus, Gas, VecReader},
        req::RequestHandler,
        user::UserOutcomeKind,
    },
};

use crate::StylusEvmApi;

/// Port of Go's `newApiClosures` responder: decodes a request, runs it, encodes the answer.
impl RequestHandler<VecReader> for StylusEvmApi {
    fn request(
        &mut self,
        method: EvmApiMethod,
        data: impl AsRef<[u8]>,
    ) -> (Vec<u8>, VecReader, Gas) {
        self.handle_request(method, data.as_ref())
            .unwrap_or_else(|err| panic!("stylus request {method:?} failed: {err}"))
    }
}

fn take_fixed<const N: usize>(input: &mut &[u8]) -> [u8; N] {
    let (head, rest) = input.split_first_chunk::<N>().expect("short request");
    *input = rest;
    *head
}

fn take_u64(input: &mut &[u8]) -> u64 {
    u64::from_be_bytes(take_fixed(input))
}

impl StylusEvmApi {
    fn handle_request(
        &mut self,
        method: EvmApiMethod,
        mut input: &[u8],
    ) -> eyre::Result<(Vec<u8>, VecReader, Gas)> {
        let none = VecReader::new(Vec::new());
        let response = match method {
            EvmApiMethod::GetBytes32 => {
                let (value, cost) = self.get_bytes32_uncached(Bytes32(take_fixed(&mut input)))?;
                (value.0.to_vec(), none, cost)
            }
            EvmApiMethod::SetTrieSlots => {
                let gas_left = Gas(take_u64(&mut input));
                let mut entries = Vec::with_capacity(input.len() / 64);
                while !input.is_empty() {
                    entries.push((
                        Bytes32(take_fixed(&mut input)),
                        Bytes32(take_fixed(&mut input)),
                    ));
                }
                let (status, cost, multi_gas) = self.set_trie_slots(&entries, gas_left)?;
                if status == EvmApiStatus::Success {
                    self.add_multi_gas(multi_gas);
                }
                (vec![u8::from(status)], none, cost)
            }
            EvmApiMethod::GetTransientBytes32 => {
                let value = self.get_transient_bytes32(Bytes32(take_fixed(&mut input)))?;
                (value.0.to_vec(), none, Gas(0))
            }
            EvmApiMethod::SetTransientBytes32 => {
                let key = Bytes32(take_fixed(&mut input));
                let value = Bytes32(take_fixed(&mut input));
                let status = match self.set_transient_bytes32(key, value)? {
                    UserOutcomeKind::Success => EvmApiStatus::Success,
                    _ => EvmApiStatus::WriteProtection,
                };
                (vec![u8::from(status)], none, Gas(0))
            }
            EvmApiMethod::ContractCall | EvmApiMethod::DelegateCall | EvmApiMethod::StaticCall => {
                let contract = Bytes20(take_fixed(&mut input));
                let value = Bytes32(take_fixed(&mut input));
                let gas_left = Gas(take_u64(&mut input));
                let gas_req = Gas(take_u64(&mut input));
                let calldata = std::mem::take(&mut input);
                let (_, cost, status) = match method {
                    EvmApiMethod::ContractCall => {
                        self.contract_call(contract, calldata, gas_left, gas_req, value)?
                    }
                    EvmApiMethod::DelegateCall => {
                        self.delegate_call(contract, calldata, gas_left, gas_req)?
                    }
                    _ => self.static_call(contract, calldata, gas_left, gas_req)?,
                };
                (vec![u8::from(status)], self.get_return_data(), cost)
            }
            EvmApiMethod::Create1 | EvmApiMethod::Create2 => {
                let gas = Gas(take_u64(&mut input));
                let endowment = Bytes32(take_fixed(&mut input));
                let salt = matches!(method, EvmApiMethod::Create2)
                    .then(|| Bytes32(take_fixed(&mut input)));
                let code = std::mem::take(&mut input).to_vec();
                let (created, _, cost) = match salt {
                    Some(salt) => self.create2(code, endowment, salt, gas)?,
                    None => self.create1(code, endowment, gas)?,
                };
                match created {
                    CreateResponse::Success(address) => {
                        let mut result = vec![1];
                        result.extend_from_slice(&address.0);
                        (result, self.get_return_data(), cost)
                    }
                    CreateResponse::Fail(err) => {
                        let mut result = vec![0];
                        result.extend_from_slice(err.as_bytes());
                        (result, none, gas)
                    }
                }
            }
            EvmApiMethod::EmitLog => {
                let topics = u32::from_be_bytes(take_fixed(&mut input));
                let data = std::mem::take(&mut input).to_vec();
                let result = match self.emit_log(data, topics) {
                    Ok(()) => Vec::new(),
                    Err(err) => err.to_string().into_bytes(),
                };
                (result, none, Gas(0))
            }
            EvmApiMethod::AccountBalance => {
                let (balance, cost) = self.account_balance(Bytes20(take_fixed(&mut input)))?;
                (balance.0.to_vec(), none, cost)
            }
            EvmApiMethod::AccountCode => {
                let address = Address::from(take_fixed::<20>(&mut input));
                let gas_left = Gas(take_u64(&mut input));
                let (code, cost) = self.account_code_uncached(address)?;
                let code = if gas_left < cost { Vec::new() } else { code };
                (Vec::new(), VecReader::new(code), cost)
            }
            EvmApiMethod::AccountCodeHash => {
                let (hash, cost) = self.account_codehash(Bytes20(take_fixed(&mut input)))?;
                (hash.0.to_vec(), none, cost)
            }
            EvmApiMethod::AddPages => {
                let cost = self.add_pages(u16::from_be_bytes(take_fixed(&mut input)))?;
                (Vec::new(), none, cost)
            }
            EvmApiMethod::CaptureHostIO => {
                input = &[];
                (Vec::new(), none, Gas(0))
            }
        };
        assert!(input.is_empty(), "extra input");
        Ok(response)
    }
}
