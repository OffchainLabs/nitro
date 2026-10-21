// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"slices"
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
	"github.com/offchainlabs/nitro/util/changefeed"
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
	return nodeFeedServer(env, env.L2)
}

func nodeFeedServer(env *systest.Env, node *systest.L2Handle) *transactionfeed.Server {
	server := node.ExecNode.TransactionFeedServer
	env.NotNil(server, "TransactionFeedServer was not constructed")
	return server
}

func dialTransactionFeed(env *systest.Env) net.Conn {
	return dialFeedServer(env, feedServer(env))
}

func dialFeedServer(env *systest.Env, server *transactionfeed.Server) net.Conn {
	conn, _, _, err := ws.Dialer{}.Dial(env.Ctx, fmt.Sprintf("ws://%s/", server.ListenerAddr()))
	env.Require(err, "dial transaction feed")
	return conn
}

func waitForFeedClients(env *systest.Env, want int32) {
	waitForServerClients(env, feedServer(env), want)
}

func waitForServerClients(env *systest.Env, server *transactionfeed.Server, want int32) {
	// The feed server signals nothing when a client connects.
	env.WaitFor(fmt.Sprintf("transaction feed to have %d client(s)", want), func() bool {
		return server.ClientCount() == want
	})
}

// feedClient records every message a transaction feed server sends it.
type feedClient struct {
	env          *systest.Env
	server       *transactionfeed.Server
	conn         net.Conn
	mu           sync.Mutex
	received     []*transactionfeed.TransactionFeedMessage
	pgaRoundEnds []*transactionfeed.PGARoundEndMessage
	order        []any
	err          error
	// appended is notified after each record and after a read error.
	appended changefeed.Feed
}

func decodeFeedMessage(data []byte) (any, error) {
	var envelope struct {
		Kind transactionfeed.MessageKind `json:"kind"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	var msg any
	switch envelope.Kind {
	case transactionfeed.MessageKindTransaction:
		msg = &transactionfeed.TransactionFeedMessage{}
	case transactionfeed.MessageKindPGARoundEnd:
		msg = &transactionfeed.PGARoundEndMessage{}
	default:
		return nil, fmt.Errorf("unknown transaction feed message kind %q", envelope.Kind)
	}
	return msg, json.Unmarshal(data, msg)
}

func openFeedClient(env *systest.Env) *feedClient {
	return openServerFeedClient(env, feedServer(env))
}

// openServerFeedClient dials server and reads it in a plain goroutine until a read fails. env.Go
// would report the error from closing the conn at the end of a scenario as a failure. The caller
// closes the client.
func openServerFeedClient(env *systest.Env, server *transactionfeed.Server) *feedClient {
	c := &feedClient{env: env, server: server, conn: dialFeedServer(env, server)}
	go func() {
		for {
			data, err := wsutil.ReadServerBinary(c.conn)
			var msg any
			if err == nil {
				msg, err = decodeFeedMessage(data)
			}
			c.mu.Lock()
			if err != nil {
				c.err = err
				c.mu.Unlock()
				c.appended.Notify()
				return
			}
			switch m := msg.(type) {
			case *transactionfeed.TransactionFeedMessage:
				c.received = append(c.received, m)
			case *transactionfeed.PGARoundEndMessage:
				c.pgaRoundEnds = append(c.pgaRoundEnds, m)
			}
			c.order = append(c.order, msg)
			c.mu.Unlock()
			c.appended.Notify()
		}
	}()
	return c
}

// startFeedClient opens the scenario's only feed client and waits for the server to register it.
func startFeedClient(env *systest.Env) *feedClient {
	return startNodeFeedClient(env, env.L2)
}

// startNodeFeedClient opens the only client of node's feed and waits for the server to register it.
func startNodeFeedClient(env *systest.Env, node *systest.L2Handle) *feedClient {
	c := openServerFeedClient(env, nodeFeedServer(env, node))
	waitForServerClients(env, c.server, 1)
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
	appended, unsubscribe := c.appended.Subscribe()
	defer unsubscribe()
	// The feed client is this test's own reader, so no named wait reads its messages.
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
	}, appended)
	return msgs
}

func (c *feedClient) awaitOne(txHash common.Hash) *transactionfeed.TransactionFeedMessage {
	return c.await(txHash, 1)[0]
}

// awaitPGARoundEnds returns the PGARoundEnds recorded for blockNumber, in arrival order, once
// there are at least count.
func (c *feedClient) awaitPGARoundEnds(blockNumber uint64, count int) []*transactionfeed.PGARoundEndMessage {
	var msgs []*transactionfeed.PGARoundEndMessage
	appended, unsubscribe := c.appended.Subscribe()
	defer unsubscribe()
	// The feed client is this test's own reader, so no named wait reads its messages.
	c.env.WaitFor(fmt.Sprintf("%d PGARoundEnd(s) for block %d", count, blockNumber), func() bool {
		c.requireNoError()
		c.mu.Lock()
		defer c.mu.Unlock()
		msgs = nil
		for _, m := range c.pgaRoundEnds {
			if m.BlockNumber == blockNumber {
				msgs = append(msgs, m)
			}
		}
		return len(msgs) >= count
	}, appended)
	return msgs
}

// requireBlockPGARounds fails unless the block's PGARoundEnds carry wantRounds as their
// pga_round, in that order, and every tx of the block precedes the PGARoundEnd of its round.
// Call it after the block's last PGARoundEnd arrived.
func (c *feedClient) requireBlockPGARounds(blockNumber uint64, wantRounds ...uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var seen []string
	var gotRounds []uint64
	var openTxRounds []uint64
	wellFormed := true
	for _, m := range c.order {
		switch m := m.(type) {
		case *transactionfeed.TransactionFeedMessage:
			if m.Transaction.BlockNumber != blockNumber {
				continue
			}
			seen = append(seen, fmt.Sprintf("tx(%d)", m.PGARound))
			openTxRounds = append(openTxRounds, m.PGARound)
		case *transactionfeed.PGARoundEndMessage:
			if m.BlockNumber != blockNumber {
				continue
			}
			seen = append(seen, fmt.Sprintf("end(%d)", m.PGARound))
			gotRounds = append(gotRounds, m.PGARound)
			for _, round := range openTxRounds {
				wellFormed = wellFormed && round == m.PGARound
			}
			openTxRounds = nil
		}
	}
	wellFormed = wellFormed && len(openTxRounds) == 0 && slices.Equal(gotRounds, wantRounds)
	c.env.True(wellFormed, "block %d feed sequence %v does not match rounds %v", blockNumber, seen, wantRounds)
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

// requireNone fails if the client received anything before a sentinel broadcast straight to its server.
func (c *feedClient) requireNone() {
	sentinel := common.HexToHash("0x5e")
	c.server.BroadcastTransaction(&transactionfeed.TransactionFeedMessage{
		Envelope: transactionfeed.Envelope{
			Version: transactionfeed.MessageV2,
			Kind:    transactionfeed.MessageKindTransaction,
		},
		Transaction: transactionfeed.IncludedTransaction{TxHash: sentinel.Hex()},
	})
	c.awaitOne(sentinel)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.env.Len(c.order, 1, "transaction feed messages besides the sentinel")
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
