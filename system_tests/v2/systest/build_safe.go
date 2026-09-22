// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/solgen/go/contractsgen"
	"github.com/offchainlabs/nitro/solgen/go/proxiesgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
)

// deployFastConfirmSafe deploys a Safe requiring every owner's approval, for use
// as the rollup's AnyTrustFastConfirmer. Owners go in ascending order to match
// what the Safe stores, though BOLD sorts them again before it signs.
func deployFastConfirmSafe(
	t *testing.T,
	ctx context.Context,
	parentInfo *arbtest.BlockchainTestInfo,
	parentClient *ethclient.Client,
	owners []common.Address,
) common.Address {
	t.Helper()

	deployAuth := parentInfo.GetDefaultTransactOpts("RollupOwner", ctx)

	singleton, tx, _, err := contractsgen.DeploySafeL2(&deployAuth, parentClient)
	if err != nil {
		t.Fatalf("DeploySafeL2: %v", err)
	}
	if _, err := ensureTxSucceededWithin(ctx, parentClient, tx, DefaultSetupTxTimeout); err != nil {
		t.Fatalf("Safe singleton deploy tx: %v", err)
	}

	proxy, tx, _, err := proxiesgen.DeploySafeProxy(&deployAuth, parentClient, singleton)
	if err != nil {
		t.Fatalf("DeploySafeProxy: %v", err)
	}
	if _, err := ensureTxSucceededWithin(ctx, parentClient, tx, DefaultSetupTxTimeout); err != nil {
		t.Fatalf("Safe proxy deploy tx: %v", err)
	}

	safe, err := contractsgen.NewSafe(proxy, parentClient)
	if err != nil {
		t.Fatalf("NewSafe: %v", err)
	}
	sorted := slices.Clone(owners)
	slices.SortFunc(sorted, func(a, b common.Address) int { return a.Cmp(b) })
	tx, err = safe.Setup(&deployAuth, sorted, big.NewInt(int64(len(sorted))),
		common.Address{}, nil, common.Address{}, common.Address{}, big.NewInt(0), common.Address{})
	if err != nil {
		t.Fatalf("Safe Setup: %v", err)
	}
	if _, err := ensureTxSucceededWithin(ctx, parentClient, tx, DefaultSetupTxTimeout); err != nil {
		t.Fatalf("Safe setup tx: %v", err)
	}
	return proxy
}
