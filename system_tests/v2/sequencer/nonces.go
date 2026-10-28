// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"errors"
	"math/big"
	"math/rand"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	nonceFailureExpiry = time.Second
	rejectionDeadline  = nonceFailureExpiry + 5*time.Second
	queueFullCacheSize = 5
)

func init() {
	systest.Test(testRunSequencerParallelNonces, systest.WithoutChainOwner(),
		systest.WithDBEngine(systest.DBEnginePebble),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.Sequencer.NonceFailureCacheExpiry = time.Minute }))
	systest.Test(testRunSequencerNonceTooHigh, systest.WithoutChainOwner(),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) { cfg.Sequencer.NonceFailureCacheExpiry = nonceFailureExpiry }))
	// With the nonce cache disabled, PreTxFilter reads the nonce from the state directly.
	systest.Test(testRunSequencerParallelNonces, systest.Named("SequencerParallelNoncesWithoutNonceCache"),
		systest.WithoutChainOwner(), systest.WithDBEngine(systest.DBEnginePebble),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) {
			cfg.Sequencer.NonceCacheSize = 0
			cfg.Sequencer.NonceFailureCacheExpiry = time.Minute
		}))
	systest.Test(testRunSequencerNonceTooHigh, systest.Named("SequencerNonceTooHighWithoutNonceCache"),
		systest.WithoutChainOwner(),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) {
			cfg.Sequencer.NonceCacheSize = 0
			cfg.Sequencer.NonceFailureCacheExpiry = nonceFailureExpiry
		}))
	systest.Test(testRunSequencerNonceTooHighQueueFull, systest.WithoutChainOwner(),
		systest.WithExecConfigOverride(func(cfg *gethexec.Config) {
			cfg.Sequencer.NonceFailureCacheSize = queueFullCacheSize
			cfg.Sequencer.NonceFailureCacheExpiry = time.Minute
		}))
	// Set-code transactions exist from ArbOS 40 on.
	systest.Test(testRunSequencerSelfSponsoredSetCodeNonce, systest.MinArbOS(params.ArbosVersion_40))
}

func testRunSequencerParallelNonces(env *systest.Env) {
	env.L2.Info.GenerateAccount("Destination")

	for range 10 {
		env.Go(func() error {
			for range 10 {
				tx := env.L2.Info.PrepareTx("Owner", "Destination", env.L2.Info.TransferGas, common.Big1, nil)
				// Sleep a random amount of time up to 20 milliseconds
				time.Sleep(time.Millisecond * time.Duration(rand.Intn(20))) //nolint:forbidigo // jitter so the senders interleave
				if err := env.L2.Client.SendTransaction(env.Ctx, tx); err != nil {
					return err
				}
			}
			return nil
		})
	}

	addr := env.L2.Info.GetAddress("Destination")
	env.WaitFor("destination balance to reach 100", func() bool {
		return env.L2.BalanceAt(addr).Cmp(big.NewInt(100)) == 0
	})
}

func testRunSequencerNonceTooHigh(env *systest.Env) {
	env.L2.Info.GetInfoWithPrivKey("Owner").Nonce.Add(1)

	before := time.Now()
	tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
	err := env.L2.Client.SendTransaction(env.Ctx, tx)
	elapsed := time.Since(before)

	env.ErrorContains(err, core.ErrNonceTooHigh.Error())
	env.True(elapsed <= rejectionDeadline,
		"sequencer took %v to reject a nonce-too-high transaction, past the %v deadline", elapsed, rejectionDeadline)
}

func testRunSequencerNonceTooHighQueueFull(env *systest.Env) {
	const count = 15

	var rejected atomic.Uint64
	for range count {
		env.L2.Info.GetInfoWithPrivKey("Owner").Nonce.Add(1)
		tx := env.L2.Info.PrepareTx("Owner", "Owner", env.L2.Info.TransferGas, common.Big0, nil)
		env.Go(func() error {
			if err := env.L2.Client.SendTransaction(env.Ctx, tx); err == nil {
				return errors.New("no error when nonce was too high")
			}
			rejected.Add(1)
			return nil
		})
	}

	overflowed := uint64(count - queueFullCacheSize)
	seq := env.L2.ExecNode.Sequencer
	env.WaitFor("overflow rejections and parked transactions", func() bool {
		return rejected.Load() == overflowed && seq.NonceFailureCount() == queueFullCacheSize
	})
}

func testRunSequencerSelfSponsoredSetCodeNonce(env *systest.Env) {
	info := env.L2.Info
	info.GenerateAccount("User")
	env.L2.TransferBalance("Owner", "User", big.NewInt(1e18))

	user := info.GetInfoWithPrivKey("User")
	chainID := uint256.MustFromBig(env.L2.ChainID())

	// A self-sponsored authorization advances the sender's nonce a second time,
	// after the transaction itself already advanced it, so the authorization
	// nonce is the transaction nonce plus one and the account nonce advances by
	// two in total.
	txNonce := user.Nonce.Add(2) - 2
	codeAuth, err := types.SignSetCode(user.PrivateKey, types.SetCodeAuthorization{
		ChainID: *chainID,
		Address: info.GetAddress("Owner"),
		Nonce:   txNonce + 1,
	})
	env.Require(err, "SignSetCode")

	setCodeTx := info.SignTxAs("User", &types.SetCodeTx{
		ChainID:   chainID,
		Nonce:     txNonce,
		GasTipCap: uint256.MustFromBig(info.GasPrice),
		GasFeeCap: uint256.MustFromBig(info.GasPrice),
		Gas:       info.TransferGas + 100_000,
		To:        info.GetAddress("Owner"),
		Value:     uint256.NewInt(0),
		AuthList:  []types.SetCodeAuthorization{codeAuth},
	})
	transferTx := info.PrepareTx("User", "Owner", info.TransferGas, common.Big1, nil)

	block, errs := env.L2.SequenceInOneBlock(setCodeTx, transferTx)
	for i, err := range errs {
		env.Require(err, "sequencing tx %d", i)
	}
	for _, tx := range []*types.Transaction{setCodeTx, transferTx} {
		env.Equal(block.NumberU64(), env.L2.Succeeds(tx, nil).BlockNumber.Uint64(), "block of tx %s", tx.Hash())
	}

	nonce, err := env.L2.Client.NonceAt(env.Ctx, user.Address, nil)
	env.Require(err, "NonceAt")
	env.Equal(txNonce+3, nonce, "User nonce")
}
