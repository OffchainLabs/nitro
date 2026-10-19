// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! `mel_*` over HTTP, recording from a parent chain node over HTTP.

use std::{
    collections::BTreeMap,
    sync::{Arc, Mutex},
    time::Duration,
};

use alloy_primitives::{Address, B256, hex};
use alloy_rpc_types_eth::{Block, Transaction};
use arb_chain_state::{PreimageType, Preimages, record_preimage};
use jsonrpsee::{
    RpcModule,
    core::client::{ClientT, Error},
    http_client::{HttpClient, HttpClientBuilder},
    rpc_params,
    server::{Server, ServerHandle},
    types::{
        ErrorObject, ErrorObjectOwned,
        error::{INTERNAL_ERROR_CODE, INVALID_PARAMS_CODE, METHOD_NOT_FOUND_CODE},
    },
};
use mel_chain_storage::{
    AccumulatorRequest, MEL_CONFIG_BRIDGE_SLOT, ParentChainState, slot,
    test_utils::{MEL_CONFIG, MISSING, bridge_fixture, header_at, word},
};
use serde_json::{Value, json};
use tokio::net::TcpListener;

/// Long enough for any parent chain in these tests to answer.
const TIMEOUT: Duration = Duration::from_secs(10);

/// A parent chain node holding the fixture MEL config and Bridge at one block,
/// answering the calls the recorder makes.
struct ParentChain {
    url: String,
    block_hash: B256,
    /// The slots asked for by each `eth_getProof`, in order.
    proof_calls: Arc<Mutex<Vec<Vec<B256>>>>,
    _server: ServerHandle,
}

async fn parent_chain() -> ParentChain {
    let fixture = Arc::new(bridge_fixture());
    let header = header_at(42, fixture.state_root());
    let block_hash = header.hash;
    let proof_calls = Arc::new(Mutex::new(Vec::new()));

    let mut module = RpcModule::new(());
    module
        .register_method("eth_getBlockByHash", move |params, _, _| {
            let (hash, _full): (B256, bool) = params.parse()?;
            Ok::<_, ErrorObjectOwned>(
                (hash == block_hash).then(|| Block::<Transaction>::empty(header.clone())),
            )
        })
        .unwrap();
    let calls = proof_calls.clone();
    module
        .register_method("eth_getProof", move |params, _, _| {
            let (address, keys, block): (Address, Vec<B256>, Value) = params.parse()?;
            if block["blockHash"] != json!(block_hash) {
                return Err(ErrorObject::owned(
                    -32000,
                    "proof not pinned to the block",
                    None::<()>,
                ));
            }
            calls.lock().unwrap().push(keys.clone());
            Ok(fixture.eip1186_response(address, &keys))
        })
        .unwrap();

    let server = Server::builder().build("127.0.0.1:0").await.unwrap();
    ParentChain {
        url: format!("http://{}", server.local_addr().unwrap()),
        block_hash,
        proof_calls,
        _server: server.start(module),
    }
}

/// The provider, recording from `parent_chain_rpc_url`. It stops when its handle drops.
async fn provider(parent_chain_rpc_url: &str, timeout: Duration) -> (HttpClient, ServerHandle) {
    let (addr, handle) = mel_provider::serve(
        parent_chain_rpc_url,
        "127.0.0.1:0".parse().unwrap(),
        timeout,
    )
    .await
    .unwrap();
    let client = HttpClientBuilder::default()
        .build(format!("http://{addr}"))
        .unwrap();
    (client, handle)
}

async fn get_proof_data(client: &HttpClient, request: Value) -> Result<Value, Error> {
    client
        .request("mel_getProofDataV1", rpc_params![request])
        .await
}

/// The preimages in a response, decoded as Go decodes a `mel.ProofDataResult`.
fn decode_preimages(response: &Value) -> Preimages {
    let mut preimages = Preimages::new();
    for (preimage_type, bucket) in response["preimages"].as_object().unwrap() {
        let preimage_type = PreimageType::try_from(preimage_type.parse::<u8>().unwrap()).unwrap();
        for (hash, value) in bucket.as_object().unwrap() {
            let value = hex::decode(value.as_str().unwrap()).unwrap();
            record_preimage(&mut preimages, preimage_type, hash.parse().unwrap(), value);
        }
    }
    preimages
}

fn call_error(result: Result<Value, Error>) -> (i32, String) {
    match result {
        Err(Error::Call(err)) => (err.code(), err.message().to_string()),
        other => panic!("expected a call error, got {other:?}"),
    }
}

/// Indices past each end included: a replay asks for those too.
#[tokio::test]
async fn serves_what_a_replay_reads_the_accumulators_from() {
    let parent_chain = parent_chain().await;
    let (client, _provider) = provider(&parent_chain.url, TIMEOUT).await;
    let accumulators = AccumulatorRequest {
        delayed: &[0, 1],
        sequencer: &[0, 1, 2],
    };

    let response = get_proof_data(
        &client,
        json!({
            "blockHash": parent_chain.block_hash,
            "melConfigAddress": MEL_CONFIG,
            "delayedIndices": accumulators.delayed,
            "batchIndices": accumulators.sequencer,
        }),
    )
    .await
    .unwrap();

    // The fixture is small enough that any proof covers it, so check what was
    // asked: the config's Bridge slot, then the accumulators off that Bridge.
    assert_eq!(
        *parent_chain.proof_calls.lock().unwrap(),
        [vec![slot(MEL_CONFIG_BRIDGE_SLOT)], accumulators.slots()]
    );
    let preimages = decode_preimages(&response);
    let state = ParentChainState::open(&preimages, parent_chain.block_hash, MEL_CONFIG).unwrap();
    let reads = accumulators.read(&state).unwrap();
    assert_eq!(reads.delayed_count, 1);
    assert_eq!(reads.batch_count, 2);
    assert_eq!(
        reads.delayed_accs,
        BTreeMap::from([(0, word(0xd1)), (1, B256::ZERO)])
    );
    assert_eq!(
        reads.sequencer_accs,
        BTreeMap::from([(0, word(0xa1)), (1, word(0xa2)), (2, B256::ZERO)])
    );
}

/// The version is in the method name, so a version this provider lacks is no
/// method, not a bad parameter.
#[tokio::test]
async fn a_version_the_provider_lacks_is_method_not_found() {
    let parent_chain = parent_chain().await;
    let (client, _provider) = provider(&parent_chain.url, TIMEOUT).await;

    let request = json!({ "blockHash": parent_chain.block_hash, "melConfigAddress": MEL_CONFIG });
    let result: Result<Value, Error> = client
        .request("mel_getProofDataV2", rpc_params![request])
        .await;

    assert_eq!(call_error(result).0, METHOD_NOT_FOUND_CODE);
}

#[tokio::test]
async fn reports_a_block_the_parent_chain_lacks() {
    let parent_chain = parent_chain().await;
    let (client, _provider) = provider(&parent_chain.url, TIMEOUT).await;
    let unknown = B256::repeat_byte(0x99);

    let request = json!({ "blockHash": unknown, "melConfigAddress": MEL_CONFIG });

    assert_eq!(
        call_error(get_proof_data(&client, request).await),
        (
            INVALID_PARAMS_CODE,
            format!("parent chain has no block {unknown}")
        )
    );
}

/// A config address naming no usable Bridge is the caller's mistake, like an
/// unknown block, and the answer says which.
#[tokio::test]
async fn rejects_a_config_address_holding_no_contract() {
    let parent_chain = parent_chain().await;
    let (client, _provider) = provider(&parent_chain.url, TIMEOUT).await;

    let request = json!({ "blockHash": parent_chain.block_hash, "melConfigAddress": MISSING });
    let (code, message) = call_error(get_proof_data(&client, request).await);

    assert_eq!(code, INVALID_PARAMS_CODE);
    assert!(
        message.contains(&format!("no MEL config contract at {MISSING}")),
        "{message}"
    );
}

/// A transport error names the URL, which can hold an API key.
#[tokio::test]
async fn redacts_a_parent_chain_failure() {
    let (client, _provider) = provider("http://127.0.0.1:1/secret-key", TIMEOUT).await;

    let request = json!({ "blockHash": B256::repeat_byte(0x11), "melConfigAddress": MEL_CONFIG });
    let (code, message) = call_error(get_proof_data(&client, request).await);

    assert_eq!(code, INTERNAL_ERROR_CODE);
    assert!(!message.contains("secret-key"), "leaked: {message}");
}

#[tokio::test]
async fn gives_up_on_a_parent_chain_that_never_answers() {
    // The OS accepts the connection into the backlog; nothing ever reads it.
    let silent = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", silent.local_addr().unwrap());
    let (client, _provider) = provider(&url, Duration::from_millis(200)).await;

    let request = json!({ "blockHash": B256::repeat_byte(0x11), "melConfigAddress": MEL_CONFIG });
    let (code, _) = call_error(get_proof_data(&client, request).await);

    assert_eq!(code, INTERNAL_ERROR_CODE);
}
