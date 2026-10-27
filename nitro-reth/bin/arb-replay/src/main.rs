// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! Reads the chain the host serves and replays its next block.

use cfg_if::cfg_if;
#[cfg(target_family = "wasm")]
use {
    alloy_consensus::TxReceipt,
    arb_chain_state::{BlockStateDb, OracleResolver},
    arb_replay::{
        execute::{execute_block, slot_reader},
        replay::{derive_new_block_header, next_message},
    },
    // Wasm-only: natively there is no `wavmio` host to read any of this from.
    arb_wavmio::{HostOracle, WavmioOracle},
    arbos::header::{read_chain_id, read_l2_base_fee},
};

fn main() {
    cfg_if! {
        // TEMPORARY (NIT-5968): remove once the real MEL driver takes over the `mel` build.
        if #[cfg(all(feature = "mel", target_family = "wasm"))] {
            // Same host imports as the full build.
            arb_crypto::install();
            let mut oracle = HostOracle::ready();
            let target_parent_chain_block_hash = read_mel_inputs(oracle);
            arb_replay::exit_early::jump_to_recorded_end_state(
                &mut oracle,
                target_parent_chain_block_hash,
            );
        } else if #[cfg(target_family = "wasm")] {
            replay_block();
        }
    }
}

/// Reads the two parent-chain inputs MEL extraction runs up to, and echoes them
/// so the harness can assert both ends of each call. Returns the target
/// parent-chain block hash, the only one the exit-early stand-in needs.
///
/// An input the host never set (all ones, or zero) traps rather than being used.
/// A config word with non-zero high 12 bytes traps too: it is not an address
/// the host could have padded, so truncating it would hide a host bug.
#[cfg(all(feature = "mel", target_family = "wasm"))]
fn read_mel_inputs(oracle: impl WavmioOracle) -> alloy_primitives::B256 {
    let target_parent_chain_block_hash = oracle.target_parent_chain_block_hash();
    let mel_config_address = oracle.mel_config_address();
    println!(
        "arb-replay mel inputs: ok (target parent-chain block hash {target_parent_chain_block_hash}, mel config {mel_config_address})"
    );
    target_parent_chain_block_hash
}

/// The actual replay body. Currently, just a fraction of the final work.
///
/// Opens the state of the block provided by the host, reads the next message,
/// derives the block header, and executes the block — everything but the state
/// root.
#[cfg(target_family = "wasm")]
#[cfg_attr(feature = "mel", expect(dead_code))]
fn replay_block() {
    arb_crypto::install();

    // 1. Open the state of the block the host pinned in register 0.
    let wavmio_oracle = HostOracle::ready();
    let last_block_hash = wavmio_oracle.last_block_hash();
    let db = BlockStateDb::open(OracleResolver::new(wavmio_oracle), last_block_hash)
        .expect("the host must serve the block it pinned in register 0");
    let parent = db.header().clone();
    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        parent.number, parent.state_root, parent.mix_hash,
    );

    // 2. Read the message to process, and derive the header it implies.
    let delayed_messages_read = u64::from_be_bytes(parent.nonce.0);
    let message = next_message(wavmio_oracle, delayed_messages_read);
    let base_fee = read_l2_base_fee(&slot_reader(&db)).expect("infallible reads");
    let (derived, header) = derive_new_block_header(&parent, &message, base_fee);
    println!(
        "arb-replay next block: ok (number {}, timestamp {}, l1 block {}, arbos {}, delayed read {}, beneficiary {}, parent {})",
        derived.number,
        derived.timestamp,
        derived.l1_block_number,
        derived.arbos_version,
        u64::from_be_bytes(header.nonce.0),
        header.beneficiary,
        header.parent_hash,
    );

    // 3. Execute it.
    let chain_id = read_chain_id(&slot_reader(&db))
        .expect("infallible reads")
        .expect("ArbOS state must carry a chain id");
    let executed = execute_block(db, &parent, header, &derived, &message, chain_id);
    println!(
        "arb-replay executed: ok (txs {}, receipts {}, statuses {:?}, gas used {}, send root {}, receipts root {})",
        executed.transactions.len(),
        executed.receipts.len(),
        executed
            .receipts
            .iter()
            .map(|receipt| u8::from(receipt.status()))
            .collect::<Vec<_>>(),
        executed.header.gas_used,
        executed.send_root,
        executed.header.receipts_root,
    );
}
