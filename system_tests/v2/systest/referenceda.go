// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/daprovider/data_streaming"
	"github.com/offchainlabs/nitro/daprovider/referenceda"
	dapserver "github.com/offchainlabs/nitro/daprovider/server"
	"github.com/offchainlabs/nitro/solgen/go/localgen"
	"github.com/offchainlabs/nitro/solgen/go/ospgen"
	arbtest "github.com/offchainlabs/nitro/system_tests"
	"github.com/offchainlabs/nitro/util/signature"
)

// referenceDAProvider is WithDA(DAReferenceDA)'s backend. arbnode stores batches through it only on
// a node whose batch poster is on.
var referenceDAProvider = NewPreBuild(func(s *PreBuildEnv) string {
	url := startReferenceDAProvider(s.T, s.L1)
	s.NodeConfig(func(c *arbnode.Config) {
		c.DA.ExternalProvider.Enable = true
		c.DA.ExternalProvider.RPC.URL = url
		c.DA.ExternalProvider.WithWriter = true
	})
	return url
})

// startReferenceDAProvider serves certificates the sequencer signs and returns the server's URL.
// The server runs on t.Context(), which outlives the nodes.
func startReferenceDAProvider(t testing.TB, l1 *L1Handle) string {
	t.Helper()
	validator := l1.Info.GetAddress("ReferenceDAProofValidator")
	signer := signature.DataSignerFromPrivateKey(l1.Info.GetInfoWithPrivKey("Sequencer").PrivateKey)
	cfg := dapserver.DefaultServerConfig
	cfg.Addr = "127.0.0.1"
	cfg.Port = 0
	cfg.EnableDAWriter = true
	// Every run in the binary shares this store, which keys each payload by its hash.
	storage := referenceda.GetInMemoryStorage()
	server, err := dapserver.NewServerWithDAPProvider(t.Context(), &cfg,
		referenceda.NewReader(storage, l1.Client, validator),
		referenceda.NewWriter(signer, referenceda.DefaultConfig.MaxBatchSize),
		referenceda.NewValidator(l1.Client, validator),
		[]byte{daprovider.DACertificateMessageHeaderFlag}, data_streaming.PayloadCommitmentVerifier())
	if err != nil {
		t.Fatalf("ReferenceDA provider: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server.Addr
}

// deployReferenceDAContracts deploys a proof validator that trusts the sequencer's signature, and a
// one-step prover entry that proves through the validator. It returns the entry's address.
func deployReferenceDAContracts(t *testing.T, ctx context.Context, parentInfo *arbtest.BlockchainTestInfo, parentClient *ethclient.Client) common.Address {
	t.Helper()
	opts := parentInfo.GetDefaultTransactOpts("RollupOwner", ctx)
	validator, tx, _, err := localgen.DeployReferenceDAProofValidator(&opts, parentClient, []common.Address{parentInfo.GetAddress("Sequencer")})
	requireDeployed(t, ctx, parentClient, "ReferenceDAProofValidator", tx, err)
	parentInfo.SetContract("ReferenceDAProofValidator", validator)

	hostIo, tx, _, err := ospgen.DeployOneStepProverHostIo(&opts, parentClient, validator)
	requireDeployed(t, ctx, parentClient, "OneStepProverHostIo", tx, err)
	prover0, tx, _, err := ospgen.DeployOneStepProver0(&opts, parentClient)
	requireDeployed(t, ctx, parentClient, "OneStepProver0", tx, err)
	memory, tx, _, err := ospgen.DeployOneStepProverMemory(&opts, parentClient)
	requireDeployed(t, ctx, parentClient, "OneStepProverMemory", tx, err)
	math, tx, _, err := ospgen.DeployOneStepProverMath(&opts, parentClient)
	requireDeployed(t, ctx, parentClient, "OneStepProverMath", tx, err)
	entry, tx, _, err := ospgen.DeployOneStepProofEntry(&opts, parentClient, prover0, memory, math, hostIo)
	requireDeployed(t, ctx, parentClient, "OneStepProofEntry", tx, err)
	return entry
}

func requireDeployed(t *testing.T, ctx context.Context, client *ethclient.Client, name string, tx *types.Transaction, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("deploy %s: %v", name, err)
	}
	if _, err := ensureTxSucceededWithin(ctx, client, tx, DefaultSetupTxTimeout); err != nil {
		t.Fatalf("%s deploy tx: %v", name, err)
	}
}
