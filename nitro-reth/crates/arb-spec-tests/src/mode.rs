// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum FixtureMode {
    #[default]
    Verify,
    Record,
    Compare,
}

impl FixtureMode {
    pub fn from_env() -> Self {
        match std::env::var("ARB_SPEC_MODE").as_deref() {
            Ok("record") => FixtureMode::Record,
            Ok("compare") => FixtureMode::Compare,
            _ => FixtureMode::Verify,
        }
    }
}
