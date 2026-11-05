// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbstate"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/daprovider/anytrust"
)

func TestFollowerReadsDABatches(t *testing.T) {
	isCertificate := map[DAMode]func(byte) bool{
		DAAnyTrust:    daprovider.IsAnyTrustMessageHeaderByte,
		DAReferenceDA: daprovider.IsDACertificateMessageHeaderByte,
	}
	for mode, isCert := range isCertificate {
		t.Run(string(mode), func(t *testing.T) {
			amount := big.NewInt(1e12)
			runOne(t, preBuildItem(func(env *Env) {
				env.L2.Info.GenerateAccount("User2")
				env.L2.TransferBalance("Owner", "User2", amount)
				env.WaitForFollowersSync()
				follower := env.Follower()
				env.EqualBig(amount, follower.BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")

				batch, _, err := follower.consensus.InboxReader.GetSequencerMessageBytes(env.Ctx, 1)
				env.Require(err, "read batch 1")
				env.True(len(batch) > arbstate.SequencerMessageHeaderSize && isCert(batch[arbstate.SequencerMessageHeaderSize]),
					"batch 1 isn't a %s certificate", mode)
			}, WithDA(mode), WithFollower()))
		})
	}
}

func TestAnyTrustWriterFollowsTheFinalBatchPosterSetting(t *testing.T) {
	noPoster := Config(func(c *NodeConfig, _ *Env) { c.Node.BatchPoster.Enable = false })
	runOne(t, preBuildItem(func(env *Env) {
		env.L2.Info.GenerateAccount("User2")
		env.L2.TransferBalance("Owner", "User2", big.NewInt(1e12))
		env.L2.Restart(RestartWithNodeConfig(func(c *arbnode.Config) { c.BatchPoster.Enable = true }))
		env.L2.WaitForBatchCount(2)
		batch, _, err := env.L2.consensus.InboxReader.GetSequencerMessageBytes(env.Ctx, 1)
		env.Require(err, "read batch 1")
		env.True(daprovider.IsAnyTrustMessageHeaderByte(batch[arbstate.SequencerMessageHeaderSize]), "batch 1 isn't an AnyTrust certificate")
	}, WithDA(DAAnyTrust), WithRestartableNode(), WithSequencer(noPoster)))
}

func TestMatrixDACellsRegisterTheirBackend(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	MatrixDA(DAOnchain, DAAnyTrust, DAReferenceDA)(b)
	for _, cell := range expandMatrix(b, scheduleParams{}) {
		anyTrust := cell.Spec.DA == DAAnyTrust
		if got := chainConfigFor(t, cell.Spec, cell.overrides).ArbitrumChainParams.DataAvailabilityCommittee; got != anyTrust {
			t.Errorf("%s: DataAvailabilityCommittee = %v, want %v", cell.Spec.Name, got, anyTrust)
		}
		for mode, backend := range map[DAMode]preBuilder{DAAnyTrust: anyTrustCommittee, DAReferenceDA: referenceDAProvider} {
			if got, want := slices.Contains(cell.overrides.preBuilds, backend), cell.Spec.DA == mode; got != want {
				t.Errorf("%s: %s pre-build registered = %v, want %v", cell.Spec.Name, mode, got, want)
			}
		}
		env := &Env{t: t, preBuilt: map[any]any{anyTrustCommittee: &anyTrustServer{restURL: "http://rest"}, referenceDAProvider: "http://dap"}}
		c := arbnode.ConfigDefaultL1Test()
		for _, f := range cell.overrides.NodeConfig {
			f(&NodeConfig{Node: c}, env)
		}
		if got := c.DA.AnyTrust.Enable; got != anyTrust {
			t.Errorf("%s: DA.AnyTrust.Enable = %v, want %v", cell.Spec.Name, got, anyTrust)
		}
		if got, want := c.DA.ExternalProvider.Enable, cell.Spec.DA == DAReferenceDA; got != want {
			t.Errorf("%s: DA.ExternalProvider.Enable = %v, want %v", cell.Spec.Name, got, want)
		}
	}
}

func TestAnyTrustConfigureKeepsHookSettings(t *testing.T) {
	server := &anyTrustServer{backend: anytrust.BackendConfig{URL: "http://rpc"}, restURL: "http://rest"}
	c := arbnode.ConfigDefaultL1Test()
	c.DA.AnyTrust.RestAggregator.WaitBeforeTryNext = time.Minute
	c.DA.AnyTrust.RPCAggregator.RPCClient.RPC.Timeout = time.Minute
	server.configure(c)
	if got := c.DA.AnyTrust.RestAggregator.WaitBeforeTryNext; got != time.Minute {
		t.Errorf("RestAggregator.WaitBeforeTryNext = %v, want the hook's 1m", got)
	}
	if got := c.DA.AnyTrust.RPCAggregator.RPCClient.RPC.Timeout; got != time.Minute {
		t.Errorf("RPCAggregator.RPCClient.RPC.Timeout = %v, want the hook's 1m", got)
	}
	if !slices.Equal(c.DA.AnyTrust.RestAggregator.Urls, []string{"http://rest"}) {
		t.Errorf("RestAggregator.Urls = %v", c.DA.AnyTrust.RestAggregator.Urls)
	}
	if got := c.DA.AnyTrust.RPCAggregator.Backends; len(got) != 1 || got[0] != server.backend {
		t.Errorf("RPCAggregator.Backends = %v", got)
	}
}
