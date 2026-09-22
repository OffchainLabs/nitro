// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staking

import (
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// backgroundTxInterval paces the sender below. Each transaction becomes one L2
// block, so the interval sets how fast the chain grows for the staker. Faster
// than this, a CPU-starved follower falls behind the batches it has to read.
const backgroundTxInterval = time.Second

// startBackgroundTxs sends self-transfers on L2 until the returned stop is
// called. A staker asserts only over messages it has not staked yet. Without a
// steady stream, a scenario waiting on confirmation waits forever.
func startBackgroundTxs(env *systest.Env) (stop func()) {
	const sender = "BackgroundUser"
	env.L2.Info.GenerateAccount(sender)
	env.L2.TransferBalance("Faucet", sender, big.NewInt(params.Ether))
	senderAddr := env.L2.Info.GetAddress(sender)

	done := make(chan struct{})
	stopped := make(chan struct{})
	env.Go(func() error {
		defer close(stopped)
		for {
			select {
			case <-done:
				return nil
			case <-env.Ctx.Done():
				return nil
			case <-time.After(backgroundTxInterval):
			}
			// Reading the nonce back each pass closes any gap a dropped
			// transaction left, which would otherwise stall every later one.
			nonce, err := env.L2.Client.PendingNonceAt(env.Ctx, senderAddr)
			if err != nil {
				env.Logf("background tx nonce: %v", err)
				continue
			}
			env.L2.Info.Accounts[sender].Nonce.Store(nonce)
			tx := env.L2.Info.PrepareTx(sender, sender, env.L2.Info.TransferGas, common.Big0, nil)
			if err := env.L2.Client.SendTransaction(env.Ctx, tx); err != nil {
				env.Logf("background tx %d: %v", nonce, err)
				continue
			}
			// A transaction that does not land says the chain is busy rather
			// than that the scenario is wrong. The loop keeps going either way.
			if _, err := env.L2.WaitForTx(tx, systest.DefaultTxWaitTimeout); err != nil {
				env.Logf("background tx %d: %v", nonce, err)
			}
		}
	})
	return func() {
		close(done)
		<-stopped
	}
}
