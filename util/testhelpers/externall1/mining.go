// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package externall1

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/beacon/engine"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"
)

// MiningClient seals a block for every transaction sent through it, so the
// external L1 mines on demand. Every L1 consumer has to use it: geth mines
// nothing on its own.
type MiningClient struct {
	// sealing serializes send-and-commit sequences; read-only RPCs do not take
	// it, so a stalled call cannot block callers that carry their own deadline.
	// Must be built via newMiningClient: a zero-valued nil channel would block
	// acquireSealing/releaseSealing forever.
	sealing    chan struct{}
	inner      rpc.ClientInterface
	blobReader *BlobReader
	timeOffset atomic.Int64
	// Recorded before the commit RPC returns, so a response lost to a deadline
	// does not lose the fact that the head jumped.
	committedHeadTime atomic.Int64
}

func newMiningClient(inner rpc.ClientInterface, blobReader *BlobReader) *MiningClient {
	return &MiningClient{
		sealing:    make(chan struct{}, 1),
		inner:      inner,
		blobReader: blobReader,
	}
}

func (c *MiningClient) acquireSealing(ctx context.Context) error {
	select {
	case c.sealing <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *MiningClient) releaseSealing() {
	<-c.sealing
}

// Derived from the committed timestamp rather than timeOffset, so rolling back
// a jump whose commit failed cannot also switch this off.
func (c *MiningClient) headAheadOfWallClock() bool {
	return c.committedHeadTime.Load() > time.Now().Unix()
}

// AdvanceTime seals an empty block at least d past the head, and later blocks
// keep the new offset from wall clock. It lets transition tests cross
// timestamp-activated L1 forks.
func (c *MiningClient) AdvanceTime(ctx context.Context, d time.Duration) error {
	if err := c.acquireSealing(ctx); err != nil {
		return err
	}
	defer c.releaseSealing()
	header, err := ethclient.NewClient(c.inner).HeaderByNumber(ctx, nil)
	if err != nil {
		return err
	}
	previous := c.timeOffset.Load()
	// Blocks sealed faster than one a second leave the head ahead of wall clock.
	headLead := int64(time.Until(time.Unix(int64(header.Time), 0))) // #nosec G115 -- a Unix second count fits an int64
	c.timeOffset.Store(max(previous+int64(d), headLead+int64(d)))
	empty := []hexutil.Bytes{}
	_, err = c.commitBlock(ctx, &empty)
	if err != nil {
		// Undo: a retrying caller would otherwise compound this offset per attempt.
		c.timeOffset.Store(previous)
	}
	return err
}

// ReorgTo runs the package ReorgTo with sealing held off, so no concurrent send
// can build a block on the head being abandoned.
func (c *MiningClient) ReorgTo(ctx context.Context, hash common.Hash) error {
	if err := c.acquireSealing(ctx); err != nil {
		return err
	}
	defer c.releaseSealing()
	return ReorgTo(ctx, c.inner, hash)
}

// BlobReader serves the blobs of transactions sent through a MiningClient.
type BlobReader struct {
	mu sync.RWMutex
	// Versioned hashes are content-addressed (the hash commits to the blob),
	// so a flat index is correct regardless of which block carried the tx.
	// This also handles multiple blob txs landing in a single block, which a
	// per-block index recorded at submission time mis-attributed.
	blobs map[common.Hash]kzg4844.Blob
}

func (r *BlobReader) Initialize(context.Context) error {
	return nil
}

func (r *BlobReader) GetBlobs(_ context.Context, blockHash common.Hash, versionedHashes []common.Hash) ([]kzg4844.Blob, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	blobs := make([]kzg4844.Blob, len(versionedHashes))
	for i, versionedHash := range versionedHashes {
		blob, ok := r.blobs[versionedHash]
		if !ok {
			return nil, fmt.Errorf("blob %s not found (requested for L1 block %s)", versionedHash, blockHash)
		}
		blobs[i] = blob
	}
	return blobs, nil
}

func (r *BlobReader) record(txs []*types.Transaction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, tx := range txs {
		sidecar := tx.BlobTxSidecar()
		if sidecar == nil {
			continue
		}
		for i, versionedHash := range tx.BlobHashes() {
			if i < len(sidecar.Blobs) {
				r.blobs[versionedHash] = sidecar.Blobs[i]
			}
		}
	}
}

func (c *MiningClient) CallContext(ctx context.Context, result interface{}, method string, args ...interface{}) error {
	var sentTx *types.Transaction
	var sentRaw hexutil.Bytes
	if method == "eth_sendRawTransaction" {
		var err error
		sentTx, sentRaw, err = TransactionFromRPCArgs(args)
		if err != nil {
			return err
		}
		if err := c.acquireSealing(ctx); err != nil {
			return err
		}
		defer c.releaseSealing()
	}
	var finalizedTag string
	for _, arg := range args {
		if blockTag, ok := arg.(string); ok && blockTag == "finalized" {
			var latest hexutil.Uint64
			if err := c.inner.CallContext(ctx, &latest, "eth_blockNumber"); err != nil {
				return err
			}
			finalizedTag = hexutil.EncodeUint64(uint64(latest) / 32 * 32)
			break
		}
	}
	for i, arg := range args {
		if blockTag, ok := arg.(string); ok {
			switch blockTag {
			case "safe":
				args[i] = "latest"
			case "finalized":
				args[i] = finalizedTag
			}
		}
	}
	// After a time jump the head may be ahead of wall clock. Because this
	// harness mines submissions synchronously, latest and pending balances are
	// equivalent and latest avoids geth rejecting the future pending block.
	if method == "eth_getBalance" && c.headAheadOfWallClock() && len(args) == 2 {
		if blockTag, ok := args[1].(string); ok && blockTag == "pending" {
			args[1] = "latest"
		}
	}
	if err := c.inner.CallContext(ctx, result, method, args...); err != nil {
		return err
	}
	if method == "eth_sendRawTransaction" {
		c.blobReader.record([]*types.Transaction{sentTx})
		_, err := c.commitSentTransactions(ctx, []hexutil.Bytes{sentRaw})
		return err
	}
	return nil
}

// commitSentTransactions mines the just-accepted transactions into a block by
// forcing their inclusion. Relying on pool-based selection instead would race
// geth's asynchronous txpool promotion and occasionally mine an empty block.
// Forced inclusion fails for legitimately stale transactions (e.g. a replaced
// nonce), so fall back to pool selection in that case. If the fallback fails
// too, the returned error reports both failures.
func (c *MiningClient) commitSentTransactions(ctx context.Context, rawTxs []hexutil.Bytes) (common.Hash, error) {
	blockHash, err := c.commitBlock(ctx, &rawTxs)
	if err == nil {
		return blockHash, nil
	}
	log.Info("External L1: geth refused to force the sent transactions into a block, mining from its pool instead", "sentTxs", len(rawTxs), "err", err)
	blockHash, fallbackErr := c.commitBlock(ctx, nil)
	if fallbackErr != nil {
		return common.Hash{}, fmt.Errorf("forced inclusion failed (%w) and pool fallback failed: %w", err, fallbackErr)
	}
	return blockHash, nil
}

// TransactionFromRPCArgs decodes the transaction in eth_sendRawTransaction's args.
func TransactionFromRPCArgs(args []interface{}) (*types.Transaction, hexutil.Bytes, error) {
	if len(args) != 1 {
		return nil, nil, fmt.Errorf("eth_sendRawTransaction expected one argument, got %d", len(args))
	}
	raw, ok := args[0].(string)
	if !ok {
		return nil, nil, fmt.Errorf("eth_sendRawTransaction argument has type %T, want string", args[0])
	}
	encoded, err := hexutil.Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(encoded); err != nil {
		return nil, nil, err
	}
	return tx, encoded, nil
}

func (c *MiningClient) EthSubscribe(ctx context.Context, channel interface{}, args ...interface{}) (*rpc.ClientSubscription, error) {
	return c.inner.EthSubscribe(ctx, channel, args...)
}

func (c *MiningClient) BatchCallContext(ctx context.Context, batch []rpc.BatchElem) error {
	var sentTxs []*types.Transaction
	var sentRaws []hexutil.Bytes
	for _, elem := range batch {
		if elem.Method == "eth_sendRawTransaction" {
			tx, raw, err := TransactionFromRPCArgs(elem.Args)
			if err != nil {
				return err
			}
			sentTxs = append(sentTxs, tx)
			sentRaws = append(sentRaws, raw)
		}
	}
	if len(sentRaws) > 0 {
		if err := c.acquireSealing(ctx); err != nil {
			return err
		}
		defer c.releaseSealing()
	}
	if err := c.inner.BatchCallContext(ctx, batch); err != nil {
		return err
	}
	var acceptedTxs []*types.Transaction
	var acceptedRaws []hexutil.Bytes
	sent := 0
	for _, elem := range batch {
		if elem.Method != "eth_sendRawTransaction" {
			continue
		}
		if elem.Error == nil {
			acceptedTxs = append(acceptedTxs, sentTxs[sent])
			acceptedRaws = append(acceptedRaws, sentRaws[sent])
		}
		sent++
	}
	if len(acceptedRaws) > 0 {
		c.blobReader.record(acceptedTxs)
		_, err := c.commitSentTransactions(ctx, acceptedRaws)
		return err
	}
	return nil
}

func (c *MiningClient) Close() {
	c.inner.Close()
}

// CommitTransactions seals txs into one block.
func (c *MiningClient) CommitTransactions(ctx context.Context, txs []*types.Transaction) error {
	if err := c.acquireSealing(ctx); err != nil {
		return err
	}
	defer c.releaseSealing()
	rawTxs := make([]hexutil.Bytes, 0, len(txs))
	for _, tx := range txs {
		rawTx, err := tx.MarshalBinary()
		if err != nil {
			return err
		}
		rawTxs = append(rawTxs, rawTx)
	}
	_, err := c.commitBlock(ctx, &rawTxs)
	if err == nil {
		c.blobReader.record(txs)
	}
	return err
}

// commitBlock seals one block on top of the current head. Passing the
// transactions forces their inclusion. Relying on pool-based selection instead
// would race geth's asynchronous txpool promotion and occasionally mine an
// empty block. Inclusion is strict: if any listed transaction is invalid, geth
// mines nothing and returns the rejection. A nil list lets geth pick from its
// pool.
func (c *MiningClient) commitBlock(ctx context.Context, txs *[]hexutil.Bytes) (common.Hash, error) {
	header, err := ethclient.NewClient(c.inner).HeaderByNumber(ctx, nil)
	if err != nil {
		return common.Hash{}, err
	}
	timestamp := max(header.Time+1, uint64(time.Now().Add(time.Duration(c.timeOffset.Load())).Unix())) // #nosec G115 -- current Unix time is non-negative
	c.committedHeadTime.Store(int64(timestamp))                                                        // #nosec G115 -- a Unix second count fits an int64
	slotNumber := uint64(0)
	if header.SlotNumber != nil {
		slotNumber = *header.SlotNumber + 1
	}
	beaconRoot := common.Hash{}
	attributes := engine.PayloadAttributes{
		Timestamp:             timestamp,
		Random:                header.Hash(),
		SuggestedFeeRecipient: header.Coinbase,
		Withdrawals:           []*types.Withdrawal{},
		BeaconRoot:            &beaconRoot,
		SlotNumber:            &slotNumber,
	}
	var blockHash common.Hash
	err = c.inner.CallContext(ctx, &blockHash, "testing_commitBlockV1", attributes, txs, nil)
	return blockHash, err
}

// ReorgTo rewinds the head to hash with a forkchoice update and keeps the
// abandoned blocks. Geth returns their transactions to its pool for reorgs of
// 64 blocks or fewer.
func ReorgTo(ctx context.Context, client rpc.ClientInterface, hash common.Hash) error {
	var response engine.ForkChoiceResponse
	err := client.CallContext(
		ctx,
		&response,
		"engine_forkchoiceUpdatedV3",
		engine.ForkchoiceStateV1{HeadBlockHash: hash},
		nil,
	)
	if err != nil {
		return err
	}
	if response.PayloadStatus.Status != engine.VALID {
		return fmt.Errorf("forkchoice update to block %s returned status %s", hash, response.PayloadStatus.Status)
	}
	head, err := ethclient.NewClient(client).HeaderByNumber(ctx, nil)
	if err != nil {
		return err
	}
	if head.Hash() != hash {
		return fmt.Errorf("external L1 head is %s after forkchoice update to block %s", head.Hash(), hash)
	}
	return nil
}
