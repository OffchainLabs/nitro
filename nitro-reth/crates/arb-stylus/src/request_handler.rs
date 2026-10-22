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
                let (status, cost) = self.set_trie_slots(&entries, gas_left)?;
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

#[cfg(test)]
mod tests {
    use alloy_primitives::{Address, B256, U256, hex};
    use nitro_arbutil::{
        Bytes20, Bytes32,
        evm::{
            api::{CreateResponse, DataReader, EvmApi, EvmApiMethod, Gas, VecReader},
            req::{EvmApiRequestor, RequestHandler},
        },
    };
    use revm::{
        Journal,
        context::JournalTr,
        database::{CacheDB, EmptyDB},
        primitives::eip170::MAX_CODE_SIZE,
        state::{AccountInfo, Bytecode},
    };

    use crate::{
        StylusEvmApi,
        evm_api_impl::{StylusFrame, SubCallResult, SubCreateResult},
    };

    const ARBOS_VERSION: u64 = 60;
    const GAS: Gas = Gas(1_000_000);
    const CONTRACT: Address = Address::with_last_byte(0xc0);
    const CALLER: Address = Address::with_last_byte(0xca);
    const ACCOUNT: Address = Address::with_last_byte(0xac);
    const CALLEE: Bytes20 = Bytes20([0xce; 20]);
    const KEY_A: Bytes32 = Bytes32([0xa; 32]);
    const KEY_B: Bytes32 = Bytes32([0xb; 32]);
    const KEY_C: Bytes32 = Bytes32([0xc; 32]);
    const VALUE_1: Bytes32 = Bytes32([1; 32]);
    const VALUE_2: Bytes32 = Bytes32([2; 32]);
    const CODE: &[u8] = b"account code";

    type Db = CacheDB<EmptyDB>;

    fn journal() -> Journal<Db> {
        let mut db = CacheDB::new(EmptyDB::default());
        db.insert_account_info(
            ACCOUNT,
            AccountInfo::from_balance(U256::from(1_000)).with_code(Bytecode::new_raw(CODE.into())),
        );
        Journal::new(db)
    }

    fn canned_call(
        _: *mut (),
        _: *const (),
        call_type: u8,
        contract: Address,
        _: Address,
        _: Address,
        calldata: &[u8],
        gas: u64,
        value: U256,
        pages: (u16, u16),
    ) -> SubCallResult {
        SubCallResult {
            output: [
                &[call_type][..],
                contract.as_slice(),
                calldata,
                &value.to_be_bytes::<32>(),
            ]
            .concat(),
            gas_cost: gas / 2,
            success: call_type != 2,
            refund: 7,
            pages: (pages.0 + 1, pages.1 + 1),
        }
    }

    fn canned_create(
        _: *mut (),
        _: *const (),
        _: Address,
        code: &[u8],
        gas: u64,
        endowment: U256,
        salt: Option<B256>,
        pages: (u16, u16),
    ) -> SubCreateResult {
        SubCreateResult {
            address: salt.map(Address::from_word),
            output: [code, &endowment.to_be_bytes::<32>()].concat(),
            gas_cost: gas / 3,
            pages,
        }
    }

    fn evm_api(journal: &mut Journal<Db>, read_only: bool) -> StylusEvmApi {
        evm_api_with_code_size_limit(journal, read_only, MAX_CODE_SIZE)
    }

    fn evm_api_with_code_size_limit(
        journal: &mut Journal<Db>,
        read_only: bool,
        code_size_limit: usize,
    ) -> StylusEvmApi {
        // SAFETY: the journal outlives the api; both are locals of the same test.
        unsafe {
            StylusEvmApi::new(
                journal,
                StylusFrame {
                    address: CONTRACT,
                    caller: CALLER,
                    call_value: U256::ZERO,
                    read_only,
                    arbos_version: ARBOS_VERSION,
                    storage_cache_limit: 0,
                    code_size_limit,
                },
                std::ptr::null_mut(),
                std::ptr::null(),
                Some(canned_call),
                Some(canned_create),
            )
        }
    }

    fn create_line(
        api: &impl EvmApi<VecReader>,
        created: CreateResponse,
        len: u32,
        cost: Gas,
    ) -> String {
        let created = match created {
            CreateResponse::Success(address) => hex::encode(address.0),
            CreateResponse::Fail(err) => err,
        };
        format!(
            "create {created} {len} {} {}",
            cost.0,
            hex::encode(api.get_return_data().slice())
        )
    }

    /// Every `EvmApi` method once or twice, warm and cold, as a printable trace.
    fn drive(api: &mut impl EvmApi<VecReader>) -> Vec<String> {
        let mut trace = Vec::new();
        trace.push(format!("add_pages {}", api.add_pages(2).unwrap().0));
        for _ in 0..2 {
            let (value, cost) = api.get_bytes32(KEY_A, Gas(11)).unwrap();
            trace.push(format!("get_bytes32 {} {}", hex::encode(value.0), cost.0));
        }
        trace.push(format!(
            "cache {}",
            api.cache_bytes32(KEY_A, VALUE_1).unwrap().0
        ));
        trace.push(format!(
            "cache {}",
            api.cache_bytes32(KEY_B, VALUE_2).unwrap().0
        ));
        let (cost, kind) = api.flush_storage_cache(false, GAS).unwrap();
        trace.push(format!("flush {} {}", cost.0, u8::from(kind)));
        let (value, cost) = api.get_bytes32(KEY_B, Gas(11)).unwrap();
        trace.push(format!("get_bytes32 {} {}", hex::encode(value.0), cost.0));
        trace.push(format!(
            "tload {}",
            hex::encode(api.get_transient_bytes32(KEY_A).unwrap().0)
        ));
        trace.push(format!(
            "tstore {}",
            u8::from(api.set_transient_bytes32(KEY_A, VALUE_1).unwrap())
        ));
        trace.push(format!(
            "tload {}",
            hex::encode(api.get_transient_bytes32(KEY_A).unwrap().0)
        ));
        api.emit_log([&VALUE_1.0[..], &VALUE_2.0[..], b"log data"].concat(), 2)
            .unwrap();
        for _ in 0..2 {
            let (balance, cost) = api.account_balance(Bytes20(ACCOUNT.0.0)).unwrap();
            trace.push(format!("balance {} {}", hex::encode(balance.0), cost.0));
        }
        let (hash, cost) = api.account_codehash(Bytes20(ACCOUNT.0.0)).unwrap();
        trace.push(format!("codehash {} {}", hex::encode(hash.0), cost.0));
        for _ in 0..2 {
            let (code, cost) = api
                .account_code(ARBOS_VERSION, Bytes20(ACCOUNT.0.0), GAS)
                .unwrap();
            trace.push(format!("code {} {}", hex::encode(code.slice()), cost.0));
        }
        let (code, cost) = api.account_code(ARBOS_VERSION, CALLEE, Gas(1)).unwrap();
        trace.push(format!("code {} {}", hex::encode(code.slice()), cost.0));
        let (len, cost, kind) = api
            .contract_call(CALLEE, b"call input", GAS, Gas(50_000), Bytes32([0; 32]))
            .unwrap();
        trace.push(format!(
            "call {len} {} {} {}",
            cost.0,
            u8::from(kind),
            hex::encode(api.get_return_data().slice())
        ));
        let mut value = Bytes32([0; 32]);
        value.0[31] = 5;
        let (len, cost, kind) = api
            .contract_call(CALLEE, b"paid call", GAS, Gas(50_000), value)
            .unwrap();
        trace.push(format!(
            "call {len} {} {} {}",
            cost.0,
            u8::from(kind),
            hex::encode(api.get_return_data().slice())
        ));
        let (len, cost, kind) = api
            .delegate_call(CALLEE, b"delegate input", GAS, Gas(40_000))
            .unwrap();
        trace.push(format!(
            "delegate {len} {} {} {}",
            cost.0,
            u8::from(kind),
            hex::encode(api.get_return_data().slice())
        ));
        let (len, cost, kind) = api
            .static_call(CALLEE, b"static input", GAS, Gas(30_000))
            .unwrap();
        trace.push(format!(
            "static {len} {} {} {}",
            cost.0,
            u8::from(kind),
            hex::encode(api.get_return_data().slice())
        ));
        let (created, len, cost) = api.create1(CODE.to_vec(), VALUE_1, Gas(100_000)).unwrap();
        trace.push(create_line(api, created, len, cost));
        let (created, len, cost) = api
            .create2(CODE.to_vec(), VALUE_1, VALUE_2, Gas(100_000))
            .unwrap();
        trace.push(create_line(api, created, len, cost));
        let (created, len, cost) = api.create1(CODE.to_vec(), VALUE_1, Gas(10)).unwrap();
        let CreateResponse::Fail(err) = created else {
            panic!("create with 10 gas succeeded");
        };
        trace.push(format!("create_fail {err} {len} {}", cost.0));
        trace
    }

    fn flush_out_of_gas(api: &mut impl EvmApi<VecReader>) -> (u64, u64, u8) {
        let cached = api.cache_bytes32(KEY_C, VALUE_2).unwrap();
        let (cost, kind) = api.flush_storage_cache(true, Gas(1)).unwrap();
        (cached.0, cost.0, u8::from(kind))
    }

    #[test]
    fn request_handler_matches_direct_evm_api() {
        let mut journal_direct = journal();
        let mut journal_wire = journal();
        let mut direct = evm_api(&mut journal_direct, false);
        let mut wire = EvmApiRequestor::new(evm_api(&mut journal_wire, false), 0);

        assert_eq!(drive(&mut direct), drive(&mut wire));
        let handler = wire.request_handler();
        assert_eq!(direct.sstore_refund(), handler.sstore_refund());
        assert_eq!(direct.pages_ever(), handler.pages_ever());

        assert_eq!(flush_out_of_gas(&mut direct), flush_out_of_gas(&mut wire));
    }

    #[test]
    fn account_code_cost_scales_with_the_code_size_limit() {
        let cost = |code_size_limit| {
            let mut journal = journal();
            let mut api = evm_api_with_code_size_limit(&mut journal, false, code_size_limit);
            let (_, cost) = api
                .account_code(ARBOS_VERSION, Bytes20(ACCOUNT.0.0), GAS)
                .unwrap();
            cost.0
        };
        assert_eq!(cost(4 * MAX_CODE_SIZE), cost(MAX_CODE_SIZE) + 3 * 700);
    }

    #[test]
    fn read_only_frame_answers_as_go() {
        let mut journal = journal();
        let mut api = evm_api(&mut journal, true);

        let request = [KEY_A.0, VALUE_1.0].concat();
        let (result, raw, cost) = api.request(EvmApiMethod::SetTransientBytes32, request);
        assert_eq!((result, raw.slice().len(), cost), (vec![3], 0, Gas(0)));

        let mut request = 500u64.to_be_bytes().to_vec();
        request.extend(VALUE_1.0);
        request.extend(CODE);
        let (result, raw, cost) = api.request(EvmApiMethod::Create1, request);
        let expected = [&[0][..], b"write protection"].concat();
        assert_eq!((result, raw.slice().len(), cost), (expected, 0, Gas(500)));

        let mut request = 0u32.to_be_bytes().to_vec();
        request.extend(b"log data");
        let (result, raw, cost) = api.request(EvmApiMethod::EmitLog, request);
        assert!(!result.is_empty(), "read-only emit_log answered success");
        assert_eq!((raw.slice().len(), cost), (0, Gas(0)));
    }

    #[test]
    fn partial_out_of_gas_flush_charges_all_gas() {
        let mut journal = journal();
        let mut api = evm_api(&mut journal, false);

        let gas_left = 22_100u64;
        let mut request = gas_left.to_be_bytes().to_vec();
        for (key, value) in [(KEY_A, VALUE_1), (KEY_B, VALUE_2)] {
            request.extend(key.0);
            request.extend(value.0);
        }
        let (result, raw, cost) = api.request(EvmApiMethod::SetTrieSlots, request);
        assert_eq!(
            (result, raw.slice().len(), cost),
            (vec![2], 0, Gas(gas_left))
        );
        let (written, _) = api.get_bytes32_uncached(KEY_A).unwrap();
        assert_eq!(written, VALUE_1, "first slot fit the budget");
    }
}
