// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! A chain a replay guest can read, built by running the real code.
//!
//! [`ArbosHarness`] bootstraps ArbOS, the bundle that falls out becomes a trie,
//! and every node of that trie is filed under its own hash.

use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
};

use alloy_consensus::Header;
use alloy_eips::eip4844::VERSIONED_HASH_VERSION_KZG;
use alloy_primitives::{Address, B64, B256, Bytes, U256, address, b256, keccak256};
use arb_chain_state::{
    Preimages, record_preimage,
    test_utils::{AccountFixture, StateFixture, accounts_from_bundle, record_header_preimage},
};
use arb_chainspec::arbos_version::ARBOS_VERSION_30;
use arb_da::encode_blobs;
use arb_inbox::{
    BLOB_HASHES_HEADER_BYTE,
    test_utils::{delayed_message_batch, l2_message_batch},
};
use arb_stylus::compress_classic_program_code;
use arb_wavmio::{PreimageType, WavmioOracle};
use arbos::header::compute_arbos_mixhash;
use arbos_types::BATCH_POSTER_ADDRESS;
use revm::database::states::bundle_state::BundleRetention;

use crate::{
    ArbosHarness, BatchPostingReport, EthDeposit, RetryableTicket, SignedTransfer, SubmitRetryable,
    batch_posting_report, eth_deposit, inbox::l2_batch, signed_call, signed_transfer,
    submit_retryable,
};

pub const CHAIN_ID: u64 = 412346;

/// The parent block's number, and the L1 block it reports.
pub const PARENT_NUMBER: u64 = 9;
pub const PARENT_TIMESTAMP: u64 = 1_700_000_000;
pub const PARENT_DELAYED_MESSAGES_READ: u64 = 4;
pub const PARENT_GAS_LIMIT: u64 = 32_000_000;
pub const PARENT_L1_BLOCK: u64 = 70;
/// Non-zero, so a guest that defaults the field instead of reading it is caught.
pub const PARENT_SEND_COUNT: u64 = 3;

/// Where the fixture's transfer sends its value, and how much.
pub const RECIPIENT: Address = Address::repeat_byte(0xbb);
pub const TRANSFER_VALUE: U256 = U256::from_limbs([1_000_000_000_000_000_000, 0, 0, 0]);
pub const SENDER_BALANCE: U256 = U256::from_limbs([10_000_000_000_000_000_000, 0, 0, 0]);
pub const TRANSFER_GAS_PRICE: u128 = 1_000_000_000;
/// A nonce far ahead of the sender's, so ArbOS refuses the transfer outright
/// instead of running it and reverting.
pub const REJECTED_TRANSFER_NONCE: u64 = 7;

/// The sequencer message the fixture's batch occupies.
pub const BATCH_POSITION: u64 = 0;

/// Who the fixture's deposit credits, how much, and the request id the bridge
/// stamps on it.
pub const DEPOSIT_FROM: Address = Address::repeat_byte(0xdd);
pub const DEPOSIT_RECIPIENT: Address = Address::repeat_byte(0xcc);
pub const DEPOSIT_VALUE: U256 = U256::from_limbs([2_000_000_000_000_000_000, 0, 0, 0]);
pub const DEPOSIT_REQUEST_ID: B256 =
    b256!("0x00000000000000000000000000000000000000000000000000000000000000d1");

/// Who the fixture's retryable is from, where it points, and what it locks up.
pub const RETRYABLE_FROM: Address = Address::repeat_byte(0xa1);
pub const RETRYABLE_TO: Address = Address::repeat_byte(0xa2);
pub const RETRYABLE_BENEFICIARY: Address = Address::repeat_byte(0xa3);
pub const RETRYABLE_CALL_VALUE: U256 = U256::from_limbs([500_000_000_000_000_000, 0, 0, 0]);
pub const RETRYABLE_DEPOSIT: U256 = U256::from_limbs([3_000_000_000_000_000_000, 0, 0, 0]);
/// Generous, so the fee ArbOS computes from the message's L1 base fee fits under it.
pub const RETRYABLE_MAX_SUBMISSION_FEE: U256 =
    U256::from_limbs([1_000_000_000_000_000_000, 0, 0, 0]);
pub const RETRYABLE_REQUEST_ID: B256 =
    b256!("0x00000000000000000000000000000000000000000000000000000000000000d2");
/// Gas and a fee cap above the base fee, so the submit schedules an auto-redeem.
pub const RETRYABLE_AUTO_REDEEM_GAS: u64 = 100_000;
pub const RETRYABLE_AUTO_REDEEM_FEE_CAP: U256 = U256::from_limbs([2_000_000_000, 0, 0, 0]);

/// What the fixture's parent-chain messages report the L1 base fee was.
pub const PARENT_L1_BASE_FEE: U256 = U256::from_limbs([1_000_000_000, 0, 0, 0]);

pub const ARB_WASM: Address = address!("0000000000000000000000000000000000000071");
pub const STYLUS_TX_GAS_LIMIT: u64 = 10_000_000;
/// ArbWasm refunds whatever the data fee does not use.
pub const ACTIVATION_VALUE: U256 = U256::from_limbs([1_000_000_000_000_000, 0, 0, 0]);

#[derive(Debug, Clone)]
pub enum StylusTx {
    Activate(Address),
    Call(Address, Bytes),
}

impl StylusTx {
    fn signed(&self, nonce: u64) -> (Address, Vec<u8>) {
        let (to, input, value) = match self {
            Self::Activate(program) => {
                let selector = &keccak256("activateProgram(address)")[..4];
                let input = [selector, program.into_word().as_slice()].concat();
                (ARB_WASM, input.into(), ACTIVATION_VALUE)
            }
            Self::Call(program, calldata) => (*program, calldata.clone(), U256::ZERO),
        };
        signed_call(
            CHAIN_ID,
            nonce,
            to,
            input,
            value,
            TRANSFER_GAS_PRICE,
            STYLUS_TX_GAS_LIMIT,
        )
    }
}

/// The transactions a [`ChainFixture`]'s block carries.
#[derive(Debug, Clone)]
pub enum FixtureBlock {
    Transfer(SignedTransfer),
    Deposit(EthDeposit),
    Report(BatchPostingReport),
    Retryable(Box<SubmitRetryable>), // Boxed for clippy's `large_enum_variant`
    Stylus { sender: Address },
}

impl FixtureBlock {
    pub fn transfer(&self) -> &SignedTransfer {
        match self {
            Self::Transfer(transfer) => transfer,
            other => panic!("this fixture's block is a {other:?}, not a transfer"),
        }
    }

    pub fn deposit(&self) -> &EthDeposit {
        match self {
            Self::Deposit(deposit) => deposit,
            other => panic!("this fixture's block is a {other:?}, not a deposit"),
        }
    }

    pub fn report(&self) -> &BatchPostingReport {
        match self {
            Self::Report(report) => report,
            other => panic!("this fixture's block is a {other:?}, not a report"),
        }
    }

    pub fn retryable(&self) -> &SubmitRetryable {
        match self {
            Self::Retryable(retryable) => retryable,
            other => panic!("this fixture's block is a {other:?}, not a retryable"),
        }
    }

    /// The accounts this block needs funded before it can run. Only a transfer
    /// or a Stylus block does: a deposit and a retryable both mint, their senders
    /// live on the parent chain, and a report only moves pricing state.
    fn prefunded(&self) -> Option<(Address, U256)> {
        match self {
            Self::Transfer(transfer) => Some((transfer.sender, SENDER_BALANCE)),
            Self::Stylus { sender, .. } => Some((*sender, SENDER_BALANCE)),
            Self::Deposit(_) | Self::Report(_) | Self::Retryable(_) => None,
        }
    }
}

/// A chain of one block: the state under it, and the preimages that prove it.
pub struct ChainFixture {
    pub state: StateFixture,
    pub preimages: Preimages,
    pub parent: Header,
    pub parent_hash: B256,
    pub block: FixtureBlock,
    pub sequencer_batch: Vec<u8>,
    delayed: BTreeMap<u64, Vec<u8>>,
}

impl ChainFixture {
    fn assemble(
        accounts: impl IntoIterator<Item = (Address, U256)>,
        deployed: impl IntoIterator<Item = AccountFixture>,
        block: FixtureBlock,
        sequencer_batch: Vec<u8>,
        blobs: Vec<(B256, Vec<u8>)>,
        delayed: BTreeMap<u64, Vec<u8>>,
        chain_config: Vec<u8>,
    ) -> Self {
        // `ArbosHarness` already defaults to ARBOS_VERSION_30.
        let mut harness = ArbosHarness::new()
            .with_chain_id(CHAIN_ID)
            .with_chain_config(chain_config)
            .initialize();

        // `ArbosHarness` builds its `State` with bundle updates on, so the
        // bootstrap writes sit in transitions until merged.
        let state = harness.state();
        state.merge_transitions(BundleRetention::PlainState);
        let bundle = state.take_bundle();

        let mut fixture_accounts = accounts_from_bundle(&bundle);
        let funded = block.prefunded().into_iter().chain(accounts);
        fixture_accounts.extend(funded.map(|(address, balance)| {
            // Nonce 0 with a balance is a funded EOA that has never sent a
            // transaction — and non-empty, so the trie holds it.
            let mut account = AccountFixture::with_storage(address, []);
            account.nonce = 0;
            account.balance = balance;
            account
        }));
        fixture_accounts.extend(deployed);

        let state = StateFixture::build(fixture_accounts);

        let mut preimages = Preimages::default();
        state.record_all(&mut preimages);
        for (hash, blob) in blobs {
            record_preimage(&mut preimages, PreimageType::EthVersionedHash, hash, blob);
        }

        let parent = Header {
            number: PARENT_NUMBER,
            parent_hash: B256::repeat_byte(0x99),
            nonce: B64::from(PARENT_DELAYED_MESSAGES_READ.to_be_bytes()),
            gas_limit: PARENT_GAS_LIMIT,
            timestamp: PARENT_TIMESTAMP,
            state_root: state.state_root(),
            mix_hash: compute_arbos_mixhash(
                PARENT_SEND_COUNT,
                PARENT_L1_BLOCK,
                ARBOS_VERSION_30,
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
            block,
            sequencer_batch,
            delayed,
        }
    }

    /// The fixture as the `wavmio` host serves it.
    pub fn oracle(&self) -> FixtureOracle {
        FixtureOracle {
            preimages: self.preimages.clone(),
            last_block_hash: self.parent_hash,
            batches: vec![self.sequencer_batch.clone()],
            delayed: self.delayed.clone(),
            inbox_position: BATCH_POSITION,
            position_within_message: 0,
            send_root: None,
            preimage_requests: Arc::default(),
        }
    }
}

#[derive(Debug)]
pub struct ChainFixtureBuilder {
    block: FixtureBlock,
    sequencer_batch: Vec<u8>,
    blobs: Vec<(B256, Vec<u8>)>,
    delayed: BTreeMap<u64, Vec<u8>>,
    accounts: Vec<(Address, U256)>,
    deployed: Vec<AccountFixture>,
    chain_config: Vec<u8>,
}

impl ChainFixtureBuilder {
    /// Bootstraps ArbOS, funds the block's sender, and files the lot. The block
    /// is one signed transfer, carried in a sequencer batch.
    pub fn transfer() -> Self {
        Self::transfer_with_nonce(0)
    }

    pub fn rejected_transfer() -> Self {
        Self::transfer_with_nonce(REJECTED_TRANSFER_NONCE)
    }

    fn transfer_with_nonce(nonce: u64) -> Self {
        let transfer = signed_transfer(
            CHAIN_ID,
            nonce,
            RECIPIENT,
            TRANSFER_VALUE,
            TRANSFER_GAS_PRICE,
        );
        let sequencer_batch = l2_message_batch(&transfer.message.l2_msg);
        Self {
            block: FixtureBlock::Transfer(transfer),
            sequencer_batch,
            blobs: Vec::new(),
            delayed: BTreeMap::new(),
            accounts: Vec::new(),
            deployed: Vec::new(),
            chain_config: Vec::new(),
        }
    }

    /// The same chain, but the block is one ETH deposit.
    ///
    /// A deposit never rides in a sequencer batch: the bridge files it on the
    /// delayed inbox, and a batch that leaves a higher `after_delayed_messages`
    /// behind is what makes the multiplexer read it.
    pub fn deposit() -> Self {
        let deposit = eth_deposit(
            DEPOSIT_FROM,
            DEPOSIT_RECIPIENT,
            DEPOSIT_VALUE,
            DEPOSIT_REQUEST_ID,
        );
        let delayed_message = deposit.message.serialize();
        Self::from_delayed(FixtureBlock::Deposit(deposit), delayed_message)
    }

    /// The same chain, but the block is one batch posting report.
    pub fn batch_posting_report() -> Self {
        let sequencer_batch = delayed_message_batch(PARENT_DELAYED_MESSAGES_READ + 1);
        let report = batch_posting_report(
            BATCH_POSTER_ADDRESS,
            BATCH_POSITION,
            &sequencer_batch,
            PARENT_TIMESTAMP,
            PARENT_L1_BASE_FEE,
        );
        let delayed_message = report.message.serialize();
        Self::from_delayed_in_batch(
            FixtureBlock::Report(report),
            delayed_message,
            sequencer_batch,
        )
    }

    /// The same chain, but the block is one submit-retryable.
    ///
    /// The ticket buys no gas, so the block holds the submit alone.
    pub fn retryable() -> Self {
        Self::retryable_buying_gas(0, U256::ZERO)
    }

    /// The same chain, but the ticket pays for its own redeem, so the block holds
    /// the retry behind the submit that scheduled it.
    pub fn retryable_auto_redeem() -> Self {
        Self::retryable_buying_gas(RETRYABLE_AUTO_REDEEM_GAS, RETRYABLE_AUTO_REDEEM_FEE_CAP)
    }

    fn retryable_buying_gas(gas_limit: u64, max_fee_per_gas: U256) -> Self {
        let retryable = submit_retryable(RetryableTicket {
            from: RETRYABLE_FROM,
            retry_to: RETRYABLE_TO,
            beneficiary: RETRYABLE_BENEFICIARY,
            call_value: RETRYABLE_CALL_VALUE,
            deposit: RETRYABLE_DEPOSIT,
            max_submission_fee: RETRYABLE_MAX_SUBMISSION_FEE,
            gas_limit,
            max_fee_per_gas,
            request_id: RETRYABLE_REQUEST_ID,
            l1_base_fee: PARENT_L1_BASE_FEE,
            calldata: [&[0x2e, 0x56, 0x7b, 0x36][..], &[0x11; 32][..]].concat(),
        });
        let delayed_message = retryable.message.serialize();
        Self::from_delayed(
            FixtureBlock::Retryable(Box::new(retryable)),
            delayed_message,
        )
    }

    /// A chain whose one block arrives on the delayed inbox, behind a batch that
    /// reads exactly one delayed message.
    fn from_delayed(block: FixtureBlock, delayed_message: Vec<u8>) -> Self {
        let sequencer_batch = delayed_message_batch(PARENT_DELAYED_MESSAGES_READ + 1);
        Self::from_delayed_in_batch(block, delayed_message, sequencer_batch)
    }

    /// As [`Self::from_delayed`], for a caller that had to build the batch itself.
    fn from_delayed_in_batch(
        block: FixtureBlock,
        delayed_message: Vec<u8>,
        sequencer_batch: Vec<u8>,
    ) -> Self {
        Self {
            block,
            sequencer_batch,
            blobs: Vec::new(),
            delayed: BTreeMap::from([(PARENT_DELAYED_MESSAGES_READ, delayed_message)]),
            accounts: Vec::new(),
            deployed: Vec::new(),
            chain_config: Vec::new(),
        }
    }

    /// The same chain, with each `(address, wasm, storage)` deployed as Stylus
    /// code, and a block that runs `txs` in order.
    pub fn stylus(
        programs: impl IntoIterator<Item = (Address, Vec<u8>, Vec<(B256, U256)>)>,
        txs: &[StylusTx],
    ) -> Self {
        let (senders, calls): (Vec<_>, Vec<_>) =
            (0..).zip(txs).map(|(nonce, tx)| tx.signed(nonce)).unzip();
        let sender = *senders
            .first()
            .expect("a Stylus block needs at least one tx");
        let sequencer_batch = l2_message_batch(&l2_batch(&calls));
        let deployed = programs
            .into_iter()
            .map(|(address, wasm, storage)| {
                let code = compress_classic_program_code(&wasm).expect("compress the program");
                AccountFixture::with_storage(address, storage).with_code(code.into())
            })
            .collect();
        Self {
            block: FixtureBlock::Stylus { sender },
            sequencer_batch,
            blobs: Vec::new(),
            delayed: BTreeMap::new(),
            accounts: Vec::new(),
            deployed,
            chain_config: Vec::new(),
        }
    }

    /// Funds `accounts` alongside the block's sender.
    pub fn accounts(mut self, accounts: impl IntoIterator<Item = (Address, U256)>) -> Self {
        self.accounts.extend(accounts);
        self
    }

    pub fn chain_config(mut self, chain_config: Vec<u8>) -> Self {
        self.chain_config = chain_config;
        self
    }

    pub fn posted_as_blobs(mut self) -> Self {
        let payload = self.sequencer_batch.split_off(40);
        self.sequencer_batch.push(BLOB_HASHES_HEADER_BYTE);
        for blob in encode_blobs(&payload) {
            let mut hash = keccak256(&blob);
            hash[0] = VERSIONED_HASH_VERSION_KZG;
            self.sequencer_batch.extend_from_slice(hash.as_slice());
            self.blobs.push((hash, blob));
        }
        // A posting report hashes the batch as posted, so it must describe
        // the blob-form batch.
        if let FixtureBlock::Report(_) = self.block {
            let report = batch_posting_report(
                BATCH_POSTER_ADDRESS,
                BATCH_POSITION,
                &self.sequencer_batch,
                PARENT_TIMESTAMP,
                PARENT_L1_BASE_FEE,
            );
            self.delayed
                .insert(PARENT_DELAYED_MESSAGES_READ, report.message.serialize());
            self.block = FixtureBlock::Report(report);
        }
        self
    }

    pub fn build(self) -> ChainFixture {
        ChainFixture::assemble(
            self.accounts,
            self.deployed,
            self.block,
            self.sequencer_batch,
            self.blobs,
            self.delayed,
            self.chain_config,
        )
    }
}

/// A [`ChainFixture`] behind the oracle trait the replay guest reads through.
#[derive(Debug, Clone)]
pub struct FixtureOracle {
    preimages: Preimages,
    last_block_hash: B256,
    batches: Vec<Vec<u8>>,
    delayed: BTreeMap<u64, Vec<u8>>,
    inbox_position: u64,
    position_within_message: u64,
    send_root: Option<B256>,
    preimage_requests: Arc<Mutex<Vec<(PreimageType, B256)>>>,
}

impl FixtureOracle {
    pub fn send_root(&self) -> Option<B256> {
        self.send_root
    }

    pub fn preimage_requests(&self) -> Vec<(PreimageType, B256)> {
        self.preimage_requests.lock().unwrap().clone()
    }
}

impl WavmioOracle for FixtureOracle {
    fn last_block_hash(&self) -> B256 {
        self.last_block_hash
    }

    fn set_last_block_hash(&mut self, hash: B256) {
        self.last_block_hash = hash;
    }

    fn set_send_root(&mut self, root: B256) {
        self.send_root = Some(root);
    }

    fn target_parent_chain_block_hash(&self) -> B256 {
        unimplemented!("the fixture serves a classic replay, not a MEL one")
    }

    fn mel_config_address(&self) -> Address {
        unimplemented!("the fixture serves a classic replay, not a MEL one")
    }

    fn inbox_position(&self) -> u64 {
        self.inbox_position
    }

    fn set_inbox_position(&mut self, pos: u64) {
        self.inbox_position = pos;
    }

    fn position_within_message(&self) -> u64 {
        self.position_within_message
    }

    fn set_position_within_message(&mut self, pos: u64) {
        self.position_within_message = pos;
    }

    fn read_inbox_message(&self, msg_num: u64) -> Vec<u8> {
        self.batches
            .get(msg_num as usize)
            .unwrap_or_else(|| panic!("no sequencer message {msg_num} in the fixture"))
            .clone()
    }

    fn read_delayed_inbox_message(&self, seq_num: u64) -> Vec<u8> {
        self.delayed
            .get(&seq_num)
            .unwrap_or_else(|| panic!("no delayed message filed at {seq_num} in the fixture"))
            .clone()
    }

    fn resolve_typed_preimage(&self, ty: PreimageType, hash: B256) -> Vec<u8> {
        self.preimage_requests.lock().unwrap().push((ty, hash));
        self.preimages
            .get(&ty)
            .and_then(|bucket| bucket.get(&hash))
            .unwrap_or_else(|| panic!("no {ty:?} preimage filed under {hash}"))
            .clone()
    }

    fn validate_certificate(&self, _ty: PreimageType, _hash: B256) -> bool {
        unimplemented!("the fixture posts no DA certificates")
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
        ChainFixtureBuilder::transfer()
            .accounts([(FUNDED, U256::from(FUNDING))])
            .build()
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
            ARBOS_VERSION_30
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

    #[test]
    fn the_transfers_sender_is_the_account_that_holds_the_balance() {
        let chain = fixture();
        let mut db = BlockStateDb::open(chain.preimages.clone(), chain.parent_hash).unwrap();

        let sender = db
            .basic(chain.block.transfer().sender)
            .unwrap()
            .expect("the transfer's sender must be in the trie");
        assert_eq!(sender.balance, SENDER_BALANCE);
        assert_eq!(sender.nonce, 0, "the transfer is signed with nonce 0");
        assert!(
            sender.balance > TRANSFER_VALUE,
            "the sender must be able to afford the transfer it signed"
        );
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

        assert_eq!(arbos.arbos_version(), ARBOS_VERSION_30);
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
