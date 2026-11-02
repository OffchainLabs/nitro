// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
#![cfg(not(target_family = "wasm"))]

use std::{fs::File, io::BufReader, path::PathBuf};

use alloy_primitives::{Address, B256};
use arb_replay::replay::replay_block;
use arb_wavmio::{
    IDX_INBOX_POSITION, IDX_LAST_BLOCKHASH, IDX_POSITION_WITHIN_MESSAGE, IDX_SEND_ROOT,
    PreimageType, WavmioOracle,
};
use nitro_validation::{ValidationInput, ValidationRequest, local_target};

#[derive(Debug, Clone)]
struct RecordedOracle(ValidationInput);

impl RecordedOracle {
    fn new(request: &ValidationRequest) -> Self {
        let input = ValidationInput::from_request(request, local_target())
            .expect("the recording's inputs are well formed");
        Self(input)
    }
}

impl WavmioOracle for RecordedOracle {
    fn last_block_hash(&self) -> B256 {
        B256::from(self.0.large_globals[IDX_LAST_BLOCKHASH as usize])
    }

    fn set_last_block_hash(&mut self, hash: B256) {
        self.0.large_globals[IDX_LAST_BLOCKHASH as usize] = hash.0;
    }

    fn set_send_root(&mut self, root: B256) {
        self.0.large_globals[IDX_SEND_ROOT as usize] = root.0;
    }

    fn target_parent_chain_block_hash(&self) -> B256 {
        unimplemented!("the recording drives a classic replay, not a MEL one")
    }

    fn mel_config_address(&self) -> Address {
        unimplemented!("the recording drives a classic replay, not a MEL one")
    }

    fn inbox_position(&self) -> u64 {
        self.0.small_globals[IDX_INBOX_POSITION as usize]
    }

    fn set_inbox_position(&mut self, pos: u64) {
        self.0.small_globals[IDX_INBOX_POSITION as usize] = pos;
    }

    fn position_within_message(&self) -> u64 {
        self.0.small_globals[IDX_POSITION_WITHIN_MESSAGE as usize]
    }

    fn set_position_within_message(&mut self, pos: u64) {
        self.0.small_globals[IDX_POSITION_WITHIN_MESSAGE as usize] = pos;
    }

    fn read_inbox_message(&self, msg_num: u64) -> Vec<u8> {
        self.0
            .sequencer_messages
            .get(&msg_num)
            .unwrap_or_else(|| panic!("no sequencer message {msg_num} in the recording"))
            .clone()
    }

    fn read_delayed_inbox_message(&self, seq_num: u64) -> Vec<u8> {
        self.0
            .delayed_messages
            .get(&seq_num)
            .unwrap_or_else(|| panic!("no delayed message filed at {seq_num} in the recording"))
            .clone()
    }

    fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8> {
        self.0
            .preimages
            .get(&(ty as u8))
            .and_then(|by_hash| by_hash.get(&hash.0))
            .unwrap_or_else(|| panic!("no {ty:?} preimage for {hash} in the recording"))
            .clone()
    }

    fn validate_certificate(&self, ty: PreimageType, hash: B256) -> bool {
        unimplemented!("the recording carries no {ty:?} certificate to validate for {hash}")
    }
}

/// The recording committed for `_validation-tests.yml`, read from the repo root.
fn recording() -> ValidationRequest {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../../.github/workflows/testdata/block_inputs.json");
    let file = File::open(&path).unwrap_or_else(|err| panic!("open {}: {err}", path.display()));
    ValidationRequest::from_reader(BufReader::new(file)).expect("the recording parses")
}

#[test]
fn replay_reaches_the_recorded_end_state() {
    let request = recording();
    let expected = request
        .expected_end_state
        .clone()
        .expect("the recording carries the end state Go reached");

    let replayed = replay_block(RecordedOracle::new(&request));

    assert_eq!(
        replayed.executed.header.hash(),
        B256::from(expected.block_hash.0),
        "replay must produce the block Go recorded"
    );
    assert_eq!(
        replayed.executed.send_root,
        B256::from(expected.send_root.0),
        "replay must produce the send root Go recorded"
    );
}
