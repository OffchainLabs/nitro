// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloy_primitives::{Address, Bytes, U256};

use crate::messaging::{
    L1Message, L1MessageHeader, MessageBuilder,
    encoding::{encode_address256, encode_uint256, request_id_from_seq},
    kinds,
};

#[derive(Debug, Clone)]
pub struct UnsignedUserTxBuilder {
    pub from: Address,
    pub gas_limit: u64,
    pub max_fee_per_gas: U256,
    pub nonce: u64,
    pub to: Address,
    pub value: U256,
    pub data: Bytes,
    pub l1_block_number: u64,
    pub timestamp: u64,
    pub request_seq: u64,
    pub base_fee_l1: u64,
}

impl UnsignedUserTxBuilder {
    pub fn encode_body(&self) -> Vec<u8> {
        let mut out = Vec::with_capacity(1 + 32 * 5 + self.data.len());
        out.push(kinds::KIND_UNSIGNED_USER_TX);
        out.extend_from_slice(&encode_uint256(U256::from(self.gas_limit)));
        out.extend_from_slice(&encode_uint256(self.max_fee_per_gas));
        out.extend_from_slice(&encode_uint256(U256::from(self.nonce)));
        out.extend_from_slice(&encode_address256(self.to));
        out.extend_from_slice(&encode_uint256(self.value));
        out.extend_from_slice(&self.data);
        out
    }
}

impl MessageBuilder for UnsignedUserTxBuilder {
    fn build(&self) -> crate::Result<L1Message> {
        let body = self.encode_body();
        Ok(L1Message {
            header: L1MessageHeader {
                kind: kinds::KIND_DEPOSIT,
                sender: self.from,
                block_number: self.l1_block_number,
                timestamp: self.timestamp,
                request_id: Some(request_id_from_seq(self.request_seq)),
                base_fee_l1: self.base_fee_l1,
            },
            l2_msg: crate::messaging::b64_l2_msg(&body.into()),
        })
    }
}

#[cfg(test)]
mod tests {
    use alloy_primitives::address;
    use arbos::parse_l2::{ParsedTransaction, parse_l2_transactions};

    use super::*;
    use crate::messaging::test_support::{decode_body, round_trip};

    fn sample(data: Bytes, to: Address) -> UnsignedUserTxBuilder {
        UnsignedUserTxBuilder {
            from: address!("00000000000000000000000000000000000000a1"),
            gas_limit: 100_000,
            max_fee_per_gas: U256::from(1_500_000_000u64),
            nonce: 7,
            to,
            value: U256::from(123_456u64),
            data,
            l1_block_number: 50,
            timestamp: 1_700_000_000,
            request_seq: 4,
            base_fee_l1: 0,
        }
    }

    #[test]
    fn body_layout_offsets() {
        let payload = Bytes::from(vec![0xab, 0xcd]);
        let to = address!("00000000000000000000000000000000000000bb");
        let s = sample(payload.clone(), to);
        let msg = s.build().unwrap();
        let body = decode_body(&msg);
        assert_eq!(body[0], kinds::KIND_UNSIGNED_USER_TX);
        assert_eq!(U256::from_be_slice(&body[1..33]), U256::from(s.gas_limit));
        assert_eq!(U256::from_be_slice(&body[33..65]), s.max_fee_per_gas);
        assert_eq!(U256::from_be_slice(&body[65..97]), U256::from(s.nonce));
        assert_eq!(Address::from_slice(&body[97 + 12..129]), to);
        assert_eq!(U256::from_be_slice(&body[129..161]), s.value);
        assert_eq!(&body[161..], payload.as_ref());
    }

    #[test]
    fn parses_into_unsigned_user_tx() {
        let to = address!("00000000000000000000000000000000000000bb");
        let s = sample(Bytes::from(vec![0x55, 0x66]), to);
        let msg = s.build().unwrap();
        let parsed = round_trip(&msg);
        let txs = parse_l2_transactions(
            parsed.header.kind,
            parsed.header.poster,
            &parsed.l2_msg,
            parsed.header.request_id,
            parsed.header.l1_base_fee,
            421_614,
        )
        .unwrap();
        assert_eq!(txs.len(), 1);
        match &txs[0] {
            ParsedTransaction::UnsignedUserTx {
                from,
                to: parsed_to,
                value,
                gas,
                gas_fee_cap,
                nonce,
                data,
            } => {
                assert_eq!(*from, s.from);
                assert_eq!(*parsed_to, Some(to));
                assert_eq!(*value, s.value);
                assert_eq!(*gas, s.gas_limit);
                assert_eq!(*gas_fee_cap, s.max_fee_per_gas);
                assert_eq!(*nonce, s.nonce);
                assert_eq!(data.as_slice(), &[0x55, 0x66]);
            }
            other => panic!("unexpected parsed kind: {other:?}"),
        }
    }

    #[test]
    fn create_uses_zero_to() {
        let s = sample(Bytes::from(vec![0xfe]), Address::ZERO);
        let msg = s.build().unwrap();
        let parsed = round_trip(&msg);
        let txs = parse_l2_transactions(
            parsed.header.kind,
            parsed.header.poster,
            &parsed.l2_msg,
            parsed.header.request_id,
            parsed.header.l1_base_fee,
            421_614,
        )
        .unwrap();
        match &txs[0] {
            ParsedTransaction::UnsignedUserTx { to, .. } => assert!(to.is_none()),
            other => panic!("unexpected parsed kind: {other:?}"),
        }
    }

    #[test]
    fn json_round_trip() {
        let to = address!("00000000000000000000000000000000000000bb");
        let msg = sample(Bytes::new(), to).build().unwrap();
        let v = serde_json::to_value(&msg).unwrap();
        let back: L1Message = serde_json::from_value(v).unwrap();
        assert_eq!(back.header.kind, kinds::KIND_DEPOSIT);
        assert_eq!(back.l2_msg, msg.l2_msg);
    }
}
