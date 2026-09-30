// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/solgen/go/contractsgen"
	"github.com/offchainlabs/nitro/solgen/go/proxiesgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
)

// deployFastConfirmSafe deploys a Safe requiring every owner's approval, for use
// as the rollup's AnyTrustFastConfirmer.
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
	tx, err = safe.Setup(&deployAuth, owners, big.NewInt(int64(len(owners))),
		common.Address{}, nil, common.Address{}, common.Address{}, big.NewInt(0), common.Address{})
	if err != nil {
		t.Fatalf("Safe Setup: %v", err)
	}
	if _, err := ensureTxSucceededWithin(ctx, parentClient, tx, DefaultSetupTxTimeout); err != nil {
		t.Fatalf("Safe setup tx: %v", err)
	}
	return proxy
}
