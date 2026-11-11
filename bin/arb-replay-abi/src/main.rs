// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! CLI: `arb-replay-abi <input.wasm> <output.wasm>`.

use std::{env, fs};

use eyre::{Result, bail};

fn main() -> Result<()> {
    let args: Vec<String> = env::args().collect();
    let [_, input, output] = args.as_slice() else {
        bail!("usage: arb-replay-abi <input.wasm> <output.wasm>");
    };
    let wasm = fs::read(input)?;
    let rewritten = arb_replay_abi::apply_host_abi(&wasm)?;
    fs::write(output, rewritten)?;
    Ok(())
}
