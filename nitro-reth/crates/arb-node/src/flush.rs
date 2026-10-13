// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! Flush scheduling for the block producer.

use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};

use alloy_consensus::BlockHeader;
use alloy_eips::BlockNumHash;
use alloy_primitives::B256;
use arb_evm::block_producer::BlockProducerError;
use arb_primitives::ArbPrimitives;
use parking_lot::Mutex;
use reth_chain_state::ExecutedBlock;
use tracing::debug;

use crate::persistence::{FLUSH_HANDLE, FlushRequest, FlushResult, start_flush, try_flush_result};

pub const DEFAULT_FLUSH_INTERVAL: u64 = 128;

/// Fixed-interval flush scheduler with a smoothed commit latency tracked for
/// observability. The interval is set at construction and does not change.
pub struct FlushScheduler {
    interval: u64,
    smoothed_commit_latency_ms: u64,
}

impl FlushScheduler {
    pub fn new(interval: u64) -> Self {
        Self {
            interval,
            smoothed_commit_latency_ms: 0,
        }
    }

    pub fn should_flush(&self, since_last: u64) -> bool {
        since_last >= self.interval
    }

    pub fn observe(&mut self, commit_latency_ms: u64) {
        self.smoothed_commit_latency_ms =
            (self.smoothed_commit_latency_ms * 7 + commit_latency_ms * 3) / 10;
    }

    pub fn current_interval(&self) -> u64 {
        self.interval
    }
}

pub(crate) struct FlushTracker {
    scheduler: Mutex<FlushScheduler>,
    blocks_since_flush: AtomicU64,
    pending: AtomicBool,
    failed: AtomicBool,
    anchor_hash: Mutex<B256>,
}

impl FlushTracker {
    pub(crate) fn new(interval: u64, anchor_hash: B256) -> Self {
        Self {
            scheduler: Mutex::new(FlushScheduler::new(interval)),
            blocks_since_flush: AtomicU64::new(0),
            pending: AtomicBool::new(false),
            failed: AtomicBool::new(false),
            anchor_hash: Mutex::new(anchor_hash),
        }
    }

    pub(crate) fn anchor_hash(&self) -> B256 {
        *self.anchor_hash.lock()
    }

    pub(crate) fn reset_anchor(&self, anchor_hash: B256) {
        *self.anchor_hash.lock() = anchor_hash;
    }

    pub(crate) fn is_pending(&self) -> bool {
        self.pending.load(Ordering::SeqCst)
    }

    pub(crate) fn interval(&self) -> u64 {
        self.scheduler.lock().current_interval()
    }

    pub(crate) fn ensure_healthy(&self) -> Result<(), BlockProducerError> {
        if self.failed.load(Ordering::SeqCst) {
            return Err(BlockProducerError::Storage(
                "background block flush previously failed; restart required".into(),
            ));
        }
        Ok(())
    }

    pub(crate) fn record_block(&self) -> bool {
        let since_flush = self.blocks_since_flush.fetch_add(1, Ordering::SeqCst) + 1;
        self.scheduler.lock().should_flush(since_flush) && !self.is_pending()
    }

    pub(crate) fn start(&self, blocks: Vec<ExecutedBlock<ArbPrimitives>>) {
        let Some(last) = blocks.last() else {
            return;
        };
        let last_block = BlockNumHash::new(
            last.recovered_block().number(),
            last.recovered_block().hash(),
        );

        self.blocks_since_flush.store(0, Ordering::SeqCst);
        self.pending.store(true, Ordering::SeqCst);

        let count = blocks.len();
        start_flush(FlushRequest { blocks, last_block });

        debug!(
            target: "block_producer",
            count,
            last_block = last_block.number,
            "Started async flush"
        );
    }

    pub(crate) fn try_completed(&self) -> Result<Option<FlushResult>, BlockProducerError> {
        if !self.is_pending() {
            return Ok(None);
        }
        try_flush_result()
            .map(|result| self.complete(result))
            .transpose()
    }

    pub(crate) async fn wait_completed(&self) -> Result<FlushResult, BlockProducerError> {
        let handle = FLUSH_HANDLE.get().ok_or_else(|| {
            BlockProducerError::Storage("persistence worker is not initialized".into())
        })?;
        let Some(result) = handle.wait_result().await else {
            self.pending.store(false, Ordering::SeqCst);
            self.failed.store(true, Ordering::SeqCst);
            return Err(BlockProducerError::Storage(
                "persistence worker stopped before flush".into(),
            ));
        };
        self.complete(result)
    }

    fn complete(&self, result: FlushResult) -> Result<FlushResult, BlockProducerError> {
        self.pending.store(false, Ordering::SeqCst);
        if result.count == 0 {
            self.failed.store(true, Ordering::SeqCst);
            return Err(BlockProducerError::Storage(
                "background block flush failed".into(),
            ));
        }
        *self.anchor_hash.lock() = result.last_block.hash;
        self.scheduler
            .lock()
            .observe(result.duration.as_millis() as u64);
        Ok(result)
    }
}

#[cfg(target_os = "linux")]
pub(crate) fn read_dirty_pages_mb() -> Option<u64> {
    let content = std::fs::read_to_string("/proc/meminfo").ok()?;
    for line in content.lines() {
        if let Some(rest) = line.strip_prefix("Dirty:") {
            let kb: u64 = rest.trim().trim_end_matches(" kB").trim().parse().ok()?;
            return Some(kb / 1024);
        }
    }
    None
}

#[cfg(not(target_os = "linux"))]
pub(crate) fn read_dirty_pages_mb() -> Option<u64> {
    None
}
