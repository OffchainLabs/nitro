// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloc::sync::Arc;
use core::{convert::Infallible, fmt::Debug, sync::atomic::AtomicUsize};

use alloy_consensus::{BlockHeader, Header};
use alloy_eips::Decodable2718;
use alloy_evm::eth::{EthBlockExecutionCtx, spec::EthExecutorSpec};
use alloy_primitives::{Address, B256, Bytes, U256};
use alloy_rpc_types_engine::ExecutionData;
use arb_chainspec::ArbitrumChainSpec;
use arb_context::{ArbPrecompileCtx, BlockCtx, TxCtx};
use arb_primitives::ArbPrimitives;
use arbos::header::{extract_arbos_version_from_mix_hash, extract_l1_block_number_from_mix_hash};
use parking_lot::Mutex;
use reth_chainspec::{EthChainSpec, Hardforks};
use reth_evm::{
    BlockExecutorForEvm, ConfigureEngineEvm, ConfigureEvm, Database, EvmEnv, EvmEnvFor, EvmFor,
    ExecutableTxIterator, ExecutionCtxFor, InspectorFor, NextBlockEnvAttributes,
};
use reth_primitives_traits::{SealedBlock, SealedHeader, SignedTransaction, TxTy};
use reth_storage_errors::any::AnyError;
use revm::{
    context::{BlockEnv, CfgEnv},
    primitives::hardfork::SpecId,
};

use crate::{
    assembler::ArbBlockAssembler, boxed_executor::ArbBoxedExecutor, build::ArbBlockExecutorFactory,
    context::ArbBlockExecutionCtx, evm::ArbEvmFactory, receipt::ArbReceiptBuilder,
};

/// Arbitrum EVM configuration.
///
/// Wraps the Ethereum EVM config and overrides environment construction
/// to use ArbOS versioning from the mix_hash field.
#[derive(Debug, Clone)]
pub struct ArbEvmConfig<ChainSpec = reth_chainspec::ChainSpec> {
    pub executor_factory: ArbBlockExecutorFactory<ArbReceiptBuilder, Arc<ChainSpec>, ArbEvmFactory>,
    pub block_assembler: ArbBlockAssembler<ChainSpec>,
    chain_spec: Arc<ChainSpec>,
    code_size_limit: usize,
    init_code_size_limit: usize,
}

impl<ChainSpec> ArbEvmConfig<ChainSpec>
where
    ChainSpec: EthChainSpec + ArbitrumChainSpec + 'static,
{
    /// Creates a new Arbitrum EVM configuration with the given chain spec.
    pub fn new(chain_spec: Arc<ChainSpec>) -> Self {
        Self::with_allow_debug_precompiles(chain_spec, false)
    }

    /// Creates a configuration that opts into ArbDebug/ArbosTest precompiles.
    pub fn with_allow_debug_precompiles(chain_spec: Arc<ChainSpec>, allow_debug: bool) -> Self {
        Self::build(chain_spec, allow_debug, ArbEvmFactory::new())
    }

    /// Configuration for offline parallel block execution; cloned workers get
    /// an isolated per-block context, unlike the live node/RPC path.
    pub fn for_offline_execution(chain_spec: Arc<ChainSpec>, allow_debug: bool) -> Self {
        Self::build(chain_spec, allow_debug, ArbEvmFactory::isolated())
    }

    fn build(chain_spec: Arc<ChainSpec>, allow_debug: bool, evm_factory: ArbEvmFactory) -> Self {
        Self {
            code_size_limit: chain_spec.code_size_limit(),
            init_code_size_limit: chain_spec.init_code_size_limit(),
            executor_factory: ArbBlockExecutorFactory::new(
                ArbReceiptBuilder,
                chain_spec.clone(),
                evm_factory,
            )
            .with_allow_debug_precompiles(allow_debug),
            block_assembler: ArbBlockAssembler::new(chain_spec.clone()),
            chain_spec,
        }
    }

    /// Returns a reference to the chain spec.
    pub fn chain_spec(&self) -> &Arc<ChainSpec> {
        &self.chain_spec
    }
}

impl<ChainSpec> ConfigureEvm for ArbEvmConfig<ChainSpec>
where
    ChainSpec:
        EthExecutorSpec + EthChainSpec<Header = Header> + ArbitrumChainSpec + Hardforks + 'static,
{
    type Primitives = ArbPrimitives;
    type Error = Infallible;
    type NextBlockEnvCtx = NextBlockEnvAttributes;
    type BlockExecutorFactory =
        ArbBlockExecutorFactory<ArbReceiptBuilder, Arc<ChainSpec>, ArbEvmFactory>;
    type BlockAssembler = ArbBlockAssembler<ChainSpec>;

    fn block_executor_factory(&self) -> &Self::BlockExecutorFactory {
        &self.executor_factory
    }

    fn block_assembler(&self) -> &Self::BlockAssembler {
        &self.block_assembler
    }

    fn create_executor<'a, DB, I>(
        &'a self,
        evm: EvmFor<Self, &'a mut revm::database::State<DB>, I>,
        ctx: ExecutionCtxFor<'a, Self>,
    ) -> BlockExecutorForEvm<'a, Self, DB, I>
    where
        DB: Database,
        I: InspectorFor<Self, &'a mut revm::database::State<DB>> + 'a,
    {
        ArbBoxedExecutor::new(self.executor_factory.create_arb_executor(
            evm,
            ctx,
            self.chain_spec.chain().id(),
        ))
    }

    fn evm_env(&self, header: &Header) -> Result<EvmEnv<SpecId>, Self::Error> {
        let chain_id = self.chain_spec.chain().id();
        let mix_hash = header.mix_hash().unwrap_or_default();
        let arbos_version = extract_arbos_version_from_mix_hash(mix_hash);
        let spec = self.chain_spec.spec_id_by_arbos_version(arbos_version);

        // Arbitrum overrides NUMBER to return the L1 block number, not L2.
        let l1_block_number = extract_l1_block_number_from_mix_hash(mix_hash);

        stage_rpc_block_ctx(
            self.executor_factory.arb_evm_factory(),
            arbos_version,
            header.timestamp(),
            l1_block_number,
            header.number(),
            self.executor_factory.allow_debug_precompiles(),
            self.code_size_limit,
            header.base_fee_per_gas().unwrap_or_default(),
        );

        let cfg_env = arb_cfg_env(
            chain_id,
            spec,
            arbos_version,
            self.code_size_limit,
            self.init_code_size_limit,
        );
        // Arbitrum sets PREVRANDAO to BigToHash(difficulty), which is 0x...0001.
        let prevrandao = B256::from(U256::from(1));
        let block_env = BlockEnv {
            number: U256::from(l1_block_number),
            beneficiary: header.beneficiary(),
            timestamp: U256::from(header.timestamp()),
            difficulty: header.difficulty(),
            prevrandao: Some(prevrandao),
            gas_limit: header.gas_limit(),
            basefee: header.base_fee_per_gas().unwrap_or_default(),
            slot_num: 0,
            blob_excess_gas_and_price: if spec.is_enabled_in(SpecId::CANCUN) {
                Some(revm::context_interface::block::BlobExcessGasAndPrice {
                    excess_blob_gas: 0,
                    blob_gasprice: 0,
                })
            } else {
                None
            },
        };

        Ok(EvmEnv { cfg_env, block_env })
    }

    fn next_evm_env(
        &self,
        parent: &Header,
        attributes: &NextBlockEnvAttributes,
    ) -> Result<EvmEnv<SpecId>, Self::Error> {
        let chain_id = self.chain_spec.chain().id();
        let arbos_version = extract_arbos_version_from_mix_hash(attributes.prev_randao);
        let spec = self.chain_spec.spec_id_by_arbos_version(arbos_version);

        let l1_block_number_initial = extract_l1_block_number_from_mix_hash(attributes.prev_randao);
        stage_rpc_block_ctx(
            self.executor_factory.arb_evm_factory(),
            arbos_version,
            attributes.timestamp,
            l1_block_number_initial,
            parent.number().saturating_add(1),
            self.executor_factory.allow_debug_precompiles(),
            self.code_size_limit,
            parent.base_fee_per_gas().unwrap_or_default(),
        );

        let cfg_env = arb_cfg_env(
            chain_id,
            spec,
            arbos_version,
            self.code_size_limit,
            self.init_code_size_limit,
        );
        // Arbitrum sets PREVRANDAO to BigToHash(difficulty), which is 0x...0001.
        let prevrandao = B256::from(U256::from(1));
        let block_env = BlockEnv {
            number: U256::from(l1_block_number_initial),
            beneficiary: attributes.suggested_fee_recipient,
            timestamp: U256::from(attributes.timestamp),
            difficulty: U256::from(1),
            prevrandao: Some(prevrandao),
            gas_limit: attributes.gas_limit,
            basefee: parent.base_fee_per_gas().unwrap_or_default(),
            slot_num: 0,
            blob_excess_gas_and_price: if spec.is_enabled_in(SpecId::CANCUN) {
                Some(revm::context_interface::block::BlobExcessGasAndPrice {
                    excess_blob_gas: 0,
                    blob_gasprice: 0,
                })
            } else {
                None
            },
        };

        Ok(EvmEnv { cfg_env, block_env })
    }

    fn context_for_block<'a>(
        &self,
        block: &'a SealedBlock<alloy_consensus::Block<arb_primitives::ArbTransactionSigned>>,
    ) -> Result<EthBlockExecutionCtx<'a>, Self::Error> {
        // Encode delayed_messages_read (from header nonce) as bytes 32-39 of extra_data,
        // and L2 block number as bytes 40-47.
        let mut extra = block.header().extra_data.to_vec();
        extra.extend_from_slice(&block.header().nonce.0);
        extra.extend_from_slice(&block.header().number.to_be_bytes());
        Ok(EthBlockExecutionCtx {
            tx_count_hint: Some(block.transaction_count()),
            parent_hash: block.header().parent_hash,
            parent_beacon_block_root: block.header().parent_beacon_block_root,
            ommers: &[],
            withdrawals: None,
            slot_number: None,
            extra_data: extra.into(),
        })
    }

    fn context_for_next_block(
        &self,
        parent: &SealedHeader<Header>,
        attributes: NextBlockEnvAttributes,
    ) -> Result<EthBlockExecutionCtx<'_>, Self::Error> {
        Ok(EthBlockExecutionCtx {
            tx_count_hint: None,
            parent_hash: parent.hash(),
            parent_beacon_block_root: attributes.parent_beacon_block_root,
            ommers: &[],
            withdrawals: None,
            slot_number: None,
            extra_data: attributes.extra_data,
        })
    }
}

impl<ChainSpec> ConfigureEngineEvm<ExecutionData> for ArbEvmConfig<ChainSpec>
where
    ChainSpec:
        EthExecutorSpec + EthChainSpec<Header = Header> + ArbitrumChainSpec + Hardforks + 'static,
{
    fn evm_env_for_payload(&self, payload: &ExecutionData) -> Result<EvmEnvFor<Self>, Self::Error> {
        let prev_randao = payload.payload.as_v1().prev_randao;
        let arbos_version = extract_arbos_version_from_mix_hash(prev_randao);
        let spec = self.chain_spec.spec_id_by_arbos_version(arbos_version);

        // Arbitrum overrides NUMBER to return the L1 block number, not L2.
        let l1_block_number = extract_l1_block_number_from_mix_hash(prev_randao);
        stage_rpc_block_ctx(
            self.executor_factory.arb_evm_factory(),
            arbos_version,
            payload.payload.timestamp(),
            l1_block_number,
            payload.payload.block_number(),
            self.executor_factory.allow_debug_precompiles(),
            self.code_size_limit,
            payload.payload.saturated_base_fee_per_gas(),
        );

        let cfg_env = arb_cfg_env(
            self.chain_spec.chain().id(),
            spec,
            arbos_version,
            self.code_size_limit,
            self.init_code_size_limit,
        );

        // Arbitrum sets PREVRANDAO to BigToHash(difficulty), which is 0x...0001.
        let prevrandao = B256::from(U256::from(1));
        let block_env = BlockEnv {
            number: U256::from(l1_block_number),
            beneficiary: payload.payload.fee_recipient(),
            timestamp: U256::from(payload.payload.timestamp()),
            difficulty: U256::from(1),
            prevrandao: Some(prevrandao),
            gas_limit: payload.payload.gas_limit(),
            basefee: payload.payload.saturated_base_fee_per_gas(),
            slot_num: 0,
            blob_excess_gas_and_price: if spec.is_enabled_in(SpecId::CANCUN) {
                Some(revm::context_interface::block::BlobExcessGasAndPrice {
                    excess_blob_gas: 0,
                    blob_gasprice: 0,
                })
            } else {
                None
            },
        };

        Ok(EvmEnv { cfg_env, block_env })
    }

    fn context_for_payload<'a>(
        &self,
        payload: &'a ExecutionData,
    ) -> Result<ExecutionCtxFor<'a, Self>, Self::Error> {
        Ok(EthBlockExecutionCtx {
            tx_count_hint: Some(payload.payload.transactions().len()),
            parent_hash: payload.parent_hash(),
            parent_beacon_block_root: payload.sidecar.parent_beacon_block_root(),
            ommers: &[],
            withdrawals: None,
            slot_number: None,
            extra_data: payload.payload.as_v1().extra_data.clone(),
        })
    }

    fn tx_iterator_for_payload(
        &self,
        payload: &ExecutionData,
    ) -> Result<impl ExecutableTxIterator<Self>, Self::Error> {
        let txs = payload.payload.transactions().clone();
        let convert = |tx: Bytes| {
            let tx =
                TxTy::<Self::Primitives>::decode_2718_exact(tx.as_ref()).map_err(AnyError::new)?;
            let signer = tx.try_recover().map_err(AnyError::new)?;
            Ok::<_, AnyError>(tx.with_signer(signer))
        };
        Ok((txs, convert))
    }
}

impl<ChainSpec> ArbEvmConfig<ChainSpec>
where
    ChainSpec: EthChainSpec + 'static,
{
    /// Build an `ArbBlockExecutionCtx` from a sealed block header.
    pub fn arb_context_for_block(
        &self,
        header: &Header,
        parent_hash: B256,
    ) -> ArbBlockExecutionCtx {
        let mix_hash = header.mix_hash;
        ArbBlockExecutionCtx {
            parent_hash,
            parent_beacon_block_root: header.parent_beacon_block_root,
            extra_data: header.extra_data.to_vec(),
            delayed_messages_read: u64::from_be_bytes(header.nonce.0),
            l1_block_number: extract_l1_block_number_from_mix_hash(mix_hash),
            l2_block_number: header.number,
            chain_id: self.chain_spec.chain().id(),
            block_timestamp: header.timestamp,
            basefee: U256::from(header.base_fee_per_gas.unwrap_or_default()),
            time_passed: 0,
            l1_base_fee: U256::ZERO,
            arbos_version: extract_arbos_version_from_mix_hash(mix_hash),
            coinbase: header.beneficiary,
            // State-derived fields populated by block executor after state open.
            l1_price_per_unit: U256::ZERO,
            brotli_compression_level: 0,
            network_fee_account: Address::ZERO,
            infra_fee_account: Address::ZERO,
            min_base_fee: U256::ZERO,
        }
    }

    /// Build an `ArbBlockExecutionCtx` from next-block attributes.
    pub fn arb_context_for_next_block(
        &self,
        parent: &SealedHeader<Header>,
        prev_randao: &B256,
        extra_data: &[u8],
    ) -> ArbBlockExecutionCtx {
        let l1_block_number = extract_l1_block_number_from_mix_hash(*prev_randao);
        ArbBlockExecutionCtx {
            parent_hash: parent.hash(),
            parent_beacon_block_root: parent.parent_beacon_block_root(),
            extra_data: extra_data.to_vec(),
            delayed_messages_read: 0,
            l1_block_number,
            l2_block_number: parent.number().saturating_add(1),
            chain_id: self.chain_spec.chain().id(),
            block_timestamp: parent.timestamp(),
            basefee: U256::from(parent.base_fee_per_gas().unwrap_or_default()),
            time_passed: 0,
            l1_base_fee: U256::ZERO,
            arbos_version: 0,
            coinbase: Address::ZERO,
            l1_price_per_unit: U256::ZERO,
            brotli_compression_level: 0,
            network_fee_account: Address::ZERO,
            infra_fee_account: Address::ZERO,
            min_base_fee: U256::ZERO,
        }
    }
}

/// Stage a per-block context on the EVM factory so that `create_evm`
/// installs it on the EVM-execution thread. This is required because
/// reth's RPC dispatcher (`spawn_blocking`) runs `evm_env` and
/// `create_evm` on different threads, so a thread-local install on the
/// `evm_env` thread would not survive.
fn stage_rpc_block_ctx(
    factory: &ArbEvmFactory,
    arbos_version: u64,
    block_timestamp: u64,
    l1_block_number: u64,
    l2_block_number: u64,
    allow_debug: bool,
    code_size_limit: usize,
    header_base_fee: u64,
) {
    let block_ctx = BlockCtx::new_with_caches(
        arbos_version,
        block_timestamp,
        l1_block_number,
        l2_block_number,
        allow_debug,
        code_size_limit,
        factory.chain_caches().clone(),
    )
    .with_header_base_fee(header_base_fee);
    let ctx = Arc::new(ArbPrecompileCtx {
        block: Arc::new(block_ctx),
        tx: Arc::new(Mutex::new(TxCtx::default())),
        caller_stack: Arc::new(Mutex::new(Vec::new())),
        evm_depth: Arc::new(AtomicUsize::new(0)),
        stylus_frame_depth: Arc::new(AtomicUsize::new(0)),
    });
    factory.stage_ctx(ctx);
}

/// Build a `CfgEnv` with Arbitrum-specific overrides.
///
/// Disables EIP-3541 (0xEF rejection) for Stylus-era blocks so that
/// Stylus WASM programs can be deployed. Disables the priority fee
/// ordering check (Arbitrum tips are always dropped). Disables EIP-7623
/// increased calldata cost (irrelevant on L2 without blobs).
fn arb_cfg_env(
    chain_id: u64,
    spec: SpecId,
    arbos_version: u64,
    code_size_limit: usize,
    init_code_size_limit: usize,
) -> CfgEnv {
    let mut cfg = CfgEnv::new()
        .with_chain_id(chain_id)
        .with_spec_and_mainnet_gas_params(spec);
    cfg.limit_contract_code_size = Some(code_size_limit);
    cfg.limit_contract_initcode_size = Some(init_code_size_limit);
    // Arbitrum drops tips — max_priority_fee can exceed max_fee.
    cfg.disable_priority_fee_check = true;
    // EIP-7623 increases calldata cost for blob-less chains; irrelevant on L2.
    cfg.disable_eip7623 = true;
    // EIP-3607 rejects txs from senders with deployed code. Arbitrum L1-to-L2
    // tx types (ContractTx, RetryTx) may have L1 contract alias senders with
    // code on L2. skipTransactionChecks() skips this for those types.
    cfg.disable_eip3607 = true;
    // Stylus programs start with 0xEF; allow deployment once Stylus is live.
    // Non-Stylus 0xEF prefixes are re-rejected in ArbEvm::frame_return_result.
    if arbos_version >= arb_chainspec::arbos_version::ARBOS_VERSION_STYLUS {
        cfg.disable_eip3541 = true;
    }
    // Disable revm's nonce and balance validation globally. Arbitrum's internal,
    // deposit, and retryable tx types need to bypass these checks (special
    // balance/nonce semantics). We manually validate balance for user txs in
    // execute_transaction_without_commit. disable_nonce_check only disables
    // validation, not increment — the nonce is still incremented after execution.
    cfg.disable_balance_check = true;
    cfg.disable_nonce_check = true;
    // Disable base fee validation for Arbitrum tx types (RetryTx, etc.)
    // whose gas_fee_cap may not follow standard EIP-1559 rules.
    // Also needed for debug_traceTransaction to replay these tx types.
    cfg.disable_base_fee = true;
    // Disable EIP-7825 per-tx gas cap. Arbitrum uses ArbOS-controlled
    // PerTxGasLimit instead, applied during the gas-charging hook.
    cfg.tx_gas_limit_cap = Some(u64::MAX);
    cfg
}

#[cfg(test)]
mod tests {
    use alloy_consensus::{
        EthereumTxEnvelope, SignableTransaction, TxLegacy,
        crypto::secp256k1::sign_message,
        transaction::{Recovered, SignerRecoverable},
    };
    use alloy_evm::{
        EvmFactory,
        block::{BlockExecutor, BlockExecutorFactory},
    };
    use alloy_genesis::Genesis;
    use alloy_primitives::{KECCAK256_EMPTY, TxKind};
    use arb_primitives::ArbTransactionSigned;
    use arb_test_utils::ArbosHarness;
    use arbos::header::{compute_arbos_mixhash, monotonic_l1_block_number};
    use reth_chainspec::ChainSpec;
    use revm::{
        database::{PlainAccount, states::account_status::AccountStatus},
        state::AccountInfo,
    };
    use serde_json::json;

    use super::*;
    use crate::TryCommitTransaction;

    const CHAIN_ID: u64 = 421614;
    const ARBOS_VERSION: u64 = 30;
    const RUNTIME_SIZE: usize = 30_000;
    const PUSH2: u8 = 0x61;
    const PUSH0: u8 = 0x5f;
    const RETURN: u8 = 0xf3;

    fn chain_spec(max_code_size: u64) -> ChainSpec {
        let mut genesis = Genesis::default();
        genesis.config.chain_id = CHAIN_ID;
        genesis.config.extra_fields.insert(
            "arbitrum".to_string(),
            json!({
                "EnableArbOS": true,
                "InitialArbOSVersion": ARBOS_VERSION,
                "InitialChainOwner": Address::ZERO,
                "MaxCodeSize": max_code_size,
            }),
        );
        ChainSpec::from(genesis)
    }

    fn deployed_code_size(max_code_size: u64) -> Option<usize> {
        let mut harness = ArbosHarness::new()
            .with_arbos_version(ARBOS_VERSION)
            .with_chain_id(CHAIN_ID)
            .initialize();

        let mut initcode = vec![PUSH2];
        initcode.extend_from_slice(&(RUNTIME_SIZE as u16).to_be_bytes());
        initcode.extend_from_slice(&[PUSH0, RETURN]);
        let transaction = TxLegacy {
            chain_id: Some(CHAIN_ID),
            nonce: 0,
            gas_price: 1_000_000_000,
            gas_limit: 10_000_000,
            to: TxKind::Create,
            value: U256::ZERO,
            input: initcode.into(),
        };
        let signature = sign_message(B256::repeat_byte(0x11), transaction.signature_hash())
            .expect("sign transaction");
        let transaction = ArbTransactionSigned::from_envelope(EthereumTxEnvelope::Legacy(
            transaction.into_signed(signature),
        ));
        let sender = transaction.recover_signer().expect("recover sender");

        let state = harness.state();
        state.load_cache_account(sender).expect("load sender");
        let cached = state
            .cache
            .accounts
            .get_mut(&sender)
            .expect("cached sender");
        cached.account = Some(PlainAccount {
            info: AccountInfo {
                balance: U256::from(10u64).pow(U256::from(19u64)),
                nonce: 0,
                code_hash: KECCAK256_EMPTY,
                code: None,
                account_id: None,
            },
            storage: Default::default(),
        });
        cached.status = AccountStatus::InMemoryChange;

        let config = ArbEvmConfig::new(Arc::new(chain_spec(max_code_size)));
        let mut mix_hash = [0u8; 32];
        mix_hash[16..24].copy_from_slice(&ARBOS_VERSION.to_be_bytes());
        let environment = config
            .evm_env(&Header {
                mix_hash: B256::from(mix_hash),
                timestamp: 1_700_000_000,
                base_fee_per_gas: Some(100_000_000),
                gas_limit: 30_000_000,
                number: 1,
                ..Default::default()
            })
            .expect("evm environment");
        let evm = config
            .block_executor_factory()
            .evm_factory()
            .create_evm(harness.state(), environment);
        let mut executor = config.block_executor_factory().create_arb_executor(
            evm,
            EthBlockExecutionCtx {
                tx_count_hint: Some(1),
                parent_hash: B256::ZERO,
                parent_beacon_block_root: None,
                ommers: &[],
                withdrawals: None,
                extra_data: vec![0u8; 32].into(),
                slot_number: None,
            },
            CHAIN_ID,
        );
        executor
            .apply_pre_execution_changes()
            .expect("pre-execution changes");
        let output = executor
            .execute_transaction_without_commit(Recovered::new_unchecked(transaction, sender))
            .expect("execute transaction");
        executor
            .try_commit_transaction(output)
            .expect("commit transaction");
        executor.finish().expect("finish block");

        harness
            .state()
            .cache
            .accounts
            .get(&sender.create(0))
            .and_then(|cached| cached.account.as_ref())
            .and_then(|account| account.info.code.as_ref())
            .map(|code| code.original_byte_slice().len())
    }

    #[test]
    fn evm_uses_the_chain_config_contract_size_limits() {
        let config = ArbEvmConfig::new(Arc::new(chain_spec(98_304)));
        assert_eq!(config.code_size_limit, 98_304);
        assert_eq!(config.init_code_size_limit, 196_608);
    }

    #[test]
    fn raised_max_code_size_allows_a_larger_deploy() {
        assert_eq!(deployed_code_size(98_304), Some(RUNTIME_SIZE));
    }

    #[test]
    fn default_max_code_size_rejects_a_larger_deploy() {
        assert!(matches!(deployed_code_size(0), None | Some(0)));
    }

    #[test]
    fn l1_block_number_clamps_to_parent() {
        let parent = compute_arbos_mixhash(0, 10_538_022, 51, false);
        // A lower sequencer-reported value is clamped up to the parent's.
        assert_eq!(monotonic_l1_block_number(10_537_967, parent), 10_538_022);
        // A higher value advances normally.
        assert_eq!(monotonic_l1_block_number(10_538_099, parent), 10_538_099);
        // Equal stays put.
        assert_eq!(monotonic_l1_block_number(10_538_022, parent), 10_538_022);
    }
}
