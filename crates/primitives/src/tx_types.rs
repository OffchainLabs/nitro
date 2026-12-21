// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use alloy_primitives::{Address, B256, Bytes, U256};
use alloy_rlp::{
    BufMut, Decodable, EMPTY_STRING_CODE, Encodable, Header, RlpDecodable, RlpEncodable,
};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum ArbTxType {
    ArbitrumDepositTx = 0x64,
    ArbitrumUnsignedTx = 0x65,
    ArbitrumContractTx = 0x66,
    ArbitrumRetryTx = 0x68,
    ArbitrumSubmitRetryableTx = 0x69,
    ArbitrumInternalTx = 0x6A,
    ArbitrumLegacyTx = 0x78,
}

impl ArbTxType {
    pub fn as_u8(self) -> u8 {
        self as u8
    }

    pub fn from_u8(byte: u8) -> Option<Self> {
        match byte {
            0x64 => Some(Self::ArbitrumDepositTx),
            0x65 => Some(Self::ArbitrumUnsignedTx),
            0x66 => Some(Self::ArbitrumContractTx),
            0x68 => Some(Self::ArbitrumRetryTx),
            0x69 => Some(Self::ArbitrumSubmitRetryableTx),
            0x6A => Some(Self::ArbitrumInternalTx),
            0x78 => Some(Self::ArbitrumLegacyTx),
            _ => None,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbUnsignedTx {
    pub chain_id: U256,
    pub from: Address,
    pub nonce: u64,
    pub gas_fee_cap: U256,
    pub gas: u64,
    pub to: Option<Address>,
    pub value: U256,
    pub data: Bytes,
}

impl ArbUnsignedTx {
    fn payload_length(&self) -> usize {
        self.chain_id.length()
            + self.from.length()
            + self.nonce.length()
            + self.gas_fee_cap.length()
            + self.gas.length()
            + optional_address_length(self.to)
            + self.value.length()
            + self.data.length()
    }
}

impl Encodable for ArbUnsignedTx {
    fn length(&self) -> usize {
        list_length(self.payload_length())
    }

    fn encode(&self, out: &mut dyn BufMut) {
        list_header(self.payload_length()).encode(out);
        self.chain_id.encode(out);
        self.from.encode(out);
        self.nonce.encode(out);
        self.gas_fee_cap.encode(out);
        self.gas.encode(out);
        encode_optional_address(self.to, out);
        self.value.encode(out);
        self.data.encode(out);
    }
}

impl Decodable for ArbUnsignedTx {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        decode_list(buf, |payload| {
            Ok(Self {
                chain_id: Decodable::decode(payload)?,
                from: Decodable::decode(payload)?,
                nonce: Decodable::decode(payload)?,
                gas_fee_cap: Decodable::decode(payload)?,
                gas: Decodable::decode(payload)?,
                to: decode_optional_address(payload)?,
                value: Decodable::decode(payload)?,
                data: Decodable::decode(payload)?,
            })
        })
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbContractTx {
    pub chain_id: U256,
    pub request_id: B256,
    pub from: Address,
    pub gas_fee_cap: U256,
    pub gas: u64,
    pub to: Option<Address>,
    pub value: U256,
    pub data: Bytes,
}

impl ArbContractTx {
    fn payload_length(&self) -> usize {
        self.chain_id.length()
            + self.request_id.length()
            + self.from.length()
            + self.gas_fee_cap.length()
            + self.gas.length()
            + optional_address_length(self.to)
            + self.value.length()
            + self.data.length()
    }
}

impl Encodable for ArbContractTx {
    fn length(&self) -> usize {
        list_length(self.payload_length())
    }

    fn encode(&self, out: &mut dyn BufMut) {
        list_header(self.payload_length()).encode(out);
        self.chain_id.encode(out);
        self.request_id.encode(out);
        self.from.encode(out);
        self.gas_fee_cap.encode(out);
        self.gas.encode(out);
        encode_optional_address(self.to, out);
        self.value.encode(out);
        self.data.encode(out);
    }
}

impl Decodable for ArbContractTx {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        decode_list(buf, |payload| {
            Ok(Self {
                chain_id: Decodable::decode(payload)?,
                request_id: Decodable::decode(payload)?,
                from: Decodable::decode(payload)?,
                gas_fee_cap: Decodable::decode(payload)?,
                gas: Decodable::decode(payload)?,
                to: decode_optional_address(payload)?,
                value: Decodable::decode(payload)?,
                data: Decodable::decode(payload)?,
            })
        })
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbRetryTx {
    pub chain_id: U256,
    pub nonce: u64,
    pub from: Address,
    pub gas_fee_cap: U256,
    pub gas: u64,
    pub to: Option<Address>,
    pub value: U256,
    pub data: Bytes,
    pub ticket_id: B256,
    pub refund_to: Address,
    pub max_refund: U256,
    pub submission_fee_refund: U256,
}

impl ArbRetryTx {
    fn payload_length(&self) -> usize {
        self.chain_id.length()
            + self.nonce.length()
            + self.from.length()
            + self.gas_fee_cap.length()
            + self.gas.length()
            + optional_address_length(self.to)
            + self.value.length()
            + self.data.length()
            + self.ticket_id.length()
            + self.refund_to.length()
            + self.max_refund.length()
            + self.submission_fee_refund.length()
    }
}

impl Encodable for ArbRetryTx {
    fn length(&self) -> usize {
        list_length(self.payload_length())
    }

    fn encode(&self, out: &mut dyn BufMut) {
        list_header(self.payload_length()).encode(out);
        self.chain_id.encode(out);
        self.nonce.encode(out);
        self.from.encode(out);
        self.gas_fee_cap.encode(out);
        self.gas.encode(out);
        encode_optional_address(self.to, out);
        self.value.encode(out);
        self.data.encode(out);
        self.ticket_id.encode(out);
        self.refund_to.encode(out);
        self.max_refund.encode(out);
        self.submission_fee_refund.encode(out);
    }
}

impl Decodable for ArbRetryTx {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        decode_list(buf, |payload| {
            Ok(Self {
                chain_id: Decodable::decode(payload)?,
                nonce: Decodable::decode(payload)?,
                from: Decodable::decode(payload)?,
                gas_fee_cap: Decodable::decode(payload)?,
                gas: Decodable::decode(payload)?,
                to: decode_optional_address(payload)?,
                value: Decodable::decode(payload)?,
                data: Decodable::decode(payload)?,
                ticket_id: Decodable::decode(payload)?,
                refund_to: Decodable::decode(payload)?,
                max_refund: Decodable::decode(payload)?,
                submission_fee_refund: Decodable::decode(payload)?,
            })
        })
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ArbSubmitRetryableTx {
    pub chain_id: U256,
    pub request_id: B256,
    pub from: Address,
    pub l1_base_fee: U256,
    pub deposit_value: U256,
    pub gas_fee_cap: U256,
    pub gas: u64,
    pub retry_to: Option<Address>,
    pub retry_value: U256,
    pub beneficiary: Address,
    pub max_submission_fee: U256,
    pub fee_refund_addr: Address,
    pub retry_data: Bytes,
}

impl ArbSubmitRetryableTx {
    fn payload_length(&self) -> usize {
        self.chain_id.length()
            + self.request_id.length()
            + self.from.length()
            + self.l1_base_fee.length()
            + self.deposit_value.length()
            + self.gas_fee_cap.length()
            + self.gas.length()
            + optional_address_length(self.retry_to)
            + self.retry_value.length()
            + self.beneficiary.length()
            + self.max_submission_fee.length()
            + self.fee_refund_addr.length()
            + self.retry_data.length()
    }
}

impl Encodable for ArbSubmitRetryableTx {
    fn length(&self) -> usize {
        list_length(self.payload_length())
    }

    fn encode(&self, out: &mut dyn BufMut) {
        list_header(self.payload_length()).encode(out);
        self.chain_id.encode(out);
        self.request_id.encode(out);
        self.from.encode(out);
        self.l1_base_fee.encode(out);
        self.deposit_value.encode(out);
        self.gas_fee_cap.encode(out);
        self.gas.encode(out);
        encode_optional_address(self.retry_to, out);
        self.retry_value.encode(out);
        self.beneficiary.encode(out);
        self.max_submission_fee.encode(out);
        self.fee_refund_addr.encode(out);
        self.retry_data.encode(out);
    }
}

impl Decodable for ArbSubmitRetryableTx {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        decode_list(buf, |payload| {
            Ok(Self {
                chain_id: Decodable::decode(payload)?,
                request_id: Decodable::decode(payload)?,
                from: Decodable::decode(payload)?,
                l1_base_fee: Decodable::decode(payload)?,
                deposit_value: Decodable::decode(payload)?,
                gas_fee_cap: Decodable::decode(payload)?,
                gas: Decodable::decode(payload)?,
                retry_to: decode_optional_address(payload)?,
                retry_value: Decodable::decode(payload)?,
                beneficiary: Decodable::decode(payload)?,
                max_submission_fee: Decodable::decode(payload)?,
                fee_refund_addr: Decodable::decode(payload)?,
                retry_data: Decodable::decode(payload)?,
            })
        })
    }
}

#[derive(Clone, Debug, PartialEq, Eq, RlpEncodable, RlpDecodable)]
pub struct ArbDepositTx {
    pub chain_id: U256,
    pub l1_request_id: B256,
    pub from: Address,
    pub to: Address,
    pub value: U256,
}

#[derive(Clone, Debug, PartialEq, Eq, RlpEncodable, RlpDecodable)]
pub struct ArbInternalTx {
    pub chain_id: U256,
    pub data: Bytes,
}

fn list_header(payload_length: usize) -> Header {
    Header {
        list: true,
        payload_length,
    }
}

fn list_length(payload_length: usize) -> usize {
    list_header(payload_length).length_with_payload()
}

fn optional_address_length(address: Option<Address>) -> usize {
    address.map_or(1, |address| address.length())
}

fn encode_optional_address(address: Option<Address>, out: &mut dyn BufMut) {
    match address {
        Some(address) => address.encode(out),
        None => out.put_u8(EMPTY_STRING_CODE),
    }
}

fn decode_list<T>(
    buf: &mut &[u8],
    decode_fields: impl FnOnce(&mut &[u8]) -> alloy_rlp::Result<T>,
) -> alloy_rlp::Result<T> {
    let header = Header::decode(buf)?;
    let (mut payload, rest) = buf.split_at(header.payload_length);
    let decoded = decode_fields(&mut payload)?;
    *buf = rest;
    Ok(decoded)
}

fn decode_optional_address(buf: &mut &[u8]) -> alloy_rlp::Result<Option<Address>> {
    if buf.first() == Some(&EMPTY_STRING_CODE) {
        *buf = &buf[1..];
        return Ok(None);
    }
    Ok(Some(Address::decode(buf)?))
}

#[cfg(test)]
mod tests {
    use core::fmt::Debug;

    use proptest::prelude::*;

    use super::*;

    fn check_roundtrip<T: Encodable + Decodable + PartialEq + Debug>(transaction: &T) {
        let encoded = alloy_rlp::encode(transaction);
        assert_eq!(transaction.length(), encoded.len());
        assert_eq!(
            &T::decode(&mut encoded.as_slice()).expect("decode"),
            transaction
        );
    }

    fn address() -> impl Strategy<Value = Address> {
        any::<[u8; 20]>().prop_map(Address::from)
    }

    fn optional_address() -> impl Strategy<Value = Option<Address>> {
        prop_oneof![Just(None), address().prop_map(Some)]
    }

    fn hash() -> impl Strategy<Value = B256> {
        any::<[u8; 32]>().prop_map(B256::from)
    }

    fn number() -> impl Strategy<Value = U256> {
        any::<[u8; 32]>().prop_map(U256::from_be_bytes)
    }

    fn data() -> impl Strategy<Value = Bytes> {
        prop::collection::vec(any::<u8>(), 0..64).prop_map(Bytes::from)
    }

    #[test]
    fn type_bytes_match_nitro() {
        let types = [
            (ArbTxType::ArbitrumDepositTx, 0x64),
            (ArbTxType::ArbitrumUnsignedTx, 0x65),
            (ArbTxType::ArbitrumContractTx, 0x66),
            (ArbTxType::ArbitrumRetryTx, 0x68),
            (ArbTxType::ArbitrumSubmitRetryableTx, 0x69),
            (ArbTxType::ArbitrumInternalTx, 0x6a),
            (ArbTxType::ArbitrumLegacyTx, 0x78),
        ];
        for (tx_type, byte) in types {
            assert_eq!(tx_type.as_u8(), byte);
            assert_eq!(ArbTxType::from_u8(byte), Some(tx_type));
        }
        assert_eq!(ArbTxType::from_u8(0x67), None);
    }

    proptest! {
        #[test]
        fn deposit_round_trips(
            chain_id in number(),
            l1_request_id in hash(),
            from in address(),
            to in address(),
            value in number(),
        ) {
            check_roundtrip(&ArbDepositTx { chain_id, l1_request_id, from, to, value });
        }

        #[test]
        fn unsigned_round_trips(
            chain_id in number(),
            from in address(),
            nonce in any::<u64>(),
            gas_fee_cap in number(),
            gas in any::<u64>(),
            to in optional_address(),
            value in number(),
            data in data(),
        ) {
            check_roundtrip(&ArbUnsignedTx { chain_id, from, nonce, gas_fee_cap, gas, to, value, data });
        }

        #[test]
        fn contract_round_trips(
            chain_id in number(),
            request_id in hash(),
            from in address(),
            gas_fee_cap in number(),
            gas in any::<u64>(),
            to in optional_address(),
            value in number(),
            data in data(),
        ) {
            check_roundtrip(&ArbContractTx { chain_id, request_id, from, gas_fee_cap, gas, to, value, data });
        }

        #[test]
        fn retry_round_trips(
            chain_id in number(),
            nonce in any::<u64>(),
            from in address(),
            gas_fee_cap in number(),
            gas in any::<u64>(),
            to in optional_address(),
            value in number(),
            data in data(),
            ticket_id in hash(),
            refund_to in address(),
            max_refund in number(),
            submission_fee_refund in number(),
        ) {
            check_roundtrip(&ArbRetryTx {
                chain_id, nonce, from, gas_fee_cap, gas, to, value, data, ticket_id, refund_to,
                max_refund, submission_fee_refund,
            });
        }

        #[test]
        fn submit_retryable_round_trips(
            chain_id in number(),
            request_id in hash(),
            from in address(),
            l1_base_fee in number(),
            deposit_value in number(),
            gas_fee_cap in number(),
            gas in any::<u64>(),
            retry_to in optional_address(),
            retry_value in number(),
            beneficiary in address(),
            max_submission_fee in number(),
            fee_refund_addr in address(),
            retry_data in data(),
        ) {
            check_roundtrip(&ArbSubmitRetryableTx {
                chain_id, request_id, from, l1_base_fee, deposit_value, gas_fee_cap, gas, retry_to,
                retry_value, beneficiary, max_submission_fee, fee_refund_addr, retry_data,
            });
        }

        #[test]
        fn internal_round_trips(chain_id in number(), data in data()) {
            check_roundtrip(&ArbInternalTx { chain_id, data });
        }
    }
}
