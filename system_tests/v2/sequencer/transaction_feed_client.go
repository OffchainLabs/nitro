// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/offchainlabs/nitro/arbos/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/transactionfeed"
)

func withTransactionFeed(mutate ...func(*transactionfeed.ServerConfig)) systest.TestOption {
	return systest.WithExecConfigOverride(func(cfg *gethexec.Config) {
		feed := transactionfeed.DefaultServerConfig
		feed.Enable = true
		feed.Addr = "127.0.0.1"
		feed.Port = "0"
		feed.HandshakeTimeout = 2 * time.Second
		feed.WriteTimeout = 2 * time.Second
		for _, m := range mutate {
			m(&feed)
		}
		cfg.TransactionFeed = feed
	})
}

func feedServer(env *systest.Env) *transactionfeed.Server {
	server := env.L2.ExecNode.TransactionFeedServer
	env.NotNil(server, "TransactionFeedServer was not constructed")
	return server
}

func dialTransactionFeed(env *systest.Env) net.Conn {
	conn, _, _, err := ws.Dialer{}.Dial(env.Ctx, fmt.Sprintf("ws://%s/", feedServer(env).ListenerAddr()))
	env.Require(err, "dial transaction feed")
	return conn
}

func waitForFeedClients(env *systest.Env, want int32) {
	server := feedServer(env)
	env.WaitFor(fmt.Sprintf("transaction feed to have %d client(s)", want), func() bool {
		return server.ClientCount() == want
	})
}

// feedClient records every message the sequencer's transaction feed sends it.
type feedClient struct {
	env      *systest.Env
	conn     net.Conn
	mu       sync.Mutex
	received []*transactionfeed.TransactionFeedMessage
	err      error
}

// openFeedClient dials the feed and reads it in a plain goroutine until a read fails. env.Go
// would report the error from closing the conn at the end of a scenario as a failure. The caller
// closes the client.
func openFeedClient(env *systest.Env) *feedClient {
	c := &feedClient{env: env, conn: dialTransactionFeed(env)}
	go func() {
		for {
			data, err := wsutil.ReadServerBinary(c.conn)
			var msg transactionfeed.TransactionFeedMessage
			if err == nil {
				err = json.Unmarshal(data, &msg)
			}
			c.mu.Lock()
			if err != nil {
				c.err = err
				c.mu.Unlock()
				return
			}
			c.received = append(c.received, &msg)
			c.mu.Unlock()
		}
	}()
	return c
}

// startFeedClient opens the scenario's only feed client and waits for the server to register it.
func startFeedClient(env *systest.Env) *feedClient {
	c := openFeedClient(env)
	waitForFeedClients(env, 1)
	return c
}

func (c *feedClient) close() {
	_ = c.conn.Close()
}

func (c *feedClient) requireNoError() {
	c.mu.Lock()
	err := c.err
	c.mu.Unlock()
	c.env.Require(err, "transaction feed reader")
}

// await returns the messages recorded for txHash, in arrival order, once there are at least count.
func (c *feedClient) await(txHash common.Hash, count int) []*transactionfeed.TransactionFeedMessage {
	var msgs []*transactionfeed.TransactionFeedMessage
	c.env.WaitFor(fmt.Sprintf("%d transaction feed message(s) for tx %v", count, txHash), func() bool {
		c.requireNoError()
		c.mu.Lock()
		defer c.mu.Unlock()
		msgs = nil
		for _, m := range c.received {
			if strings.EqualFold(m.Transaction.TxHash, txHash.Hex()) {
				msgs = append(msgs, m)
			}
		}
		return len(msgs) >= count
	})
	return msgs
}

func (c *feedClient) awaitOne(txHash common.Hash) *transactionfeed.TransactionFeedMessage {
	return c.await(txHash, 1)[0]
}

// requireExactly fails unless the feed delivered each hash in want exactly that many times and
// delivered nothing else apart from ArbOS internal transactions. Call it once per client.
func (c *feedClient) requireExactly(want map[common.Hash]int) {
	env := c.env
	// A sentinel's arrival shows the feed has delivered everything sequenced before it.
	sentinel, _ := env.L2.TransferBalance("Owner", "Owner", big.NewInt(1e6))
	c.awaitOne(sentinel.Hash())

	expected := map[common.Hash]int{sentinel.Hash(): 1}
	for h, n := range want {
		expected[h] = n
	}
	got := make(map[common.Hash]int, len(expected))
	c.mu.Lock()
	for _, m := range c.received {
		h := common.HexToHash(m.Transaction.TxHash)
		if _, ok := expected[h]; !ok && isInternalTx(m) {
			continue
		}
		got[h]++
	}
	c.mu.Unlock()
	env.Equal(expected, got, "transaction feed deliveries per tx hash")
}

func isInternalTx(m *transactionfeed.TransactionFeedMessage) bool {
	raw, err := hexutil.Decode(m.Transaction.RawTx)
	return err == nil && len(raw) > 0 && raw[0] == types.ArbitrumInternalTxType
}

// blockInternalTxHash returns the hash of the ArbOS internal start tx that leads every block.
func blockInternalTxHash(env *systest.Env, blockNumber *big.Int) common.Hash {
	block, err := env.L2.Client.BlockByNumber(env.Ctx, blockNumber)
	env.Require(err)
	txs := block.Transactions()
	env.True(len(txs) > 0 && txs[0].Type() == types.ArbitrumInternalTxType, "block %v has no leading internal tx", blockNumber)
	return txs[0].Hash()
}

func requireRawTx(env *systest.Env, m *transactionfeed.TransactionFeedMessage, tx *types.Transaction) *types.Transaction {
	env.True(strings.HasPrefix(m.Transaction.RawTx, "0x"), "raw_tx missing 0x prefix: %q", m.Transaction.RawTx)
	raw, err := hexutil.Decode(m.Transaction.RawTx)
	env.Require(err, "raw_tx hex decode")
	var decoded types.Transaction
	env.Require(decoded.UnmarshalBinary(raw), "raw_tx unmarshal")
	env.Equal(tx.Hash(), decoded.Hash(), "raw_tx round-trip hash")
	return &decoded
}

func requireFeedMatchesReceipt(env *systest.Env, m *transactionfeed.TransactionFeedMessage, receipt *types.Receipt) {
	env.Equal(receipt.BlockNumber.Uint64(), m.Transaction.BlockNumber, "block of tx %v", receipt.TxHash)
	env.Equal(uint64(receipt.TransactionIndex), uint64(m.Transaction.TxIndex), "tx_index of tx %v", receipt.TxHash)
	env.Equal(receipt.Status, uint64(m.Transaction.Receipt.Status), "status of tx %v", receipt.TxHash)
}

// scheduledRetry returns the successful receipt of the retry that receipt's RedeemScheduled event
// names. The receipt already exists, because ArbOS runs a retry in the block that schedules it.
func scheduledRetry(env *systest.Env, receipt *types.Receipt) *types.Receipt {
	for _, l := range receipt.Logs {
		event, err := util.ParseRedeemScheduledLog(l)
		if err != nil {
			continue
		}
		retry, err := env.L2.Client.TransactionReceipt(env.Ctx, event.RetryTxHash)
		env.Require(err, "retry receipt %v", common.Hash(event.RetryTxHash))
		env.Equal(types.ReceiptStatusSuccessful, retry.Status, "status of retry %v", retry.TxHash)
		return retry
	}
	env.Require(fmt.Errorf("no RedeemScheduled event on the receipt of tx %v", receipt.TxHash))
	return nil
}
