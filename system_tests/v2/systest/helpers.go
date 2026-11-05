// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/arbutil"
)

// Internal tx-wait plumbing shared by the chain handles and node builders.

// ensureTxSucceeded polls until tx is mined, then runs v1's
// EnsureTxSucceeded success checks.
func ensureTxSucceeded(ctx context.Context, client *ethclient.Client, tx *types.Transaction) (*types.Receipt, error) {
	receipt, err := waitForReceipt(ctx, client, tx.Hash())
	if err != nil {
		return nil, fmt.Errorf("wait tx %s: %w", tx.Hash(), err)
	}
	// nil on success; on revert, re-runs the tx as a call to surface the reason.
	if err := arbutil.DetailTxError(ctx, client, tx, receipt); err != nil {
		return nil, fmt.Errorf("transaction %s: %w", tx.Hash(), err)
	}
	return receipt, nil
}

// IsTxIndexing reports whether err is the RPC error returned while the tx index is still catching up.
func IsTxIndexing(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "indexing is in progress")
}

func dialOptional(t testing.TB, url string) *ethclient.Client {
	t.Helper()
	if url == "" {
		return nil
	}
	c, err := ethclient.Dial(url)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	return c
}

func waitForReceipt(ctx context.Context, client *ethclient.Client, hash common.Hash) (*types.Receipt, error) {
	// Subscribe before the first read, so a block mined in between wakes the wait.
	heads, unsubscribe := subscribeHeads(ctx, client)
	defer unsubscribe()
	var receipt *types.Receipt
	err := defaultBackoff.until(ctx, func() (bool, error) {
		r, err := client.TransactionReceipt(ctx, hash)
		if errors.Is(err, ethereum.NotFound) || IsTxIndexing(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("TransactionReceipt(%s): %w", hash, err)
		}
		header, herr := client.HeaderByNumber(ctx, nil)
		if herr != nil {
			return false, fmt.Errorf("HeaderByNumber: %w", herr)
		}
		if header.Number.Cmp(r.BlockNumber) < 0 {
			return false, nil
		}
		receipt = r
		return true, nil
	}, heads)
	if err != nil {
		return nil, err
	}
	return receipt, nil
}
