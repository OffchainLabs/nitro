// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use anyhow::{Context, Result};
use arb_spec_tests::ExecutionFixture;

use super::VerifyArgs;

pub fn run(args: VerifyArgs) -> Result<()> {
    let fixture = ExecutionFixture::load(&args.fixture)
        .with_context(|| format!("load fixture {}", args.fixture.display()))?;

    fixture
        .run(args.rpc.as_str())
        .map_err(|e| anyhow::anyhow!("verify failed: {e}"))?;

    println!("OK {}", args.fixture.display());
    Ok(())
}
