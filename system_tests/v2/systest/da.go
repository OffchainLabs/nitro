// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/blsSignatures"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/daprovider/anytrust"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/daprovider/data_streaming"
	"github.com/offchainlabs/nitro/solgen/go/bridgegen"
	"github.com/offchainlabs/nitro/solgen/go/upgrade_executorgen"
	"github.com/offchainlabs/nitro/util/containers"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

// applyDA pins m on b and registers m's backend. The backend's chain-config mutator and pre-build
// reach every L2 node and no L3 node.
func applyDA(b *builder, m DAMode) {
	b.da = containers.Some(m)
	switch m {
	case DAAnyTrust:
		b.chainConfigOverrides = append(b.chainConfigOverrides, func(c *params.ChainConfig) {
			c.ArbitrumChainParams.DataAvailabilityCommittee = true
		})
		WithPreBuild(anyTrustCommittee)(b)
	case DAReferenceDA:
		WithPreBuild(referenceDAProvider)(b)
	}
}

// anyTrustCommittee is WithDA(DAAnyTrust)'s backend. A node whose batch poster is on also stores
// batches through it.
var anyTrustCommittee = NewPreBuild(func(s *PreBuildEnv) *anyTrustServer {
	server := startAnyTrustServer(s.T, s.Ctx, s.L1)
	s.NodeConfig(func(c *arbnode.Config) { server.configure(c, c.BatchPoster.Enable) })
	return server
})

// anyTrustServer is a one-member AnyTrust committee whose keyset the sequencer inbox accepts.
type anyTrustServer struct {
	backend anytrust.BackendConfig
	restURL string
}

// startAnyTrustServer starts a committee member and authorizes its keyset on l1 before any node
// boots. Its servers run on t.Context(), which outlives the nodes.
func startAnyTrustServer(t testing.TB, ctx context.Context, l1 *L1Handle) *anyTrustServer {
	t.Helper()
	serverCtx := t.Context()
	keyDir := t.TempDir()
	pubkey, _, err := anytrust.GenerateAndStoreKeys(keyDir)
	if err != nil {
		t.Fatalf("AnyTrust keys: %v", err)
	}
	config := anytrust.DefaultConfig
	config.Enable = true
	config.Key = anytrust.KeyConfig{KeyDir: keyDir}
	config.LocalFileStorage = anytrust.DefaultLocalFileStorageConfig
	config.LocalFileStorage.Enable = true
	config.LocalFileStorage.DataDir = t.TempDir()

	storage, lifecycle, err := anytrust.CreatePersistentStorageService(serverCtx, &config)
	if err != nil {
		t.Fatalf("AnyTrust storage: %v", err)
	}
	t.Cleanup(func() { lifecycle.StopAndWaitUntil(time.Second) })
	seqInbox, err := bridgegen.NewSequencerInboxCaller(l1.rollup.SequencerInbox, l1.Client)
	if err != nil {
		t.Fatalf("bind sequencer inbox: %v", err)
	}
	writer, err := anytrust.NewSignAfterStoreWriter(serverCtx, config, storage)
	if err != nil {
		t.Fatalf("AnyTrust writer: %v", err)
	}
	verifier, err := anytrust.NewSignatureVerifierWithSeqInboxCaller(seqInbox, "")
	if err != nil {
		t.Fatalf("AnyTrust signature verifier: %v", err)
	}

	rpcListener := listenLocal(t)
	rpcServer, err := anytrust.StartRPCServerOnListener(serverCtx, rpcListener, genericconf.HTTPServerTimeoutConfigDefault,
		genericconf.HTTPServerBodyLimitDefault, storage, writer, storage, verifier)
	if err != nil {
		t.Fatalf("AnyTrust RPC server: %v", err)
	}
	t.Cleanup(func() { _ = rpcServer.Close() })
	restListener := listenLocal(t)
	restServer, err := anytrust.NewRestfulServerOnListener(restListener, genericconf.HTTPServerTimeoutConfigDefault, storage, storage)
	if err != nil {
		t.Fatalf("AnyTrust REST server: %v", err)
	}
	t.Cleanup(func() { _ = restServer.Shutdown() })

	authorizeKeyset(t, ctx, l1, pubkey)
	return &anyTrustServer{
		backend: anytrust.BackendConfig{
			URL:    "http://" + rpcListener.Addr().String(),
			Pubkey: base64.StdEncoding.EncodeToString(blsSignatures.PublicKeyToBytes(*pubkey)),
		},
		restURL: "http://" + restListener.Addr().String(),
	}
}

func listenLocal(t testing.TB) net.Listener {
	t.Helper()
	l, err := testhelpers.FreeTCPPortListener()
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// authorizeKeyset makes pubkey's one-member keyset valid on l1's sequencer inbox. It returns once
// eth_getLogs serves the SetValidKeyset event, which nodes read the keyset from.
func authorizeKeyset(t testing.TB, ctx context.Context, l1 *L1Handle, pubkey *blsSignatures.PublicKey) {
	t.Helper()
	keyset := &anytrustutil.DataAvailabilityKeyset{AssumedHonest: 1, PubKeys: []blsSignatures.PublicKey{*pubkey}}
	var buf bytes.Buffer
	if err := keyset.Serialize(&buf); err != nil {
		t.Fatalf("serialize keyset: %v", err)
	}
	seqInboxABI, err := bridgegen.SequencerInboxMetaData.GetAbi()
	if err != nil {
		t.Fatalf("sequencer inbox ABI: %v", err)
	}
	calldata, err := seqInboxABI.Pack("setValidKeyset", buf.Bytes())
	if err != nil {
		t.Fatalf("pack setValidKeyset: %v", err)
	}
	executor, err := upgrade_executorgen.NewUpgradeExecutor(l1.rollup.UpgradeExecutor, l1.Client)
	if err != nil {
		t.Fatalf("bind upgrade executor: %v", err)
	}
	opts := l1.TransactOpts("RollupOwner")
	receipt := l1.Succeeds(executor.ExecuteCall(&opts, l1.rollup.SequencerInbox, calldata))

	seqInbox, err := bridgegen.NewSequencerInboxFilterer(l1.rollup.SequencerInbox, l1.Client)
	if err != nil {
		t.Fatalf("bind sequencer inbox: %v", err)
	}
	keysetHash, err := keyset.Hash()
	if err != nil {
		t.Fatalf("keyset hash: %v", err)
	}
	block := receipt.BlockNumber.Uint64()
	// The parent chain's log index can trail its head. A failed query is retried.
	var lastErr error
	err = defaultBackoff.until(ctx, func() (bool, error) {
		it, err := seqInbox.FilterSetValidKeyset(&bind.FilterOpts{Start: block, End: &block, Context: ctx}, [][32]byte{keysetHash})
		if err != nil {
			lastErr = err
			return false, nil
		}
		defer it.Close()
		if it.Next() {
			return true, nil
		}
		lastErr = it.Error()
		return false, nil
	})
	if err != nil {
		t.Fatalf("waiting for the SetValidKeyset log: %v (last query error: %v)", err, lastErr)
	}
}

// configure points c's reader at the REST server. When posts is set, configure also points c's
// writer at the RPC server.
func (s *anyTrustServer) configure(c *arbnode.Config, posts bool) {
	c.DA.AnyTrust.Enable = true
	c.DA.AnyTrust.RestAggregator = anytrust.DefaultRestfulClientAggregatorConfig
	c.DA.AnyTrust.RestAggregator.Enable = true
	c.DA.AnyTrust.RestAggregator.Urls = []string{s.restURL}
	if !posts {
		return
	}
	rpc := rpcclient.DefaultClientConfig
	rpc.URL = s.backend.URL
	// A short timeout fails a misconfigured store fast instead of at the scenario deadline.
	rpc.Timeout = 2 * time.Second
	c.DA.AnyTrust.RPCAggregator = anytrust.AggregatorConfig{
		Enable:        true,
		AssumedHonest: 1,
		Backends:      anytrust.BackendConfigList{s.backend},
		RPCClient: anytrust.RPCClientConfig{
			EnableChunkedStore: true,
			DataStream:         data_streaming.TestDataStreamerConfig(anytrust.DefaultDataStreamRpcMethods),
			RPC:                rpc,
		},
	}
}
