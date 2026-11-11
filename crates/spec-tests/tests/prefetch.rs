// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use arb_spec_tests::{
    execution::PrefetchHint,
    runner::{fixtures_root, run_execution_fixture_with_prefetch},
};

const FIXTURE: &str = "stylus/cache/cache_lru_eviction_arbos60.json";

#[test]
#[cfg_attr(
    not(feature = "spec-binary"),
    ignore = "requires `--features spec-binary` plus ARB_SPEC_BINARY"
)]
fn prefetched_blocks_match_the_recorded_chain() {
    let counts = run_execution_fixture_with_prefetch(
        &fixtures_root().join(FIXTURE),
        PrefetchHint::NextMessage,
    )
    .unwrap_or_else(|err| panic!("fixture failed: {err}"));
    assert!(counts.committed > 0, "no prefetched block was committed");
    assert_eq!(counts.discarded, 0);
}

#[test]
#[cfg_attr(
    not(feature = "spec-binary"),
    ignore = "requires `--features spec-binary` plus ARB_SPEC_BINARY"
)]
fn mismatched_prefetches_are_discarded() {
    let counts = run_execution_fixture_with_prefetch(
        &fixtures_root().join(FIXTURE),
        PrefetchHint::WrongMessage,
    )
    .unwrap_or_else(|err| panic!("fixture failed: {err}"));
    assert_eq!(counts.committed, 0);
    assert!(counts.discarded > 0, "no mismatched prefetch was discarded");
}
