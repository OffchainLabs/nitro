// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The messages a replay fixture feeds its guest.

use alloy_consensus::{
    SignableTransaction, TxEnvelope, TxLegacy, crypto::secp256k1::sign_message,
    transaction::SignerRecoverable,
};
use alloy_eips::eip2718::Encodable2718;
use alloy_primitives::{Address, B256, Bytes, TxKind, U256, b256, keccak256};
use arbos::parse_l2::{L2_MESSAGE_KIND_BATCH, L2_MESSAGE_KIND_SIGNED_TX};
use arbos_types::{
    L1_MESSAGE_TYPE_BATCH_POSTING_REPORT, L1_MESSAGE_TYPE_ETH_DEPOSIT, L1_MESSAGE_TYPE_L2_MESSAGE,
    L1_MESSAGE_TYPE_SUBMIT_RETRYABLE, L1IncomingMessage, L1IncomingMessageHeader,
};

/// A transfer's own gas limit. Comfortably above the 21_000 intrinsic cost.
pub const TRANSFER_GAS_LIMIT: u64 = 1_000_000;

/// The key the fixture's sender signs with.
pub const SENDER_KEY: B256 =
    b256!("0x0000000000000000000000000000000000000000000000000000000000000001");

/// A signed transfer, and the L1 message that carries it.
#[derive(Debug, Clone)]
pub struct SignedTransfer {
    pub sender: Address,
    pub to: Address,
    pub value: U256,
    pub message: L1IncomingMessage,
}

/// One ETH transfer from [`SENDER_KEY`]'s account, as an L1 message.
pub fn signed_transfer(
    chain_id: u64,
    nonce: u64,
    to: Address,
    value: U256,
    gas_price: u128,
) -> SignedTransfer {
    let (sender, l2_msg) = signed_call(
        chain_id,
        nonce,
        to,
        Bytes::new(),
        value,
        gas_price,
        TRANSFER_GAS_LIMIT,
    );

    let mut message = L1IncomingMessage::default();
    message.header.kind = L1_MESSAGE_TYPE_L2_MESSAGE;
    message.l2_msg = l2_msg.into();

    SignedTransfer {
        sender,
        to,
        value,
        message,
    }
}

/// One legacy call from [`SENDER_KEY`]'s account, and its sender. The call is
/// returned as the SignedTx L2 sub-message, `[0x04 ‖ eip2718(signed tx)]`.
pub fn signed_call(
    chain_id: u64,
    nonce: u64,
    to: Address,
    input: Bytes,
    value: U256,
    gas_price: u128,
    gas_limit: u64,
) -> (Address, Vec<u8>) {
    let tx = TxLegacy {
        chain_id: Some(chain_id),
        nonce,
        gas_price,
        gas_limit,
        to: TxKind::Call(to),
        value,
        input,
    };
    let signature = sign_message(SENDER_KEY, tx.signature_hash()).expect("sign the call");
    let envelope = TxEnvelope::Legacy(tx.into_signed(signature));
    let sender = envelope
        .recover_signer()
        .expect("the signature we just made must recover");

    let mut l2_msg = Vec::with_capacity(1 + envelope.encode_2718_len());
    l2_msg.push(L2_MESSAGE_KIND_SIGNED_TX);
    envelope.encode_2718(&mut l2_msg);
    (sender, l2_msg)
}

/// L2 sub-messages bundled into one Batch L2 message, so they land in one block.
pub fn l2_batch(sub_messages: &[Vec<u8>]) -> Vec<u8> {
    let mut batch = vec![L2_MESSAGE_KIND_BATCH];
    for sub_message in sub_messages {
        batch.extend_from_slice(&(sub_message.len() as u64).to_be_bytes());
        batch.extend_from_slice(sub_message);
    }
    batch
}

/// An ETH deposit from the parent chain, and the delayed message carrying it.
#[derive(Debug, Clone)]
pub struct EthDeposit {
    pub from: Address,
    pub to: Address,
    pub value: U256,
    pub message: L1IncomingMessage,
}

/// One ETH deposit crediting `to`, as a delayed-inbox message.
pub fn eth_deposit(from: Address, to: Address, value: U256, request_id: B256) -> EthDeposit {
    let mut body = Vec::with_capacity(20 + 32);
    body.extend_from_slice(to.as_slice());
    body.extend_from_slice(&value.to_be_bytes::<32>());

    let message = L1IncomingMessage {
        header: L1IncomingMessageHeader {
            kind: L1_MESSAGE_TYPE_ETH_DEPOSIT,
            poster: from,
            request_id: Some(request_id),
            ..Default::default()
        },
        l2_msg: body.into(),
        ..Default::default()
    };

    EthDeposit {
        from,
        to,
        value,
        message,
    }
}

/// A batch posting report, and the delayed message carrying it.
#[derive(Debug, Clone)]
pub struct BatchPostingReport {
    pub poster: Address,
    pub batch_number: u64,
    pub l1_base_fee: U256,
    pub message: L1IncomingMessage,
}

/// One report saying `poster` put `batch` on the parent chain, as a delayed-inbox message.
pub fn batch_posting_report(
    poster: Address,
    batch_number: u64,
    batch: &[u8],
    batch_timestamp: u64,
    l1_base_fee: U256,
) -> BatchPostingReport {
    let mut body = Vec::with_capacity(32 + 20 + 32 + 32 + 32);
    body.extend_from_slice(&U256::from(batch_timestamp).to_be_bytes::<32>());
    body.extend_from_slice(poster.as_slice());
    body.extend_from_slice(keccak256(batch).as_slice());
    body.extend_from_slice(&U256::from(batch_number).to_be_bytes::<32>());
    body.extend_from_slice(&l1_base_fee.to_be_bytes::<32>());

    let message = L1IncomingMessage {
        header: L1IncomingMessageHeader {
            kind: L1_MESSAGE_TYPE_BATCH_POSTING_REPORT,
            poster,
            ..Default::default()
        },
        l2_msg: body.into(),
        ..Default::default()
    };

    BatchPostingReport {
        poster,
        batch_number,
        l1_base_fee,
        message,
    }
}

/// What a submit-retryable asks for. Named fields rather than nine positional
/// arguments, three of them `Address` and three `U256`: transposing two would
/// compile, and the test would then assert the wrong money.
#[derive(Debug, Clone)]
pub struct RetryableTicket {
    pub from: Address,
    pub retry_to: Address,
    pub beneficiary: Address,
    pub call_value: U256,
    pub deposit: U256,
    pub max_submission_fee: U256,
    pub gas_limit: u64,
    pub request_id: B256,
    pub l1_base_fee: U256,
    pub calldata: Vec<u8>,
}

/// A submit-retryable, and the delayed message carrying it.
#[derive(Debug, Clone)]
pub struct SubmitRetryable {
    pub ticket: RetryableTicket,
    pub message: L1IncomingMessage,
}

/// One submit-retryable creating a ticket for `ticket.retry_to`, as a
/// delayed-inbox message.
pub fn submit_retryable(ticket: RetryableTicket) -> SubmitRetryable {
    let word = |value: U256| value.to_be_bytes::<32>();
    let address_word = |address: Address| B256::left_padding_from(address.as_slice()).0;

    let mut body = Vec::with_capacity(32 * 9);
    body.extend_from_slice(&address_word(ticket.retry_to));
    body.extend_from_slice(&word(ticket.call_value));
    body.extend_from_slice(&word(ticket.deposit));
    body.extend_from_slice(&word(ticket.max_submission_fee));
    // Excess fee refund goes to the sender itself, so that refund is a
    // self-transfer and the sender's closing balance comes out exact.
    body.extend_from_slice(&address_word(ticket.from));
    body.extend_from_slice(&address_word(ticket.beneficiary));
    body.extend_from_slice(&word(U256::from(ticket.gas_limit)));
    // No fee cap, which is what actually suppresses the auto-redeem: ArbOS needs
    // both a cap at or above the base fee and `gas_limit >= TX_MIN_GAS` before it
    // schedules one, so raising the gas limit alone changes nothing here.
    body.extend_from_slice(&word(U256::ZERO));
    body.extend_from_slice(&word(U256::from(ticket.calldata.len())));
    body.extend_from_slice(&ticket.calldata);

    let message = L1IncomingMessage {
        header: L1IncomingMessageHeader {
            kind: L1_MESSAGE_TYPE_SUBMIT_RETRYABLE,
            poster: ticket.from,
            request_id: Some(ticket.request_id),
            l1_base_fee: Some(ticket.l1_base_fee),
            ..Default::default()
        },
        l2_msg: body.into(),
        ..Default::default()
    };

    SubmitRetryable { ticket, message }
}

#[cfg(test)]
mod tests {
    use alloy_consensus::Transaction;
    use alloy_eips::eip2718::Decodable2718;
    use alloy_primitives::address;
    use arbos::parse_l2::{ParsedL2Message, ParsedTransaction, parse_incoming_transactions};

    use super::*;

    /// The one transaction `parsed` carries, decoded the way a block producer
    /// would decode it.
    fn only_signed_tx(parsed: &[ParsedTransaction]) -> TxEnvelope {
        assert_eq!(parsed.len(), 1, "one transaction in the message");
        let ParsedTransaction::Signed(bytes) = &parsed[0] else {
            panic!("expected a signed transaction, got {:?}", parsed[0]);
        };
        TxEnvelope::decode_2718(&mut bytes.as_slice()).expect("decodes as a signed transaction")
    }

    const CHAIN_ID: u64 = 412346;
    const RECIPIENT: Address = Address::repeat_byte(0xbb);

    /// Secret key's address.
    const SENDER: Address = address!("7e5f4552091a69125d5dfcb7b8c2659029395bdf");

    #[test]
    fn the_sender_is_secret_key_ones_address() {
        let transfer = signed_transfer(CHAIN_ID, 0, RECIPIENT, U256::from(1u64), 0);
        assert_eq!(transfer.sender, SENDER);
    }

    #[test]
    fn arbos_parses_the_message_back_into_the_transfer() {
        let value = U256::from(1_000u64);
        let transfer = signed_transfer(CHAIN_ID, 3, RECIPIENT, value, 7);

        let ParsedL2Message::Transactions(parsed) = parse_incoming_transactions(&transfer.message)
        else {
            panic!("ArbOS parses the message");
        };

        let tx = only_signed_tx(&parsed);
        assert_eq!(
            tx.recover_signer().expect("recovers"),
            SENDER,
            "the transfer is charged to our sender"
        );
        assert_eq!(tx.to(), Some(RECIPIENT));
        assert_eq!(tx.value(), value);
        assert_eq!(tx.nonce(), 3);
    }

    #[test]
    fn arbos_parses_a_batch_back_into_its_calls_in_order() {
        let calls: Vec<_> = (0..3)
            .map(|nonce| {
                let input = Bytes::from(vec![nonce as u8; 4]);
                signed_call(CHAIN_ID, nonce, RECIPIENT, input, U256::ZERO, 7, 50_000).1
            })
            .collect();
        let message = L1IncomingMessage {
            header: L1IncomingMessageHeader {
                kind: L1_MESSAGE_TYPE_L2_MESSAGE,
                ..Default::default()
            },
            l2_msg: l2_batch(&calls).into(),
            ..Default::default()
        };

        let ParsedL2Message::Transactions(parsed) = parse_incoming_transactions(&message) else {
            panic!("ArbOS parses the message");
        };

        assert_eq!(parsed.len(), 3, "one transaction per call");
        for (nonce, tx) in parsed.chunks(1).enumerate() {
            let tx = only_signed_tx(tx);
            assert_eq!(tx.nonce(), nonce as u64);
            assert_eq!(tx.input().as_ref(), [nonce as u8; 4]);
        }
    }
}
