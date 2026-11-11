// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{
    sync::{Mutex, OnceLock, mpsc},
    thread::{self, JoinHandle},
    time::{Duration, Instant},
};

use alloy_consensus::BlockHeader;
use alloy_eips::BlockNumHash;
use arb_primitives::ArbPrimitives;
use crossbeam_channel::{Receiver, Sender, TryRecvError, bounded};
use eyre::eyre;
use reth_chain_state::ExecutedBlock;
use reth_provider::{
    BlockNumReader, DatabaseProviderFactory, ProviderFactory, SaveBlocksInput,
    providers::ProviderNodeTypes,
};
use reth_storage_api::{BlockExecutionWriter, DBProvider};
use reth_storage_overlay::OverlayManager;
use reth_tracing::tracing::{error, info};
use tokio::time::sleep;

use crate::error::LauncherError;

const FLUSH_RESULT_POLL_INTERVAL: Duration = Duration::from_millis(5);

pub(crate) static FLUSH_HANDLE: OnceLock<FlushHandle> = OnceLock::new();

pub enum PersistenceRequest {
    Flush(FlushRequest),
    Unwind {
        target_block_number: u64,
        done: Sender<Result<(), LauncherError>>,
    },
    Shutdown {
        done: Sender<()>,
    },
}

pub struct FlushRequest {
    pub blocks: Vec<ExecutedBlock<ArbPrimitives>>,
    pub last_block: BlockNumHash,
}

pub struct FlushResult {
    pub last_block: BlockNumHash,
    pub count: usize,
    pub duration: Duration,
}

pub struct FlushHandle {
    sender: mpsc::Sender<PersistenceRequest>,
    result_rx: Receiver<FlushResult>,
    thread: Mutex<Option<JoinHandle<()>>>,
}

impl FlushHandle {
    pub async fn wait_result(&self) -> Option<FlushResult> {
        loop {
            match self.result_rx.try_recv() {
                Ok(result) => return Some(result),
                Err(TryRecvError::Disconnected) => return None,
                Err(TryRecvError::Empty) => {
                    sleep(FLUSH_RESULT_POLL_INTERVAL).await;
                }
            }
        }
    }
}

pub fn start_flush(request: FlushRequest) {
    if let Some(handle) = FLUSH_HANDLE.get()
        && let Err(err) = handle.sender.send(PersistenceRequest::Flush(request))
    {
        error!(target: "reth::cli", "Failed to send flush request: {err}");
    }
}

pub fn start_unwind(target_block_number: u64) -> Option<Receiver<Result<(), LauncherError>>> {
    let handle = FLUSH_HANDLE.get()?;
    let (done_tx, done_rx) = bounded(1);
    if let Err(err) = handle.sender.send(PersistenceRequest::Unwind {
        target_block_number,
        done: done_tx,
    }) {
        error!(target: "reth::cli", "Failed to send unwind request: {err}");
        return None;
    }
    Some(done_rx)
}

pub fn try_flush_result() -> Option<FlushResult> {
    FLUSH_HANDLE
        .get()
        .and_then(|handle| handle.result_rx.try_recv().ok())
}

pub(crate) fn shutdown_persistence_worker() -> Result<(), String> {
    let handle = FLUSH_HANDLE
        .get()
        .ok_or_else(|| "persistence worker is not initialized".to_string())?;
    shutdown_persistence_handle(handle)
}

fn shutdown_persistence_handle(handle: &FlushHandle) -> Result<(), String> {
    let (done_tx, done_rx) = bounded(1);

    let send_result = handle
        .sender
        .send(PersistenceRequest::Shutdown { done: done_tx })
        .map_err(|err| format!("failed to stop persistence worker: {err}"));

    let stop_result = match send_result {
        Ok(()) => done_rx
            .recv()
            .map_err(|err| format!("persistence worker stopped without acknowledgement: {err}")),
        Err(err) => Err(err),
    };

    let thread = handle
        .thread
        .lock()
        .map_err(|_| "persistence worker thread lock is poisoned".to_string())?
        .take();
    let join_result = thread
        .map(|thread| {
            thread
                .join()
                .map_err(|_| "persistence worker panicked".to_string())
        })
        .unwrap_or(Ok(()));

    stop_result.and(join_result)
}

pub struct PersistenceService<N: ProviderNodeTypes> {
    provider_factory: ProviderFactory<N>,
    overlay_manager: OverlayManager<ArbPrimitives>,
}

impl<N> PersistenceService<N>
where
    N: ProviderNodeTypes<Primitives = ArbPrimitives>,
{
    pub const fn new(
        provider_factory: ProviderFactory<N>,
        overlay_manager: OverlayManager<ArbPrimitives>,
    ) -> Self {
        Self {
            provider_factory,
            overlay_manager,
        }
    }

    pub fn spawn(self) -> eyre::Result<()> {
        let (sender, requests) = mpsc::channel();
        let (results, result_rx) = bounded(1);
        let thread = thread::Builder::new()
            .name("arb-persistence".into())
            .spawn(move || self.run(requests, results))?;
        FLUSH_HANDLE
            .set(FlushHandle {
                sender,
                result_rx,
                thread: Mutex::new(Some(thread)),
            })
            .map_err(|_| eyre!("persistence thread already initialized"))
    }

    fn run(self, requests: mpsc::Receiver<PersistenceRequest>, results: Sender<FlushResult>) {
        while let Ok(request) = requests.recv() {
            match request {
                PersistenceRequest::Flush(flush) => {
                    let start = Instant::now();
                    let count = flush.blocks.len();
                    let last_block = flush.last_block;
                    let count = match self.flush(flush.blocks) {
                        Ok(()) => count,
                        Err(err) => {
                            error!(target: "reth::cli", "Background flush failed: {err}");
                            0
                        }
                    };
                    if let Err(err) = results.send(FlushResult {
                        last_block,
                        count,
                        duration: start.elapsed(),
                    }) {
                        error!(target: "reth::cli", "Failed to report flush result: {err}");
                    }
                }
                PersistenceRequest::Unwind {
                    target_block_number,
                    done,
                } => {
                    let start = Instant::now();
                    let result = self.unwind(target_block_number);
                    match &result {
                        Ok(()) => info!(
                            target: "reth::cli",
                            target_block_number,
                            duration_ms = start.elapsed().as_millis(),
                            "Persisted unwind complete"
                        ),
                        Err(err) => error!(
                            target: "reth::cli",
                            target_block_number,
                            err = %err,
                            "Persisted unwind failed"
                        ),
                    }
                    if let Err(err) = done.send(result) {
                        error!(target: "reth::cli", "Failed to report unwind result: {err}");
                    }
                }
                PersistenceRequest::Shutdown { done } => {
                    if let Err(err) = done.send(()) {
                        error!(target: "reth::cli", %err, "Failed to acknowledge persistence worker shutdown");
                    }
                    break;
                }
            }
        }
    }

    fn flush(&self, blocks: Vec<ExecutedBlock<ArbPrimitives>>) -> Result<(), LauncherError> {
        let (Some(first_block), Some(last_block)) = (blocks.first(), blocks.last()) else {
            return Ok(());
        };
        let first_flushed_block_number = first_block.recovered_block().number();
        let last_flushed_block_number = last_block.recovered_block().number();
        let db_tip = first_flushed_block_number.saturating_sub(1);
        let input = SaveBlocksInput::new(
            blocks,
            db_tip,
            db_tip,
            last_flushed_block_number,
            last_flushed_block_number,
        );
        let provider_rw = self.provider_factory.database_provider_rw()?;
        provider_rw.save_blocks(&input)?;
        provider_rw.commit()?;
        self.overlay_manager
            .evict_cached_changesets(first_flushed_block_number.saturating_sub(64));
        Ok(())
    }

    fn unwind(&self, target_block_number: u64) -> Result<(), LauncherError> {
        let provider_rw = self.provider_factory.database_provider_rw()?;
        // `remove_block_and_execution_above` panics when no block above the target is on disk,
        // which happens when a Nitro reorg drops only blocks still in memory.
        if provider_rw.last_block_number()? <= target_block_number {
            return Ok(());
        }
        provider_rw.remove_block_and_execution_above(target_block_number)?;
        provider_rw.commit()?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use std::sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    };

    use alloy_primitives::B256;
    use futures::FutureExt;
    use tokio::time::timeout;

    use super::*;

    struct DropProbe(Arc<AtomicBool>);

    impl Drop for DropProbe {
        fn drop(&mut self) {
            self.0.store(true, Ordering::SeqCst);
        }
    }

    #[tokio::test]
    async fn flush_wait_detects_worker_disconnect_without_notification() {
        let (result_tx, result_rx) = bounded(1);
        let handle = FlushHandle {
            sender: mpsc::channel().0,
            result_rx,
            thread: Mutex::new(None),
        };
        let mut wait = Box::pin(handle.wait_result());

        assert!(wait.as_mut().now_or_never().is_none());
        drop(result_tx);

        let result = timeout(Duration::from_secs(1), wait)
            .await
            .expect("worker disconnect should wake the flush waiter");
        assert!(result.is_none());
    }

    #[tokio::test]
    async fn flush_wait_keeps_waiting_for_a_healthy_worker() {
        let (result_tx, result_rx) = bounded(1);
        let handle = FlushHandle {
            sender: mpsc::channel().0,
            result_rx,
            thread: Mutex::new(None),
        };
        let mut wait = Box::pin(handle.wait_result());

        assert!(wait.as_mut().now_or_never().is_none());
        tokio::time::sleep(Duration::from_millis(20)).await;
        assert!(wait.as_mut().now_or_never().is_none());

        result_tx
            .send(FlushResult {
                last_block: BlockNumHash::new(42, B256::ZERO),
                count: 1,
                duration: Duration::from_millis(20),
            })
            .unwrap();
        let result = timeout(Duration::from_secs(1), wait)
            .await
            .expect("result channel should wake the flush waiter")
            .expect("healthy flush should complete");
        assert_eq!(result.last_block.number, 42);
        assert_eq!(result.count, 1);
    }

    #[tokio::test]
    async fn cancelled_flush_wait_leaves_the_result_for_the_next_waiter() {
        let (result_tx, result_rx) = bounded(1);
        let handle = FlushHandle {
            sender: mpsc::channel().0,
            result_rx,
            thread: Mutex::new(None),
        };
        let mut cancelled = Box::pin(handle.wait_result());
        assert!(cancelled.as_mut().now_or_never().is_none());
        drop(cancelled);

        result_tx
            .send(FlushResult {
                last_block: BlockNumHash::new(7, B256::ZERO),
                count: 1,
                duration: Duration::from_millis(1),
            })
            .unwrap();
        let result = timeout(Duration::from_secs(1), handle.wait_result())
            .await
            .expect("next waiter should receive the result")
            .expect("healthy flush should complete");
        assert_eq!(result.last_block.number, 7);
    }

    #[test]
    fn persistence_shutdown_joins_worker_before_returning() {
        let (request_tx, request_rx) = mpsc::channel();
        let (_result_tx, result_rx) = bounded(1);
        let resource_dropped = Arc::new(AtomicBool::new(false));
        let drop_probe = DropProbe(Arc::clone(&resource_dropped));
        let thread = thread::spawn(move || {
            let _drop_probe = drop_probe;
            while let Ok(request) = request_rx.recv() {
                if let PersistenceRequest::Shutdown { done } = request {
                    done.send(()).expect("shutdown receiver should remain open");
                    break;
                }
            }
        });
        let handle = FlushHandle {
            sender: request_tx,
            result_rx,
            thread: Mutex::new(Some(thread)),
        };

        shutdown_persistence_handle(&handle).unwrap();

        assert!(resource_dropped.load(Ordering::SeqCst));
        assert!(handle.thread.lock().unwrap().is_none());
    }
}
