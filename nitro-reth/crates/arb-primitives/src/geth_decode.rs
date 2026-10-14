// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloc::vec::Vec;

use alloy_consensus::{TxType, transaction::from_eip155_value};
use alloy_eips::eip2718::{EIP7702_TX_TYPE_ID, LEGACY_TX_TYPE_ID};
use alloy_primitives::{B256, Bytes, U256, keccak256};
use alloy_rlp::{EMPTY_STRING_CODE, Encodable, Header, PayloadView, encode};

const SIGNATURE_FIELDS: usize = 3;
const LEGACY_RECOVERY_ID_PLACEHOLDER: u64 = 27;

#[derive(Clone, Copy, PartialEq, Eq)]
enum Role {
    Other,
    ChainId,
    Fee,
    Uint256,
    YParity,
    LegacyRecoveryId,
}

pub(crate) struct GethDecoded<'a> {
    transaction_type: u8,
    list: &'a [u8],
    fields: Vec<&'a [u8]>,
    pub(crate) alloy_list: Vec<u8>,
    rejected: bool,
}

impl<'a> GethDecoded<'a> {
    pub(crate) fn decode(transaction_type: u8, buf: &mut &'a [u8]) -> alloy_rlp::Result<Self> {
        let roles = roles(transaction_type)
            .ok_or(alloy_rlp::Error::Custom("unsupported transaction type"))?;
        let uint256_fields = transaction_type == EIP7702_TX_TYPE_ID;

        let original = *buf;
        let PayloadView::List(fields) = Header::decode_raw(buf)? else {
            return Err(alloy_rlp::Error::UnexpectedString);
        };
        let list = &original[..original.len() - buf.len()];
        if fields.len() != roles.len() {
            return Err(alloy_rlp::Error::ListLengthMismatch {
                expected: roles.len(),
                got: fields.len(),
            });
        }

        let mut replaced = false;
        let mut rejected = false;
        let mut alloy_fields = Vec::new();
        for (&field, &role) in fields.iter().zip(roles) {
            if role == Role::Other {
                alloy_fields.extend_from_slice(field);
                continue;
            }
            let integer = Header::decode_bytes(&mut &field[..], false)?;
            if integer.first() == Some(&0) {
                return Err(alloy_rlp::Error::LeadingZero);
            }
            if uint256_fields && integer.len() > U256::BYTES {
                return Err(alloy_rlp::Error::Overflow);
            }
            match replacement(role, integer) {
                Some((placeholder, field_rejected)) => {
                    replaced = true;
                    rejected |= field_rejected;
                    alloy_fields.extend_from_slice(&placeholder);
                }
                None => alloy_fields.extend_from_slice(field),
            }
        }
        if !replaced {
            return Err(alloy_rlp::Error::Custom("no field exceeds alloy's width"));
        }

        Ok(Self {
            transaction_type,
            list,
            fields,
            alloy_list: rlp_list(None, &alloy_fields),
            rejected,
        })
    }

    pub(crate) fn encoded_2718(&self) -> Bytes {
        let mut encoded = Vec::with_capacity(1 + self.list.len());
        encoded.extend(self.type_prefix());
        encoded.extend_from_slice(self.list);
        encoded.into()
    }

    pub(crate) fn signature_hash(&self, chain_id: Option<u64>) -> Option<B256> {
        if self.rejected {
            return None;
        }
        let unsigned = self.fields.len() - SIGNATURE_FIELDS;
        let mut fields = self.fields[..unsigned].concat();
        if self.transaction_type == LEGACY_TX_TYPE_ID
            && let Some(chain_id) = chain_id
        {
            chain_id.encode(&mut fields);
            0u8.encode(&mut fields);
            0u8.encode(&mut fields);
        }
        Some(keccak256(rlp_list(self.type_prefix(), &fields)))
    }

    fn type_prefix(&self) -> Option<u8> {
        (self.transaction_type != LEGACY_TX_TYPE_ID).then_some(self.transaction_type)
    }
}

fn roles(transaction_type: u8) -> Option<&'static [Role]> {
    match TxType::try_from(transaction_type).ok()? {
        TxType::Legacy => Some(&[
            Role::Other,
            Role::Fee,
            Role::Other,
            Role::Other,
            Role::Uint256,
            Role::Other,
            Role::LegacyRecoveryId,
            Role::Uint256,
            Role::Uint256,
        ]),
        TxType::Eip2930 => Some(&[
            Role::ChainId,
            Role::Other,
            Role::Fee,
            Role::Other,
            Role::Other,
            Role::Uint256,
            Role::Other,
            Role::Other,
            Role::YParity,
            Role::Uint256,
            Role::Uint256,
        ]),
        TxType::Eip1559 => Some(&[
            Role::ChainId,
            Role::Other,
            Role::Fee,
            Role::Fee,
            Role::Other,
            Role::Other,
            Role::Uint256,
            Role::Other,
            Role::Other,
            Role::YParity,
            Role::Uint256,
            Role::Uint256,
        ]),
        TxType::Eip7702 => Some(&[
            Role::ChainId,
            Role::Other,
            Role::Fee,
            Role::Fee,
            Role::Other,
            Role::Other,
            Role::Uint256,
            Role::Other,
            Role::Other,
            Role::Other,
            Role::YParity,
            Role::Uint256,
            Role::Uint256,
        ]),
        TxType::Eip4844 => None,
    }
}

fn replacement(role: Role, integer: &[u8]) -> Option<(Vec<u8>, bool)> {
    let rejected_with_zero = Some((vec![EMPTY_STRING_CODE], true));
    match role {
        Role::Fee if integer.len() > size_of::<u128>() => {
            Some((encode(u128::MAX), integer.len() > U256::BYTES))
        }
        Role::ChainId if integer.len() > size_of::<u64>() => rejected_with_zero,
        Role::Uint256 if integer.len() > U256::BYTES => rejected_with_zero,
        Role::YParity if !matches!(integer, [] | [1]) => rejected_with_zero,
        Role::LegacyRecoveryId if !is_alloy_legacy_recovery_id(integer) => {
            Some((encode(LEGACY_RECOVERY_ID_PLACEHOLDER), true))
        }
        _ => None,
    }
}

fn is_alloy_legacy_recovery_id(integer: &[u8]) -> bool {
    U256::try_from_be_slice(integer)
        .and_then(|value| u64::try_from(value).ok())
        .and_then(|value| from_eip155_value(value.into()))
        .is_some()
}

fn rlp_list(type_prefix: Option<u8>, fields: &[u8]) -> Vec<u8> {
    let header = Header {
        list: true,
        payload_length: fields.len(),
    };
    let mut list = Vec::with_capacity(1 + header.length() + fields.len());
    list.extend(type_prefix);
    header.encode(&mut list);
    list.extend_from_slice(fields);
    list
}

#[cfg(test)]
mod tests {
    use alloy_consensus::{
        Transaction,
        crypto::secp256k1::sign_message,
        transaction::{SignerRecoverable, TxHashRef},
    };
    use alloy_eips::eip2718::{Decodable2718, Encodable2718};
    use alloy_primitives::{Address, address, b256, hex};
    use alloy_rlp::EMPTY_LIST_CODE;
    use reth_codecs::Compact;

    use super::*;
    use crate::ArbTransactionSigned;

    const CHAIN_ID_FIELD: usize = 0;
    const TIP_FIELD: usize = 2;
    const FEE_CAP_FIELD: usize = 3;
    const VALUE_FIELD: usize = 6;
    const Y_PARITY_FIELD: usize = 9;
    const R_FIELD: usize = 10;
    const OVER_128_BITS: &[u8] = &[0x01; 17];
    const MAX_256_BITS: &[u8] = &[0xff; 32];
    const OVER_256_BITS: &[u8] = &[0x01; 33];
    const PRIVATE_KEY_ONE_ADDRESS: Address = address!("7e5f4552091a69125d5dfcb7b8c2659029395bdf");

    const ARB_ONE_OVERSIZED_TIP_TRANSACTION: [u8; 203] = hex!(
        "02f8c882a4b1059a063917877cec0556b21269d695bdcbf7a87a9fffffffc465360083c65d4084047b0b3a9403c37f20f7cb695a187146ce07dd84d7bb26d20f80b844095ea7b30000000000000000000000005fe95716c964ed10a2a72a666807a22f4781afc3ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffc080a029abd0b713bd5de270827790b79e82bb7e0369bfc60268e131324cad237751d8a05f2e5b504ecd537a0c7033a41b0964375a989b4b80f6da56e492c4c550039487"
    );

    #[test]
    fn decodes_arb_one_transaction_with_tip_above_128_bits() {
        let signed = ArbTransactionSigned::decode_2718_exact(&ARB_ONE_OVERSIZED_TIP_TRANSACTION)
            .expect("geth accepts tips up to 256 bits");

        assert_eq!(
            *signed.tx_hash(),
            b256!("474c925f119e3909e637c9b0e7f49bb6596bcefca1e7db6a66094676fce24ba9")
        );
        assert_eq!(
            signed.recover_signer().unwrap(),
            address!("b5e9adc509baba08b1aaf6daa89dca632622f5fa")
        );
        assert_eq!(signed.encoded_2718(), ARB_ONE_OVERSIZED_TIP_TRANSACTION);
        assert_eq!(signed.max_priority_fee_per_gas(), Some(u128::MAX));
        assert_eq!(signed.max_fee_per_gas(), 0xc65d40);
        assert_eq!(signed.nonce(), 5);

        let mut stored = Vec::new();
        signed.to_compact(&mut stored);
        let (restored, _) = ArbTransactionSigned::from_compact(&stored, stored.len());
        assert_eq!(restored.tx_hash(), signed.tx_hash());
        assert_eq!(restored.encoded_2718(), ARB_ONE_OVERSIZED_TIP_TRANSACTION);
    }

    fn rlp(integer: &[u8]) -> Vec<u8> {
        let mut encoded = Vec::new();
        integer.encode(&mut encoded);
        encoded
    }

    fn encode_transaction(transaction_type: Option<u8>, fields: &[Vec<u8>]) -> Vec<u8> {
        let payload: Vec<u8> = fields.concat();
        let mut encoded = Vec::new();
        encoded.extend(transaction_type);
        Header {
            list: true,
            payload_length: payload.len(),
        }
        .encode(&mut encoded);
        encoded.extend_from_slice(&payload);
        encoded
    }

    fn dynamic_fee_transaction(overrides: &[(usize, &[u8])]) -> Vec<u8> {
        let mut fields = vec![
            rlp(&[0xa4, 0xb1]),
            rlp(&[5]),
            rlp(&[1]),
            rlp(&[0xc6, 0x5d, 0x40]),
            rlp(&[0x52, 0x08]),
            rlp(&[0x03; 20]),
            rlp(&[]),
            rlp(&[]),
            vec![EMPTY_LIST_CODE],
            rlp(&[]),
            rlp(&[1]),
            rlp(&[1]),
        ];
        for &(index, integer) in overrides {
            fields[index] = rlp(integer);
        }
        encode_transaction(Some(0x02), &fields)
    }

    fn set_code_transaction(overrides: &[(usize, &[u8])]) -> Vec<u8> {
        let mut fields = vec![
            rlp(&[0xa4, 0xb1]),
            rlp(&[5]),
            rlp(&[1]),
            rlp(&[0xc6, 0x5d, 0x40]),
            rlp(&[0x52, 0x08]),
            rlp(&[0x03; 20]),
            rlp(&[]),
            rlp(&[]),
            vec![EMPTY_LIST_CODE],
            vec![EMPTY_LIST_CODE],
            rlp(&[]),
            rlp(&[1]),
            rlp(&[1]),
        ];
        for &(index, integer) in overrides {
            fields[index] = rlp(integer);
        }
        encode_transaction(Some(0x04), &fields)
    }

    fn legacy_transaction(recovery_id: &[u8]) -> Vec<u8> {
        let fields = vec![
            rlp(&[5]),
            rlp(&[0xc6, 0x5d, 0x40]),
            rlp(&[0x52, 0x08]),
            rlp(&[0x03; 20]),
            rlp(&[]),
            rlp(&[]),
            rlp(recovery_id),
            rlp(&[1]),
            rlp(&[1]),
        ];
        encode_transaction(None, &fields)
    }

    fn signed_legacy_transaction(chain_id: Option<u64>) -> Vec<u8> {
        let unsigned_fields = vec![
            rlp(&[5]),
            rlp(OVER_128_BITS),
            rlp(&[0x52, 0x08]),
            rlp(&[0x03; 20]),
            rlp(&[]),
            rlp(&[]),
        ];
        let mut signing_fields = unsigned_fields.clone();
        if let Some(chain_id) = chain_id {
            signing_fields.extend([encode(chain_id), rlp(&[]), rlp(&[])]);
        }
        let signature = sign_message(
            B256::with_last_byte(1),
            keccak256(encode_transaction(None, &signing_fields)),
        )
        .expect("sign legacy transaction");
        let recovery_id = match chain_id {
            Some(chain_id) => 35 + 2 * chain_id + u64::from(signature.v()),
            None => 27 + u64::from(signature.v()),
        };
        let mut fields = unsigned_fields;
        fields.extend([
            encode(recovery_id),
            encode(signature.r()),
            encode(signature.s()),
        ]);
        encode_transaction(None, &fields)
    }

    fn rejected(encoded: &[u8]) -> bool {
        ArbTransactionSigned::decode_2718_exact(encoded)
            .expect("geth decodes it")
            .recover_signer()
            .is_err()
    }

    #[test]
    fn fees_up_to_256_bits_execute_clamped() {
        for fees in [
            [(TIP_FIELD, OVER_128_BITS)],
            [(TIP_FIELD, MAX_256_BITS)],
            [(FEE_CAP_FIELD, MAX_256_BITS)],
        ] {
            let encoded = dynamic_fee_transaction(&fees);
            assert!(!rejected(&encoded));
            let signed = ArbTransactionSigned::decode_2718_exact(&encoded).unwrap();
            assert_eq!(signed.encoded_2718(), encoded);
        }
        let signed = ArbTransactionSigned::decode_2718_exact(&dynamic_fee_transaction(&[(
            TIP_FIELD,
            MAX_256_BITS,
        )]))
        .unwrap();
        assert_eq!(signed.max_priority_fee_per_gas(), Some(u128::MAX));
        assert_eq!(signed.max_fee_per_gas(), 0xc65d40);
    }

    #[test]
    fn decodes_legacy_transaction_with_gas_price_above_128_bits() {
        for chain_id in [Some(42_161), None] {
            let encoded = signed_legacy_transaction(chain_id);
            let signed =
                ArbTransactionSigned::decode_2718_exact(&encoded).expect("geth decodes it");

            assert_eq!(signed.recover_signer().unwrap(), PRIVATE_KEY_ONE_ADDRESS);
            assert_eq!(*signed.tx_hash(), keccak256(&encoded));
            assert_eq!(signed.encoded_2718(), encoded);
            assert_eq!(signed.max_fee_per_gas(), u128::MAX);
        }
    }

    #[test]
    fn transactions_geth_decodes_but_rejects_are_rejected() {
        for encoded in [
            dynamic_fee_transaction(&[(CHAIN_ID_FIELD, &[0x01; 9])]),
            dynamic_fee_transaction(&[(TIP_FIELD, OVER_256_BITS)]),
            dynamic_fee_transaction(&[(FEE_CAP_FIELD, OVER_256_BITS)]),
            dynamic_fee_transaction(&[(VALUE_FIELD, OVER_256_BITS)]),
            dynamic_fee_transaction(&[(R_FIELD, OVER_256_BITS)]),
            dynamic_fee_transaction(&[(Y_PARITY_FIELD, &[2])]),
            legacy_transaction(&[29]),
        ] {
            assert!(rejected(&encoded));
        }
    }

    #[test]
    fn transactions_geth_cannot_decode_fail_to_decode() {
        assert!(
            ArbTransactionSigned::decode_2718_exact(&dynamic_fee_transaction(&[(
                TIP_FIELD,
                &[
                    0x00, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01,
                    0x01, 0x01, 0x01, 0x01
                ]
            )]))
            .is_err()
        );
        assert!(!rejected(&set_code_transaction(&[(
            TIP_FIELD,
            MAX_256_BITS
        )])));
        assert!(
            ArbTransactionSigned::decode_2718_exact(&set_code_transaction(&[(
                TIP_FIELD,
                OVER_256_BITS
            )]))
            .is_err()
        );
    }
}
