// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package sequencer

import (
	"context"
	"errors"
	"time"

	"github.com/ethereum/go-ethereum/arbitrum_types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

const (
	conditionalCap                  = 2
	conditionalCapRejectionDeadline = time.Second
)

func init() {
	systest.Test(testRunSequencerConditionalCap, noBatchPoster, systest.WithoutChainOwner(),
		systest.WithNodeConfig(func(cfg *systest.NodeConfig, _ *systest.Env) {
			cfg.Exec.TxPreChecker.MaxPendingConditionalTxs = conditionalCap
		}))
	systest.Test(testRunPrecheckerConditionalCap, noBatchPoster, systest.WithoutChainOwner(), systest.WithRPCEndpoints(),
		systest.WithL1(), systest.WithFollower(systest.Config(func(cfg *systest.NodeConfig, env *systest.Env) {
			cfg.Exec.ForwardingTarget = env.L2.HTTPEndpoint()
			cfg.Exec.TxPreChecker.MaxPendingConditionalTxs = conditionalCap
		})))
}

func testRunSequencerConditionalCap(env *systest.Env) { testConditionalCap(env, env.L2) }

func testRunPrecheckerConditionalCap(env *systest.Env) { testConditionalCap(env, env.Follower()) }

func testConditionalCap(env *systest.Env, target *systest.L2Handle) {
	env.L2.Info.GenerateAccount("User")
	prepare := func() *types.Transaction {
		return env.L2.Info.PrepareTx("Owner", "User", env.L2.Info.TransferGas, common.Big1, nil)
	}
	var held []*types.Transaction
	for range conditionalCap {
		held = append(held, prepare())
	}
	plain := prepare()
	rejected := prepare()
	options := &arbitrum_types.ConditionalOptions{}
	send := func(ctx context.Context, tx *types.Transaction) error {
		data, err := tx.MarshalBinary()
		if err != nil {
			return err
		}
		return target.Client.Client().CallContext(ctx, nil, "eth_sendRawTransactionConditional", hexutil.Encode(data), options)
	}

	env.L2.Internals().Exec.Pause()
	g := env.Group()
	for _, tx := range held {
		g.Go(func(ctx context.Context) error { return send(ctx, tx) })
	}
	env.L2.WaitForSequencerQueue(conditionalCap)

	start := time.Now()
	err := send(env.Ctx, rejected)
	elapsed := time.Since(start)
	var want rpc.Error
	env.True(errors.As(gethexec.ErrTooManyPendingConditionalTxs, &want), "ErrTooManyPendingConditionalTxs does not carry an rpc error code")
	var answer rpc.Error
	env.True(errors.As(err, &answer), "cap rejection is not an rpc error: %v", err)
	env.Equal(want.ErrorCode(), answer.ErrorCode(), "cap rejection code")
	env.Equal(want.Error(), answer.Error(), "cap rejection message")
	env.True(elapsed <= conditionalCapRejectionDeadline,
		"the cap took %v to reject, past the %v deadline", elapsed, conditionalCapRejectionDeadline)

	g.Go(func(ctx context.Context) error { return target.Client.SendTransaction(ctx, plain) })
	env.L2.WaitForSequencerQueue(conditionalCap + 1)

	env.L2.Internals().Exec.Activate()
	g.Wait()
	for _, tx := range held {
		env.L2.Succeeds(tx, nil)
	}
	env.L2.Succeeds(plain, nil)
	env.L2.RequireNoReceipt(rejected)
}
