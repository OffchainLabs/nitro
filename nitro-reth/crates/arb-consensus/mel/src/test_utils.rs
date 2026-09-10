// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Shared helpers for the crate's unit tests.

use alloy_primitives::{Address, B256, LogData};
use alloy_rpc_types_eth::Log;

use crate::{LogsFetcher, MelError, MelResult};

/// Wraps `data` in an rpc [`Log`] emitted by `address`.
pub(crate) fn rpc_log(address: Address, data: LogData) -> Log {
    Log {
        inner: alloy_primitives::Log { address, data },
        ..Default::default()
    }
}

pub(crate) fn brotli_compress(raw: &[u8]) -> Vec<u8> {
    nitro_brotli::compress(raw, 9, 22, nitro_brotli::Dictionary::Empty)
        .expect("brotli fixture compress")
}

/// A [`LogsFetcher`] that returns canned logs for block-hash and tx-index lookups.
#[derive(Default)]
pub(crate) struct MockLogs {
    pub block_logs: Vec<Log>,
    pub tx_logs: Vec<Log>,
    pub fail: bool,
}

impl LogsFetcher for MockLogs {
    fn logs_for_block_hash(&self, _block_hash: B256) -> MelResult<Vec<Log>> {
        if self.fail {
            return Err(MelError::Unknown);
        }
        Ok(self.block_logs.clone())
    }
    fn logs_for_tx_index(&self, _block_hash: B256, _tx_index: u64) -> MelResult<Vec<Log>> {
        if self.fail {
            return Err(MelError::Unknown);
        }
        Ok(self.tx_logs.clone())
    }
}
