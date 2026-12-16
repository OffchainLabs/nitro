// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Seed of the classic replay entrypoint (replay.wasm design doc, P3).
//!
//! Reads the chain the host serves, produces the next block from it, and reports
//! that block back through the global state.

use cfg_if::cfg_if;
#[cfg(target_family = "wasm")]
use {
    alloy_consensus::TxReceipt,
    arb_replay::replay::{ReplayedBlock, replay_block},
    // Wasm-only: natively there is no `wavmio` host to read any of this from.
    arb_wavmio::{HostOracle, WavmioOracle},
};

fn main() {
    cfg_if! {
        // TEMPORARY (NIT-5968): remove once the real MEL driver takes over the `mel` build.
        if #[cfg(all(feature = "mel", target_family = "wasm"))] {
            arb_replay::mel_driver::run();
        } else if #[cfg(target_family = "wasm")] {
            replay_and_report();
        }
    }
    // jit counts only a `proc_exit(0)` as success
    #[cfg(target_family = "wasm")]
    std::process::exit(0);
}

/// The actual replay body. Currently, just a fraction of the final work.
///
/// Runs [`replay_block`], echoes what it produced, and reports the new block hash
/// and send root back through the global state.
#[cfg(target_family = "wasm")]
#[cfg_attr(feature = "mel", expect(dead_code))]
fn replay_and_report() {
    arb_crypto::install();

    let mut oracle = HostOracle::ready();
    let ReplayedBlock {
        parent,
        derived,
        executed,
    } = replay_block(oracle);

    println!(
        "arb-replay last block: ok (number {}, state root {}, mix hash {})",
        parent.number, parent.state_root, parent.mix_hash,
    );
    println!(
        "arb-replay next block: ok (number {}, timestamp {}, l1 block {}, arbos {}, delayed read {}, beneficiary {}, parent {})",
        derived.number,
        derived.timestamp,
        derived.l1_block_number,
        derived.arbos_version,
        u64::from_be_bytes(executed.header.nonce.0),
        executed.header.beneficiary,
        executed.header.parent_hash,
    );

    println!(
        "arb-replay executed: ok (txs {}, receipts {}, statuses {:?}, gas used {}, send root {}, receipts root {}, state root {})",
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
        executed.header.state_root,
    );

    // Report it. The host reads these two registers back; everything above exists to produce
    // them. The inbox position is not among them — the multiplexer already advanced it while
    // popping the message.
    oracle.set_last_block_hash(executed.header.hash());
    oracle.set_send_root(executed.send_root);
    println!(
        "arb-replay global state: ok (block hash {}, send root {})",
        executed.header.hash(),
        executed.send_root,
    );
}
