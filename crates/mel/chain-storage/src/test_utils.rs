// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A Bridge to read from in tests: an account with the accumulator arrays laid
//! out as the contract lays them out, and a MEL config naming it, on top of
//! `arb-chain-state`'s fixtures, which this module re-exports so a test imports
//! everything from one place.
//! [`InboxFixture`] adds the messages the accumulators commit to.

use alloy_primitives::{Address, B256, Bytes, U256, keccak256};
pub use arb_chain_state::test_utils::*;
use arb_chain_state::{PreimageType, Preimages, record_preimage};

use crate::{
    AccumulatorRequest,
    slots::{
        BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT,
        MEL_CONFIG_BRIDGE_SLOT, array_element_slot, slot,
    },
};

/// The Bridge in [`bridge_fixture`].
pub const BRIDGE: Address = Address::repeat_byte(0xb0);
/// A second account in [`bridge_fixture`], so its state trie branches.
pub const OTHER: Address = Address::repeat_byte(0xc0);
/// An address [`bridge_fixture`] does not hold, for absent-account cases.
pub const MISSING: Address = Address::repeat_byte(0xde);
/// The MEL config contract in every fixture, pointing at [`BRIDGE`].
pub const MEL_CONFIG: Address = Address::repeat_byte(0xcf);
/// The fixture Bridge's code: a deployed Bridge is a contract.
pub const BRIDGE_CODE: Bytes = Bytes::from_static(b"bridge code");

/// The accumulators the fixture bridge holds.
pub const SEQUENCER_ACCS: [u64; 2] = [0xa1, 0xa2];
pub const DELAYED_ACCS: [u64; 1] = [0xd1];

/// The storage word `value` as [`ParentChainState`](crate::ParentChainState)
/// returns it.
pub fn word(value: u64) -> B256 {
    B256::from(U256::from(value))
}

/// A bridge-shaped account: both array lengths, and entries of each array,
/// with the MEL config naming it, so a read can start from the config address.
pub fn bridge_fixture() -> StateFixture {
    bridge_with_accs(&DELAYED_ACCS.map(word), &SEQUENCER_ACCS.map(word))
}

/// [`bridge_fixture`] with the given arrays.
pub fn bridge_with_accs(delayed_accs: &[B256], sequencer_accs: &[B256]) -> StateFixture {
    StateFixture::build(bridge_accounts(delayed_accs, sequencer_accs))
}

/// The [`MEL_CONFIG`] account, its Bridge slot holding `bridge`.
pub fn config_account(bridge: Address) -> AccountFixture {
    AccountFixture::with_storage(
        MEL_CONFIG,
        [(
            slot(MEL_CONFIG_BRIDGE_SLOT),
            U256::from_be_slice(bridge.as_slice()),
        )],
    )
}

fn bridge_accounts(delayed_accs: &[B256], sequencer_accs: &[B256]) -> Vec<AccountFixture> {
    let mut storage = vec![
        (
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            U256::from(delayed_accs.len()),
        ),
        (
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            U256::from(sequencer_accs.len()),
        ),
    ];
    for (i, acc) in sequencer_accs.iter().enumerate() {
        storage.push((
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, i as u64),
            U256::from_be_bytes(acc.0),
        ));
    }
    for (i, acc) in delayed_accs.iter().enumerate() {
        storage.push((
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, i as u64),
            U256::from_be_bytes(acc.0),
        ));
    }
    vec![
        AccountFixture::with_storage(BRIDGE, storage).with_code(BRIDGE_CODE),
        // So the state trie branches rather than holding a lone leaf.
        AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
        config_account(BRIDGE),
    ]
}

/// How many entries [`deep_bridge_fixture`] puts in each accumulator array.
pub const DEEP_ACCS: u64 = 256;

/// The sequencer accumulator [`deep_bridge_fixture`] holds at `index`.
pub fn deep_sequencer_acc(index: u64) -> U256 {
    U256::from(0x5e00_0000u64 + index)
}

/// The delayed accumulator [`deep_bridge_fixture`] holds at `index`.
pub fn deep_delayed_acc(index: u64) -> U256 {
    U256::from(0xde00_0000u64 + index)
}

/// A Bridge with [`DEEP_ACCS`] entries in each array.
///
/// [`bridge_fixture`]'s five slots all sit near the storage root, so proofs
/// over it never cross a branch or an extension. This one is deep enough that
/// they do, and that an absent index ends at a diverging leaf.
pub fn deep_bridge_fixture() -> StateFixture {
    let mut storage = vec![
        (
            slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT),
            U256::from(DEEP_ACCS),
        ),
        (
            slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT),
            U256::from(DEEP_ACCS),
        ),
    ];
    for index in 0..DEEP_ACCS {
        storage.push((
            array_element_slot(BRIDGE_SEQUENCER_INBOX_ACCS_LEN_SLOT, index),
            deep_sequencer_acc(index),
        ));
        storage.push((
            array_element_slot(BRIDGE_DELAYED_INBOX_ACCS_LEN_SLOT, index),
            deep_delayed_acc(index),
        ));
    }
    StateFixture::build([
        AccountFixture::with_storage(BRIDGE, storage).with_code(BRIDGE_CODE),
        AccountFixture::with_storage(OTHER, [(B256::repeat_byte(0x01), U256::from(5))]),
        config_account(BRIDGE),
    ])
}

/// Batches and delayed messages accumulated as `AbsBridge`
/// (`contracts/src/bridge/AbsBridge.sol`) accumulates them, with the preimages
/// `StatelessBlockValidator.RecordInboxPreimages`
/// (`staker/stateless_block_validator.go`) records for each.
#[derive(Debug, Default)]
pub struct InboxFixture {
    pub batches: Vec<Vec<u8>>,
    pub sequencer_accs: Vec<B256>,
    pub delayed_messages: Vec<Vec<u8>>,
    pub delayed_accs: Vec<B256>,
    pub message_preimages: Preimages,
}

impl InboxFixture {
    /// `msg` is the delayed message as `wavmio.ReadDelayedInboxMessage` serves it.
    pub fn push_delayed_message(&mut self, msg: Vec<u8>) {
        // `Messages.messageHash`'s preimage (`contracts/src/bridge/Messages.sol`):
        // the sender unpadded, the body hashed.
        let (header, l2_msg) = msg.split_at(113);
        let delayed_msg_bytes =
            [&header[..1], &header[13..], keccak256(l2_msg).as_slice()].concat();
        let prev_acc = self.delayed_accs.last().copied().unwrap_or_default();
        let acc_bytes = [
            prev_acc.as_slice(),
            keccak256(&delayed_msg_bytes).as_slice(),
        ]
        .concat();
        self.delayed_accs.push(keccak256(&acc_bytes));
        for preimage in [acc_bytes, delayed_msg_bytes, l2_msg.to_vec()] {
            record_keccak_preimage(&mut self.message_preimages, preimage);
        }
        self.delayed_messages.push(msg);
    }

    /// `data` is the 40-byte header, then the payload; the header ends in the
    /// `afterDelayedMessagesRead` that picks the delayed accumulator folded in.
    pub fn push_batch(&mut self, data: Vec<u8>) {
        let after_delayed = u64::from_be_bytes(data[32..40].try_into().expect("8 bytes"));
        let delayed_acc = match after_delayed {
            0 => B256::ZERO,
            read => self.delayed_accs[read as usize - 1],
        };
        let before_acc = self.sequencer_accs.last().copied().unwrap_or_default();
        let acc_bytes = [
            before_acc.as_slice(),
            keccak256(&data).as_slice(),
            delayed_acc.as_slice(),
        ]
        .concat();
        self.sequencer_accs.push(keccak256(&acc_bytes));
        for preimage in [acc_bytes, data.clone()] {
            record_keccak_preimage(&mut self.message_preimages, preimage);
        }
        self.batches.push(data);
    }

    /// A replay's oracle at one block holding this inbox: the header, the MEL
    /// config's Bridge slot, proofs of every accumulator and of the first index
    /// past each end, and the message preimages. Returns it with the block hash.
    pub fn record(&self) -> (Preimages, B256) {
        let fixture = bridge_with_accs(&self.delayed_accs, &self.sequencer_accs);
        let delayed: Vec<u64> = (0..=self.delayed_accs.len() as u64).collect();
        let sequencer: Vec<u64> = (0..=self.sequencer_accs.len() as u64).collect();
        let slots = AccumulatorRequest {
            delayed: &delayed,
            sequencer: &sequencer,
        }
        .slots();

        let mut preimages = self.message_preimages.clone();
        let block_hash =
            record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
        record_proof_node_preimages(
            &mut preimages,
            &fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
        );
        record_proof_node_preimages(&mut preimages, &fixture.eip1186_response(BRIDGE, &slots));
        (preimages, block_hash)
    }
}

/// A replay's oracle at a block whose Bridge holds `batch_count` batches, and its hash.
pub fn record_batch_count(batch_count: u64) -> (Preimages, B256) {
    let fixture = bridge_with_accs(&[], &vec![word(1); batch_count as usize]);
    let mut preimages = Preimages::new();
    let block_hash = record_header_preimage(&mut preimages, &header_at(42, fixture.state_root()));
    record_proof_node_preimages(
        &mut preimages,
        &fixture.eip1186_response(MEL_CONFIG, &[slot(MEL_CONFIG_BRIDGE_SLOT)]),
    );
    record_proof_node_preimages(
        &mut preimages,
        &fixture.eip1186_response(BRIDGE, &AccumulatorRequest::default().slots()),
    );
    (preimages, block_hash)
}

fn record_keccak_preimage(preimages: &mut Preimages, value: Vec<u8>) {
    record_preimage(preimages, PreimageType::Keccak256, keccak256(&value), value);
}

/// Three delayed messages, then batches reading none and two of them.
pub fn sample_inbox() -> InboxFixture {
    let mut inbox = InboxFixture::default();
    for seq_num in 0..3 {
        inbox.push_delayed_message(delayed_message_at(seq_num));
    }
    inbox.push_batch(batch_at(0, 0));
    inbox.push_batch(batch_at(1, 2));
    inbox
}

/// A delayed message's bytes, every field distinct so a transposed or
/// dropped one cannot read back.
pub fn delayed_message_at(seq_num: u64) -> Vec<u8> {
    [
        &[3u8][..],
        Address::repeat_byte(0x11).into_word().as_slice(),
        &(0x2222 + seq_num).to_be_bytes(),
        &(0x3333 + seq_num).to_be_bytes(),
        B256::from(U256::from(seq_num)).as_slice(),
        B256::from(U256::from(0x4444)).as_slice(),
        &[seq_num as u8, 0xde, 0xad, 0xbe, 0xef],
    ]
    .concat()
}

/// Batch `index`'s bytes: the 40-byte header, ending in `after_delayed`, then
/// a payload.
pub fn batch_at(index: u64, after_delayed: u64) -> Vec<u8> {
    let mut data: Vec<u8> = [100, 200, 300, 400]
        .map(|bound| bound + index)
        .into_iter()
        .chain([after_delayed])
        .flat_map(u64::to_be_bytes)
        .collect();
    data.extend([index as u8, 0xab, 0xcd]);
    data
}
