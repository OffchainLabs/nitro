// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! CLI: `arb-replay-abi [--skip-required-imports] <input.wasm> <output.wasm>`.
//! TEMPORARY (NIT-5968): the flag is for the MEL0 stand-in only; see `apply_host_abi`.

use std::{env, fs};

use eyre::{Result, bail};

fn main() -> Result<()> {
    let args: Vec<String> = env::args().collect();
    let (skip_required_imports, input, output) = match args.as_slice() {
        [_, input, output] => (false, input, output),
        [_, flag, input, output] if flag == "--skip-required-imports" => (true, input, output),
        _ => bail!("usage: arb-replay-abi [--skip-required-imports] <input.wasm> <output.wasm>"),
    };
    if skip_required_imports {
        eprintln!(
            "warning: skipping the required-import check; never ship this binary as the replay machine"
        );
    }
    let wasm = fs::read(input)?;
    let rewritten = arb_replay_abi::apply_host_abi(&wasm, skip_required_imports)?;
    fs::write(output, rewritten)?;
    Ok(())
}
