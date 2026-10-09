// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Following an accumulator down to the message bytes it commits to, through the
//! preimages `StatelessBlockValidator.RecordInboxPreimages`
//! (`staker/stateless_block_validator.go`) records, laid out as in
//! `arbnode/mel/preimage.go`. The bytes are what `wavmio.ReadInboxMessage` and
//! `wavmio.ReadDelayedInboxMessage` (`wavmio/higher.go`) serve.
//!
//! ```text
//! sequencerInboxAccs[n] -> BatchAccPreimage   -> posted batch bytes
//! delayedInboxAccs[i]   -> DelayedAccPreimage -> DelayedMessageHashPreimage -> l2msg
//! ```

use alloy_primitives::{Address, B256, U256};
use arb_chain_state::{PreimageError, PreimageResolver, PreimageType};
use arbos_types::{L1IncomingMessage, L1IncomingMessageHeader};

use crate::{
    accumulator::{delayed_acc, sequencer_acc},
    error::ReadError,
    parent_chain::ParentChainState,
};

/// A batch or delayed message could not be read from the preimages.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum MessageReadError {
    #[error(transparent)]
    Read(#[from] ReadError),

    #[error("batch {index} is not in the Bridge at this block")]
    BatchNotFound { index: u64 },

    #[error("delayed message {index} is not in the Bridge at this block")]
    DelayedMessageNotFound { index: u64 },

    #[error("no preimage for {what} {hash}: {source}")]
    Unresolved {
        what: &'static str,
        hash: B256,
        source: PreimageError,
    },

    #[error("the {what} preimage under {hash} is {len} bytes, not {want}")]
    WrongLength {
        what: &'static str,
        hash: B256,
        len: usize,
        want: usize,
    },

    #[error("delayed message {index} carries inbox sequence number {seq_num}")]
    WrongSequenceNumber { index: u64, seq_num: U256 },
}

/// Batch `index`'s posted bytes, as `wavmio.ReadInboxMessage` serves them,
/// from the Bridge `state` was opened on.
pub fn sequencer_message<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    index: u64,
) -> Result<Vec<u8>, MessageReadError> {
    let acc = sequencer_acc(state, index)?;
    batch_from_acc(state.resolver_mut(), index, acc)
}

/// Delayed message `index`'s bytes, as `wavmio.ReadDelayedInboxMessage` serves
/// them, from the Bridge `state` was opened on.
pub fn delayed_message<R: PreimageResolver>(
    state: &mut ParentChainState<R>,
    index: u64,
) -> Result<Vec<u8>, MessageReadError> {
    let acc = delayed_acc(state, index)?;
    delayed_from_acc(state.resolver_mut(), index, acc)
}

/// Batch `index`'s posted bytes, given `sequencerInboxAccs[index]`.
fn batch_from_acc<R: PreimageResolver>(
    resolver: &mut R,
    index: u64,
    acc: B256,
) -> Result<Vec<u8>, MessageReadError> {
    // Zero means the index is past the end: a real accumulator is a keccak hash, never zero.
    if acc.is_zero() {
        return Err(MessageReadError::BatchNotFound { index });
    }
    let preimage_bytes = resolve(
        resolver,
        "batch accumulator",
        acc,
        Some(BatchAccPreimage::LEN),
    )?;
    let preimage = BatchAccPreimage::decode(&preimage_bytes);
    resolve(resolver, "batch data hash", preimage.data_hash, None)
}

/// Delayed message `index`'s bytes, given `delayedInboxAccs[index]`.
fn delayed_from_acc<R: PreimageResolver>(
    resolver: &mut R,
    index: u64,
    acc: B256,
) -> Result<Vec<u8>, MessageReadError> {
    if acc.is_zero() {
        return Err(MessageReadError::DelayedMessageNotFound { index });
    }
    let preimage_bytes = resolve(
        resolver,
        "delayed accumulator",
        acc,
        Some(DelayedAccPreimage::LEN),
    )?;
    let preimage = DelayedAccPreimage::decode(&preimage_bytes);
    let delayed_msg_bytes = resolve(
        resolver,
        "message hash",
        preimage.message_hash,
        Some(DelayedMessageHashPreimage::LEN),
    )?;
    let delayed_msg = DelayedMessageHashPreimage::decode(&delayed_msg_bytes);
    if delayed_msg.inbox_seq_num != U256::from(index) {
        return Err(MessageReadError::WrongSequenceNumber {
            index,
            seq_num: delayed_msg.inbox_seq_num,
        });
    }
    let l2_msg = resolve(resolver, "message data hash", delayed_msg.data_hash, None)?;
    Ok(delayed_msg.into_message(l2_msg).serialize())
}

/// The keccak preimage of `hash`, checked to be `len` bytes when given.
///
/// Not hashed again: every `hash` comes from a proven accumulator or from a
/// preimage under one, so as in `arb-chain-state`'s walk the lookup is
/// content-addressed, and in the machine the oracle proves each read.
fn resolve<R: PreimageResolver>(
    resolver: &mut R,
    what: &'static str,
    hash: B256,
    len: Option<usize>,
) -> Result<Vec<u8>, MessageReadError> {
    let bytes = resolver
        .resolve_typed_preimage(PreimageType::Keccak256, hash)
        .map_err(|source| MessageReadError::Unresolved { what, hash, source })?;
    if let Some(want) = len
        && bytes.len() != want
    {
        return Err(MessageReadError::WrongLength {
            what,
            hash,
            len: bytes.len(),
            want,
        });
    }
    Ok(bytes)
}

/// `sequencerInboxAccs[n]`'s preimage, as `AbsBridge`
/// (`contracts/src/bridge/AbsBridge.sol`) accumulates it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct BatchAccPreimage {
    before_acc: B256,
    /// `keccak256` of the posted batch bytes.
    data_hash: B256,
    delayed_acc: B256,
}

impl BatchAccPreimage {
    const LEN: usize = 3 * 32;

    /// `bytes` is [`Self::LEN`] long, as `resolve` checks.
    fn decode(mut bytes: &[u8]) -> Self {
        Self {
            before_acc: B256::new(take(&mut bytes)),
            data_hash: B256::new(take(&mut bytes)),
            delayed_acc: B256::new(take(&mut bytes)),
        }
    }
}

/// `delayedInboxAccs[i]`'s preimage, as `AbsBridge` accumulates it.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct DelayedAccPreimage {
    prev_acc: B256,
    message_hash: B256,
}

impl DelayedAccPreimage {
    const LEN: usize = 2 * 32;

    /// `bytes` is [`Self::LEN`] long, as `resolve` checks.
    fn decode(mut bytes: &[u8]) -> Self {
        Self {
            prev_acc: B256::new(take(&mut bytes)),
            message_hash: B256::new(take(&mut bytes)),
        }
    }
}

/// `Messages.messageHash`'s preimage (`contracts/src/bridge/Messages.sol`): a
/// delayed message with its sender unpadded and its body hashed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct DelayedMessageHashPreimage {
    kind: u8,
    sender: Address,
    block_number: u64,
    timestamp: u64,
    /// The message's index in the Bridge, which nitro carries as the request ID.
    inbox_seq_num: U256,
    base_fee_l1: U256,
    /// `keccak256(l2msg)`.
    data_hash: B256,
}

impl DelayedMessageHashPreimage {
    const LEN: usize = 1 + 20 + 8 + 8 + 32 + 32 + 32;

    /// `bytes` is [`Self::LEN`] long, as `resolve` checks.
    fn decode(mut bytes: &[u8]) -> Self {
        Self {
            kind: u8::from_be_bytes(take(&mut bytes)),
            sender: Address::new(take(&mut bytes)),
            block_number: u64::from_be_bytes(take(&mut bytes)),
            timestamp: u64::from_be_bytes(take(&mut bytes)),
            inbox_seq_num: U256::from_be_bytes::<32>(take(&mut bytes)),
            base_fee_l1: U256::from_be_bytes::<32>(take(&mut bytes)),
            data_hash: B256::new(take(&mut bytes)),
        }
    }

    /// The delayed message this preimage commits to, `l2_msg` being its body.
    fn into_message(self, l2_msg: Vec<u8>) -> L1IncomingMessage {
        L1IncomingMessage {
            header: L1IncomingMessageHeader {
                kind: self.kind,
                poster: self.sender,
                block_number: self.block_number,
                timestamp: self.timestamp,
                request_id: Some(B256::from(self.inbox_seq_num)),
                l1_base_fee: Some(self.base_fee_l1),
            },
            l2_msg: l2_msg.into(),
            ..Default::default()
        }
    }
}

/// Splits the next `N` bytes off the front of `bytes`.
fn take<const N: usize>(bytes: &mut &[u8]) -> [u8; N] {
    let (field, rest) = bytes
        .split_first_chunk()
        .expect("resolve checked the length");
    *bytes = rest;
    *field
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use alloy_primitives::{address, b256, hex, keccak256};
    use arb_chain_state::{Preimages, StorageReadError};

    use super::*;
    use crate::test_utils::{
        BRIDGE, InboxFixture, MEL_CONFIG, bridge_with_accs, delayed_message_at, keccak_bucket,
        sample_inbox,
    };

    // `testMessage(3)` in `arbnode/mel/preimage_test.go`, as Go writes it out.

    /// `DelayedMessageHashPreimage(testMessage(3))`.
    const L1_MESSAGE_HASH_PREIMAGE: [u8; 133] = hex!(
        "03"                                                               // kind: an L2 message
        "000000000000000000000000000000000000124c"                         // sender
        "00000000000d3101"                                                 // block number
        "000000020c325c1c"                                                 // timestamp
        "0000000000000000000000000000000000000000000000000000000000000003" // inbox seq num
        "000000000000000000000000000000000000000000000000000009184e72a000" // base fee
        "277fff6f44721d5167de992c25229d56355e6fbe0d36b747ef97835028ed14e9" // keccak256(l2msg)
    );
    /// `testMessage(3).Serialize()`: what `wavmio.ReadDelayedInboxMessage` serves.
    const SERIALIZED_L1_MESSAGE: [u8; 116] = hex!(
        "03"                                                               // kind
        "000000000000000000000000000000000000000000000000000000000000124c" // sender, left-padded
        "00000000000d3101"                                                 // block number
        "000000020c325c1c"                                                 // timestamp
        "0000000000000000000000000000000000000000000000000000000000000003" // inbox seq num
        "000000000000000000000000000000000000000000000000000009184e72a000" // base fee
        "030201"                                                           // l2msg
    );
    /// `testMessage(3)`'s accumulator after `0xfeed`, as Go's
    /// `DelayedInboxMessage.AfterInboxAcc` computes it.
    const DELAYED_ACC: B256 =
        b256!("13e2aa9b264adbc6d5c446738617fbce9dd0962ee6c25223347a9c8b9bd9e17b");

    /// One read through the plain functions, over the sample inbox's preimages.
    type Read = fn(&mut Preimages, &InboxFixture) -> MessageReadError;

    #[test]
    fn follows_the_layouts_go_records() {
        // `DelayedAccPreimage` and `BatchAccPreimage` in `arbnode/mel/preimage.go`.
        let delayed_acc_bytes = [
            B256::left_padding_from(&hex!("feed")).as_slice(),
            keccak256(L1_MESSAGE_HASH_PREIMAGE).as_slice(),
        ]
        .concat();
        assert_eq!(keccak256(&delayed_acc_bytes), DELAYED_ACC);
        let batch = hex!("00abcd").to_vec();
        let batch_acc_bytes = [
            B256::left_padding_from(&hex!("aaaa")).as_slice(),
            keccak256(&batch).as_slice(),
            DELAYED_ACC.as_slice(),
        ]
        .concat();
        let batch_acc = keccak256(&batch_acc_bytes);
        let mut preimages: HashMap<B256, Vec<u8>> = [
            delayed_acc_bytes,
            L1_MESSAGE_HASH_PREIMAGE.to_vec(),
            vec![3, 2, 1],
            batch_acc_bytes,
            batch.clone(),
        ]
        .into_iter()
        .map(|preimage| (keccak256(&preimage), preimage))
        .collect();

        assert_eq!(batch_from_acc(&mut preimages, 0, batch_acc).unwrap(), batch);
        assert_eq!(
            delayed_from_acc(&mut preimages, 3, DELAYED_ACC).unwrap(),
            SERIALIZED_L1_MESSAGE
        );
    }

    /// Field by field, so a label swapped in both `decode` and `into_message`
    /// cannot hide.
    #[test]
    fn decodes_each_field_go_packs() {
        assert_eq!(
            DelayedMessageHashPreimage::decode(&L1_MESSAGE_HASH_PREIMAGE),
            DelayedMessageHashPreimage {
                kind: 3,
                sender: address!("0x000000000000000000000000000000000000124c"),
                block_number: 864513,
                timestamp: 8794561564,
                inbox_seq_num: U256::from(3),
                base_fee_l1: U256::from(10_000_000_000_000u64),
                data_hash: keccak256([3, 2, 1]),
            }
        );
    }

    /// A real accumulator is a keccak hash, so zero marks an index past the end.
    #[test]
    fn a_zero_accumulator_is_past_the_end() {
        let mut preimages = Preimages::new();

        assert_eq!(
            batch_from_acc(&mut preimages, 4, B256::ZERO).unwrap_err(),
            MessageReadError::BatchNotFound { index: 4 }
        );
        assert_eq!(
            delayed_from_acc(&mut preimages, 4, B256::ZERO).unwrap_err(),
            MessageReadError::DelayedMessageNotFound { index: 4 }
        );
    }

    #[test]
    fn a_missing_preimage_is_reported_with_its_hash() {
        let inbox = sample_inbox();
        let bucket = keccak_bucket(&inbox.message_preimages);
        let message_hash = DelayedAccPreimage::decode(&bucket[&inbox.delayed_accs[2]]).message_hash;
        let message_data_hash =
            DelayedMessageHashPreimage::decode(&bucket[&message_hash]).data_hash;
        let batch: Read =
            |preimages, inbox| batch_from_acc(preimages, 1, inbox.sequencer_accs[1]).unwrap_err();
        let delayed: Read =
            |preimages, inbox| delayed_from_acc(preimages, 2, inbox.delayed_accs[2]).unwrap_err();

        for (what, hash, read) in [
            ("batch accumulator", inbox.sequencer_accs[1], batch),
            ("batch data hash", keccak256(&inbox.batches[1]), batch),
            ("delayed accumulator", inbox.delayed_accs[2], delayed),
            ("message hash", message_hash, delayed),
            ("message data hash", message_data_hash, delayed),
        ] {
            let mut preimages = inbox.message_preimages.clone();
            let bucket = preimages.get_mut(&PreimageType::Keccak256).unwrap();
            assert!(bucket.remove(&hash).is_some(), "{what} was recorded");

            assert_eq!(
                read(&mut preimages, &inbox),
                MessageReadError::Unresolved {
                    what,
                    hash,
                    source: PreimageError::NotFound {
                        preimage_type: PreimageType::Keccak256,
                        hash
                    }
                }
            );
        }
    }

    /// Lookups are by hash alone, so a short or long preimage is served as is.
    #[test]
    fn a_preimage_of_the_wrong_length_is_rejected() {
        let inbox = sample_inbox();
        let message_hash = DelayedAccPreimage::decode(
            &keccak_bucket(&inbox.message_preimages)[&inbox.delayed_accs[0]],
        )
        .message_hash;
        let batch: Read =
            |preimages, inbox| batch_from_acc(preimages, 0, inbox.sequencer_accs[0]).unwrap_err();
        let delayed: Read =
            |preimages, inbox| delayed_from_acc(preimages, 0, inbox.delayed_accs[0]).unwrap_err();

        for (what, hash, want, read) in [
            ("batch accumulator", inbox.sequencer_accs[0], 96, batch),
            ("delayed accumulator", inbox.delayed_accs[0], 64, delayed),
            ("message hash", message_hash, 133, delayed),
        ] {
            for len in [want - 1, want + 1] {
                let mut preimages = inbox.message_preimages.clone();
                let bucket = preimages.get_mut(&PreimageType::Keccak256).unwrap();
                bucket.get_mut(&hash).unwrap().resize(len, 0);

                assert_eq!(
                    read(&mut preimages, &inbox),
                    MessageReadError::WrongLength {
                        what,
                        hash,
                        len,
                        want
                    }
                );
            }
        }
    }

    #[test]
    fn a_delayed_message_must_carry_its_own_index() {
        let mut inbox = InboxFixture::default();
        inbox.push_delayed_message(delayed_message_at(5));

        assert_eq!(
            delayed_from_acc(&mut inbox.message_preimages, 0, inbox.delayed_accs[0]).unwrap_err(),
            MessageReadError::WrongSequenceNumber {
                index: 0,
                seq_num: U256::from(5)
            }
        );
    }

    #[test]
    fn every_message_read_error_reads_as_intended() {
        let hash = B256::repeat_byte(0x11);
        let cases = [
            (
                MessageReadError::BatchNotFound { index: 4 },
                "batch 4 is not in the Bridge at this block".to_string(),
            ),
            (
                MessageReadError::DelayedMessageNotFound { index: 4 },
                "delayed message 4 is not in the Bridge at this block".to_string(),
            ),
            (
                MessageReadError::Unresolved {
                    what: "batch data hash",
                    hash,
                    source: PreimageError::NotFound {
                        preimage_type: PreimageType::Keccak256,
                        hash,
                    },
                },
                format!(
                    "no preimage for batch data hash {hash}: no Keccak256 preimage recorded for {hash}"
                ),
            ),
            (
                MessageReadError::WrongLength {
                    what: "message hash",
                    hash,
                    len: 132,
                    want: 133,
                },
                format!("the message hash preimage under {hash} is 132 bytes, not 133"),
            ),
            (
                MessageReadError::WrongSequenceNumber {
                    index: 0,
                    seq_num: U256::from(5),
                },
                "delayed message 0 carries inbox sequence number 5".to_string(),
            ),
        ];

        for (err, want) in cases {
            assert_eq!(err.to_string(), want);
        }
    }

    #[test]
    fn reads_every_batch_and_delayed_message_back() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        for (n, batch) in inbox.batches.iter().enumerate() {
            assert_eq!(&sequencer_message(&mut state, n as u64).unwrap(), batch);
        }
        for (i, msg) in inbox.delayed_messages.iter().enumerate() {
            assert_eq!(&delayed_message(&mut state, i as u64).unwrap(), msg);
        }
    }

    /// Past the end, the exclusion proof reads zero, and no message is there.
    #[test]
    fn a_message_past_the_end_is_not_found() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();
        let batches = inbox.batches.len() as u64;
        let delayed = inbox.delayed_messages.len() as u64;

        assert_eq!(
            sequencer_message(&mut state, batches).unwrap_err(),
            MessageReadError::BatchNotFound { index: batches }
        );
        assert_eq!(
            delayed_message(&mut state, delayed).unwrap_err(),
            MessageReadError::DelayedMessageNotFound { index: delayed }
        );
    }

    /// Only a proven absence is a missing message.
    #[test]
    fn a_message_under_an_unprovable_accumulator_is_a_storage_error() {
        let inbox = sample_inbox();
        let (mut preimages, block_hash) = inbox.record();
        let storage_root =
            bridge_with_accs(&inbox.delayed_accs, &inbox.sequencer_accs).storage_root(BRIDGE);
        let bucket = preimages.get_mut(&PreimageType::Keccak256).unwrap();
        assert!(bucket.remove(&storage_root).is_some());
        let mut state = ParentChainState::open(&mut preimages, block_hash, MEL_CONFIG).unwrap();

        assert!(matches!(
            sequencer_message(&mut state, 0),
            Err(MessageReadError::Read(ReadError::Storage(
                StorageReadError::SlotUnresolved { .. }
            )))
        ));
        assert!(matches!(
            delayed_message(&mut state, 0),
            Err(MessageReadError::Read(ReadError::Storage(
                StorageReadError::SlotUnresolved { .. }
            )))
        ));
    }
}
