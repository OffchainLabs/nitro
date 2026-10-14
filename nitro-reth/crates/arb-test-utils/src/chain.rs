// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A chain a replay guest can read, built by running the real code.
//!
//! [`ArbosHarness`] bootstraps ArbOS, the bundle that falls out becomes a trie,
//! and every node of that trie is filed under its own hash. What is left is
//! what a recording node would have left: a block hash, and preimages that
//! answer any read reachable from it.

use alloy_consensus::Header;
use alloy_primitives::{Address, B256, U256};
use arb_chain_state::{
    Preimages,
    test_utils::{AccountFixture, StateFixture, accounts_from_bundle, record_header_preimage},
};
use arbos::header::compute_arbos_mixhash;
use revm::database::states::bundle_state::BundleRetention;

use crate::ArbosHarness;

/// The ArbOS version the fixture bootstraps at, and the one its parent header
/// advertises in the mix hash.
pub const ARBOS_VERSION: u64 = 30;
pub const CHAIN_ID: u64 = 412346;

/// The parent block's number, and the L1 block it reports.
pub const PARENT_NUMBER: u64 = 9;
pub const PARENT_L1_BLOCK: u64 = 70;
/// Non-zero, so a guest that defaults the field instead of reading it is caught.
pub const PARENT_SEND_COUNT: u64 = 3;

/// A chain of one block: the state under it, and the preimages that prove it.
pub struct ChainFixture {
    pub state: StateFixture,
    pub preimages: Preimages,
    pub parent: Header,
    pub parent_hash: B256,
}

impl ChainFixture {
    /// Bootstraps ArbOS, funds `accounts`, and files the lot.
    pub fn build(accounts: impl IntoIterator<Item = (Address, U256)>) -> Self {
        let mut harness = ArbosHarness::new()
            .with_arbos_version(ARBOS_VERSION)
            .with_chain_id(CHAIN_ID)
            .initialize();

        // `ArbosHarness` builds its `State` with bundle updates on, so the
        // bootstrap writes sit in transitions until merged.
        let state = harness.state();
        state.merge_transitions(BundleRetention::PlainState);
        let bundle = state.take_bundle();

        let mut fixture_accounts = accounts_from_bundle(&bundle);
        fixture_accounts.extend(accounts.into_iter().map(|(address, balance)| {
            // Nonce 0 with a balance is a funded EOA that has never sent a
            // transaction — and non-empty, so the trie holds it.
            let mut account = AccountFixture::with_storage(address, []);
            account.nonce = 0;
            account.balance = balance;
            account
        }));

        let state = StateFixture::build(fixture_accounts);

        let mut preimages = Preimages::default();
        state.record_all(&mut preimages);

        let parent = Header {
            number: PARENT_NUMBER,
            state_root: state.state_root(),
            mix_hash: compute_arbos_mixhash(
                PARENT_SEND_COUNT,
                PARENT_L1_BLOCK,
                ARBOS_VERSION,
                false,
            ),
            ..Default::default()
        };
        let parent_hash = record_header_preimage(&mut preimages, &parent);

        Self {
            state,
            preimages,
            parent,
            parent_hash,
        }
    }
}

/// That the fixture is a chain a replay guest can actually read.
///
/// The guest reaches state through [`BlockStateDb`], so if these pass, the only
/// thing left between here and the guest is the host-import boundary.
#[cfg(test)]
mod tests {
    use alloy_primitives::address;
    use arb_chain_state::BlockStateDb;
    use arbos::{
        arbos_state::ArbosState,
        burn::SystemBurner,
        header::{extract_arbos_version_from_mix_hash, extract_send_count_from_mix_hash},
    };
    use revm::{Database, database::StateBuilder, primitives::KECCAK_EMPTY};

    use super::*;

    const FUNDED: Address = Address::repeat_byte(0xa1);
    const FUNDING: u64 = 1_000_000_000_000_000_000;

    fn fixture() -> ChainFixture {
        ChainFixture::build([(FUNDED, U256::from(FUNDING))])
    }

    /// The oracle resolves the parent header from its hash alone — the one
    /// input replay gets from the global state.
    #[test]
    fn the_parent_header_resolves_from_its_hash() {
        let chain = fixture();
        let db = BlockStateDb::open(chain.preimages.clone(), chain.parent_hash)
            .expect("open at the parent hash");

        assert_eq!(db.header(), &chain.parent, "the header did not round-trip");
        assert_eq!(db.header().number, PARENT_NUMBER);
        assert_eq!(db.state_root(), chain.state.state_root());
        assert_eq!(
            extract_arbos_version_from_mix_hash(db.header().mix_hash),
            ARBOS_VERSION
        );
        assert_eq!(
            extract_send_count_from_mix_hash(db.header().mix_hash),
            PARENT_SEND_COUNT
        );
    }

    /// ArbOS bootstrap gives each precompile a one-byte `INVALID` stub so it
    /// reads as an existing account. Drop it and `EXTCODESIZE` comes back zero.
    #[test]
    fn a_precompile_keeps_its_stub_code() {
        let chain = fixture();
        let mut db = BlockStateDb::open(chain.preimages.clone(), chain.parent_hash).unwrap();

        // ArbWasm, introduced at ArbOS 30 — the version the fixture builds at.
        let arb_wasm = address!("0000000000000000000000000000000000000071");
        let account = db.basic(arb_wasm).unwrap().expect("ArbWasm exists");
        assert_ne!(account.code_hash, KECCAK_EMPTY);
        assert_eq!(
            db.code_by_hash(account.code_hash)
                .unwrap()
                .original_bytes()
                .as_ref(),
            &[0xFE],
            "the oracle must serve the stub the leaf commits"
        );
    }

    #[test]
    fn the_funded_account_reads_back_through_the_oracle() {
        let chain = fixture();
        let mut db = BlockStateDb::open(chain.preimages.clone(), chain.parent_hash).unwrap();

        let account = db
            .basic(FUNDED)
            .unwrap()
            .expect("the funded EOA is present");
        assert_eq!(account.balance, U256::from(FUNDING));
        assert_eq!(account.nonce, 0, "a funded EOA has sent nothing yet");
    }

    /// The one that matters: ArbOS opens over preimage-backed state and reads
    /// what bootstrap wrote, with no provider and no database underneath.
    #[test]
    fn arbos_state_opens_over_the_oracle() {
        let chain = fixture();
        let db = BlockStateDb::open(chain.preimages.clone(), chain.parent_hash).unwrap();
        let mut state = StateBuilder::new().with_database(db).build();
        let state_ptr: *mut _ = &mut state;

        let arbos =
            ArbosState::open(&mut state, SystemBurner::new(None, false)).expect("open ArbOS state");

        assert_eq!(arbos.arbos_version(), ARBOS_VERSION);
        assert_eq!(
            // SAFETY: `arbos` borrows `state` for its lifetime, and reading a
            // storage-backed field needs the backend again. The two uses do not
            // overlap — `arbos` is only read through here — and `state`
            // outlives both. The same escape hatch `ArbosHarness` uses.
            arbos.chain_id(unsafe { &mut *state_ptr }).unwrap(),
            U256::from(CHAIN_ID)
        );
    }

    /// A read the recording never named must still resolve, by exclusion — the
    /// property `record_all` buys and the guest depends on.
    #[test]
    fn an_account_nobody_recorded_proves_absent() {
        let chain = fixture();
        let mut db = BlockStateDb::open(chain.preimages.clone(), chain.parent_hash).unwrap();

        assert_eq!(db.basic(Address::repeat_byte(0xee)).unwrap(), None);
    }
}
