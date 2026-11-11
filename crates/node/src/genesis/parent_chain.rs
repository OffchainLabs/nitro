// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::sync::Arc;

use ::arbos::types::{L1_MESSAGE_TYPE_INITIALIZE, ParsedInitMessage, parse_init_message};
use alloy_consensus::Transaction as _;
use alloy_eips::BlockNumberOrTag;
use alloy_genesis::Genesis;
use alloy_primitives::{Address, B256, keccak256};
use alloy_provider::{Provider, RootProvider};
use alloy_rpc_types_eth::{Filter, Log};
use alloy_sol_types::{SolCall, SolEvent, sol};
use arb_parent_chain_client::{ParentChainReader, RpcParentChainReader};
use eyre::{WrapErr, ensure, eyre};

use super::{ArbOSInit, chain_spec_from_init_message};
use crate::chainspec::{ArbChainSpec, ParentChainGenesis};

sol! {
    #[derive(Debug)]
    event MessageDelivered(
        uint256 indexed messageIndex,
        bytes32 indexed beforeInboxAcc,
        address inbox,
        uint8 kind,
        address sender,
        bytes32 messageDataHash,
        uint256 baseFeeL1,
        uint64 timestamp
    );

    #[derive(Debug)]
    event InboxMessageDelivered(uint256 indexed messageNum, bytes data);

    #[derive(Debug)]
    event InboxMessageDeliveredFromOrigin(uint256 indexed messageNum);

    function sendL2MessageFromOrigin(bytes messageData) external returns (uint256);
}

pub(super) async fn resolve_chain_spec_from_parent_chain_initialize_message(
    chain_spec: &ArbChainSpec,
    parent_chain_url: Option<&str>,
) -> eyre::Result<Arc<ArbChainSpec>> {
    let parent_chain_url_display = parent_chain_url.unwrap_or("<missing>");
    let source = chain_spec
        .parent_chain_genesis()
        .expect("only pending chain specs reach parent-chain resolution");
    ensure!(
        !source.has_genesis_state,
        "chain-info declares pre-existing genesis state, which cannot be reconstructed from the parent chain; use the existing database or a snapshot"
    );
    chain_spec_from_init_message(
        chain_spec.chain_config().clone(),
        Genesis::default(),
        read_init_message_for_chain_spec(chain_spec, parent_chain_url).await?,
        ArbOSInit::default(),
    )
    .wrap_err_with(|| {
        format!("construct genesis from parent-chain initialization at {parent_chain_url_display}")
    })
}

pub(super) async fn read_init_message_for_chain_spec(
    chain_spec: &ArbChainSpec,
    parent_chain_url: Option<&str>,
) -> eyre::Result<ParsedInitMessage> {
    let source = chain_spec
        .parent_chain_genesis()
        .ok_or_else(|| eyre!("classic import requires chain-info"))?;
    ensure!(
        source.parent_chain_id != 0,
        "chain-info parent-chain-id is missing or zero"
    );
    ensure!(
        source.bridge != Address::ZERO,
        "chain-info rollup.bridge is missing"
    );
    ensure!(
        source.deployed_at != 0,
        "chain-info rollup.deployed-at is missing"
    );
    let parent_chain_url = parent_chain_url.ok_or_else(|| {
        eyre!("--parent-chain-url is required to read the initialization message")
    })?;
    let provider = RootProvider::connect(parent_chain_url)
        .await
        .map_err(|err| eyre!("connect to parent chain at {parent_chain_url}: {err}"))?;
    let parent_chain_id = provider
        .get_chain_id()
        .await
        .map_err(|err| eyre!("read parent chain id from {parent_chain_url}: {err}"))?;
    ensure!(
        parent_chain_id == source.parent_chain_id,
        "parent-chain RPC chain id {parent_chain_id} does not match chain-info parent-chain-id {}",
        source.parent_chain_id
    );

    read_parent_chain_init_message(&RpcParentChainReader::from(provider), source)
        .await
        .wrap_err_with(|| {
            format!("read initialization message from parent chain at {parent_chain_url}")
        })
}

pub(super) async fn read_parent_chain_init_message<P: ParentChainReader>(
    reader: &P,
    source: &ParentChainGenesis,
) -> eyre::Result<ParsedInitMessage> {
    let deployment_block_number = source.deployed_at;
    let deployment_header = reader
        .header_by_number(BlockNumberOrTag::Number(deployment_block_number))
        .await
        .map_err(|err| {
            eyre!("read parent-chain deployment block {deployment_block_number}: {err}")
        })?
        .ok_or_else(|| eyre!("parent chain has no deployment block {deployment_block_number}"))?;
    let computed_block_hash = deployment_header.inner.hash_slow();
    ensure!(
        deployment_header.hash == computed_block_hash,
        "parent-chain deployment header hash {} does not match its computed hash {computed_block_hash}",
        deployment_header.hash
    );
    let deployment_block_hash = deployment_header.hash;
    let bridge_delivery_logs = reader
        .filter_logs(
            &Filter::new()
                .at_block_hash(deployment_block_hash)
                .address(source.bridge)
                .event_signature(MessageDelivered::SIGNATURE_HASH),
        )
        .await
        .map_err(|err| {
            eyre!("read MessageDelivered logs from parent-chain block {deployment_block_number}: {err}")
        })?;
    ensure_logs_match_block(&bridge_delivery_logs, deployment_block_hash)?;

    let delivery_events = bridge_delivery_logs
        .iter()
        .map(|log| {
            MessageDelivered::decode_log(&log.inner)
                .map(|decoded| decoded.data)
                .map_err(|err| eyre!("decode MessageDelivered log: {err}"))
        })
        .collect::<eyre::Result<Vec<_>>>()?;
    let init_message_event = delivery_events
        .into_iter()
        .filter(|event| event.kind == L1_MESSAGE_TYPE_INITIALIZE)
        .min_by_key(|event| event.messageIndex)
        .ok_or_else(|| {
            eyre!(
                "parent-chain deployment block {deployment_block_number} has no Initialize message"
            )
        })?;

    let init_message_id = B256::from(init_message_event.messageIndex.to_be_bytes::<32>());
    let inbox_data_logs = reader
        .filter_logs(
            &Filter::new()
                .at_block_hash(deployment_block_hash)
                .address(init_message_event.inbox)
                .event_signature(vec![
                    InboxMessageDelivered::SIGNATURE_HASH,
                    InboxMessageDeliveredFromOrigin::SIGNATURE_HASH,
                ])
                .topic1(init_message_id),
        )
        .await
        .map_err(|err| {
            eyre!(
                "read inbox delivery logs from parent-chain block {deployment_block_number}: {err}"
            )
        })?;
    ensure_logs_match_block(&inbox_data_logs, deployment_block_hash)?;

    let init_data_log = inbox_data_logs
        .iter()
        .find(|log| {
            log.inner.address == init_message_event.inbox && log.topics().get(1) == Some(&init_message_id)
        })
        .ok_or_else(|| {
            eyre!(
                "parent-chain deployment block {deployment_block_number} has no inbox delivery log for Initialize message {}",
                init_message_event.messageIndex
            )
        })?;
    let init_data = delivered_message_data(reader, init_data_log).await?;
    ensure!(
        keccak256(&init_data) == init_message_event.messageDataHash,
        "Initialize message data does not match its MessageDelivered data hash"
    );
    parse_init_message(&init_data)
        .map_err(|err| eyre!("parse parent-chain Initialize message: {err}"))
}

async fn delivered_message_data<P: ParentChainReader>(
    reader: &P,
    log: &Log,
) -> eyre::Result<Vec<u8>> {
    match log.topics().first() {
        Some(topic) if *topic == InboxMessageDelivered::SIGNATURE_HASH => {
            Ok(InboxMessageDelivered::decode_log(&log.inner)
                .map_err(|err| eyre!("decode InboxMessageDelivered log: {err}"))?
                .data
                .data
                .to_vec())
        }
        Some(topic) if *topic == InboxMessageDeliveredFromOrigin::SIGNATURE_HASH => {
            let tx_hash = log.transaction_hash.ok_or_else(|| {
                eyre!("InboxMessageDeliveredFromOrigin log has no transaction hash")
            })?;
            let transaction = reader
                .transaction_by_hash(tx_hash)
                .await
                .map_err(|err| eyre!("read parent-chain transaction {tx_hash}: {err}"))?
                .ok_or_else(|| eyre!("parent-chain transaction {tx_hash} not found"))?;
            Ok(sendL2MessageFromOriginCall::abi_decode(transaction.input())
                .map_err(|err| eyre!("decode sendL2MessageFromOrigin calldata: {err}"))?
                .messageData
                .to_vec())
        }
        _ => Err(eyre!("unexpected inbox delivery log")),
    }
}

fn ensure_logs_match_block(logs: &[Log], block_hash: B256) -> eyre::Result<()> {
    ensure!(
        logs.iter().all(|log| log.block_hash == Some(block_hash)),
        "parent-chain log response does not match deployment block hash {block_hash}"
    );
    Ok(())
}

#[cfg(test)]
mod tests {
    use alloy_consensus::{
        SignableTransaction, TxEip1559, TxEnvelope,
        transaction::{Recovered, TransactionInfo},
    };
    use alloy_eips::eip2718::Encodable2718;
    use alloy_primitives::{Bytes, LogData, Signature, U256, keccak256};
    use alloy_rpc_types_eth::Transaction;
    use arb_parent_chain_client::MockParentChainReader;

    use super::*;

    fn source() -> ParentChainGenesis {
        ParentChainGenesis {
            parent_chain_id: 1,
            bridge: Address::repeat_byte(0x11),
            deployed_at: 100,
            has_genesis_state: false,
        }
    }

    fn init_payload() -> Vec<u8> {
        let serialized = br#"{"chainId":421614,"arbitrum":{"EnableArbOS":true,"InitialArbOSVersion":32,"InitialChainOwner":"0x0000000000000000000000000000000000000000"}}"#;
        let mut payload = Vec::new();
        payload.extend_from_slice(&U256::from(421614u64).to_be_bytes::<32>());
        payload.push(1);
        payload.extend_from_slice(&U256::from(123_456u64).to_be_bytes::<32>());
        payload.extend_from_slice(serialized);
        payload
    }

    fn header(block: u64) -> alloy_rpc_types_eth::Header<alloy_consensus::Header> {
        let mut header: alloy_rpc_types_eth::Header<alloy_consensus::Header> = Default::default();
        header.inner.number = block;
        header.hash = header.inner.hash_slow();
        header
    }

    fn log(address: Address, block: u64, block_hash: B256, data: LogData) -> Log {
        Log {
            inner: alloy_primitives::Log { address, data },
            block_hash: Some(block_hash),
            block_number: Some(block),
            transaction_index: Some(0),
            ..Default::default()
        }
    }

    fn delivered(payload: &[u8], inbox: Address) -> MessageDelivered {
        MessageDelivered {
            messageIndex: U256::ZERO,
            beforeInboxAcc: B256::ZERO,
            inbox,
            kind: L1_MESSAGE_TYPE_INITIALIZE,
            sender: Address::ZERO,
            messageDataHash: keccak256(payload),
            baseFeeL1: U256::ZERO,
            timestamp: 0,
        }
    }

    #[tokio::test]
    async fn reads_initialize_message_from_inbox_log() {
        let source = source();
        let inbox = Address::repeat_byte(0x22);
        let payload = init_payload();
        let header = header(source.deployed_at);
        let mut reader = MockParentChainReader::new();
        reader
            .with_header(header.clone())
            .with_log(log(
                source.bridge,
                source.deployed_at,
                header.hash,
                delivered(&payload, inbox).encode_log_data(),
            ))
            .with_log(log(
                inbox,
                source.deployed_at,
                header.hash,
                InboxMessageDelivered {
                    messageNum: U256::ZERO,
                    data: Bytes::from(payload.clone()),
                }
                .encode_log_data(),
            ));

        let init = read_parent_chain_init_message(&reader, &source)
            .await
            .expect("read Initialize message");
        assert_eq!(init.chain_id, U256::from(421614u64));
        assert_eq!(init.initial_l1_base_fee, U256::from(123_456u64));
    }

    #[tokio::test]
    async fn reads_initialize_message_from_origin_transaction() {
        let source = source();
        let inbox = Address::repeat_byte(0x22);
        let payload = init_payload();
        let header = header(source.deployed_at);
        let signed = TxEip1559 {
            input: sendL2MessageFromOriginCall {
                messageData: Bytes::from(payload.clone()),
            }
            .abi_encode()
            .into(),
            ..Default::default()
        }
        .into_signed(Signature::new(U256::ZERO, U256::ZERO, false));
        let recovered = Recovered::new_unchecked(TxEnvelope::Eip1559(signed), Address::ZERO);
        let mut transaction = Transaction::from_transaction(
            recovered,
            TransactionInfo {
                block_hash: Some(header.hash),
                block_number: Some(source.deployed_at),
                index: Some(0),
                ..Default::default()
            },
        );
        let tx_hash = transaction.inner.trie_hash();
        transaction.transaction_index = Some(0);
        let mut origin_log = log(
            inbox,
            source.deployed_at,
            header.hash,
            InboxMessageDeliveredFromOrigin {
                messageNum: U256::ZERO,
            }
            .encode_log_data(),
        );
        origin_log.transaction_hash = Some(tx_hash);

        let mut reader = MockParentChainReader::new();
        reader
            .with_header(header.clone())
            .with_transaction(transaction)
            .with_log(log(
                source.bridge,
                source.deployed_at,
                header.hash,
                delivered(&payload, inbox).encode_log_data(),
            ))
            .with_log(origin_log);

        let init = read_parent_chain_init_message(&reader, &source)
            .await
            .expect("read origin Initialize message");
        assert_eq!(init.chain_id, U256::from(421614u64));
    }

    #[tokio::test]
    async fn rejects_mismatched_header_hash() {
        let source = source();
        let mut header = header(source.deployed_at);
        header.hash = B256::repeat_byte(0xff);
        let mut reader = MockParentChainReader::new();
        reader.with_header(header);

        let error = read_parent_chain_init_message(&reader, &source)
            .await
            .expect_err("mismatched header hash must be rejected");
        assert!(error.to_string().contains("computed hash"));
    }

    #[tokio::test]
    async fn requires_initialize_message() {
        let source = source();
        let header = header(source.deployed_at);
        let mut reader = MockParentChainReader::new();
        reader.with_header(header);

        let error = read_parent_chain_init_message(&reader, &source)
            .await
            .expect_err("missing Initialize message must be rejected");
        assert!(error.to_string().contains("no Initialize message"));
    }

    #[tokio::test]
    async fn validates_chain_info_before_connecting() {
        for (source, expected) in [
            (
                ParentChainGenesis {
                    parent_chain_id: 0,
                    ..source()
                },
                "parent-chain-id",
            ),
            (
                ParentChainGenesis {
                    bridge: Address::ZERO,
                    ..source()
                },
                "rollup.bridge",
            ),
            (
                ParentChainGenesis {
                    deployed_at: 0,
                    ..source()
                },
                "deployed-at",
            ),
            (
                ParentChainGenesis {
                    has_genesis_state: true,
                    ..source()
                },
                "cannot be reconstructed",
            ),
        ] {
            let chain_config =
                serde_json::from_slice(&init_payload()[65..]).expect("deserialize chain config");
            let spec = ArbChainSpec::pending(chain_config, source).expect("pending spec");
            let error = resolve_chain_spec_from_parent_chain_initialize_message(&spec, None)
                .await
                .expect_err("invalid metadata must be rejected before RPC");
            assert!(
                error.to_string().contains(expected),
                "expected {expected:?} in error: {error}"
            );
        }
    }
}
