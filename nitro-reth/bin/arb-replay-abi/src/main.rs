// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! CLI: `arb-replay-abi [--partial] <input.wasm> <output.wasm>`. `--partial`
//! skips the full binary's required-import check, for builds such as the MEL0
//! stand-in (NIT-5889) that never recover a signature.

use std::{env, fs};

use eyre::{Result, bail};

fn main() -> Result<()> {
    let args: Vec<String> = env::args().collect();
    let (partial, input, output) = match args.as_slice() {
        [_, input, output] => (false, input, output),
        [_, flag, input, output] if flag == "--partial" => (true, input, output),
        _ => bail!("usage: arb-replay-abi [--partial] <input.wasm> <output.wasm>"),
    };
    let wasm = fs::read(input)?;
    let rewritten = if partial {
        arb_replay_abi::rewrite_host_abi(&wasm)?
    } else {
        arb_replay_abi::apply_host_abi(&wasm)?
    };
    fs::write(output, rewritten)?;
    Ok(())
}
