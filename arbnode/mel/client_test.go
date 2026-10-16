// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// The mel transport end to end: a Go server on the namespace, the real client
// against it.
package mel_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode/mel"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/rpcclient"
)

// Pinned in nitro-reth's mel-provider tests too, so both sides agree on the bytes.
const (
	requestJSON   = `{"version":1,"blockHash":"0x1111111111111111111111111111111111111111111111111111111111111111","melConfigAddress":"0xcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcf","delayedIndices":[0,2],"batchIndices":[1]}`
	proofDataJSON = `{"Preimages":{"0":{"0x2222222222222222222222222222222222222222222222222222222222222222":"3q2+7w==","0x3333333333333333333333333333333333333333333333333333333333333333":""},"1":{"0x4444444444444444444444444444444444444444444444444444444444444444":"AQID"}}}`
)

// The request and preimages the pinned JSON holds.
var (
	pinnedRequest = mel.ProofDataRequest{
		Version:          mel.ProofDataSchemaVersion,
		BlockHash:        common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		MelConfigAddress: common.HexToAddress("0xcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcf"),
		DelayedIndices:   []uint64{0, 2},
		BatchIndices:     []uint64{1},
	}
	pinnedPreimages = daprovider.PreimagesMap{
		arbutil.Keccak256PreimageType: {
			common.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"): {0xde, 0xad, 0xbe, 0xef},
			common.HexToHash("0x3333333333333333333333333333333333333333333333333333333333333333"): {},
		},
		arbutil.Sha2_256PreimageType: {
			common.HexToHash("0x4444444444444444444444444444444444444444444444444444444444444444"): {1, 2, 3},
		},
	}
)

// queryServer serves the mel namespace. Method names must match the client's.
type queryServer struct {
	preimages daprovider.PreimagesMap
	err       error
	requests  chan mel.ProofDataRequest
}

func newQueryServer(preimages daprovider.PreimagesMap, err error) *queryServer {
	return &queryServer{preimages: preimages, err: err, requests: make(chan mel.ProofDataRequest, 1)}
}

func (s *queryServer) GetSupportedSchemaVersions(ctx context.Context) ([]uint64, error) {
	return []uint64{mel.ProofDataSchemaVersion}, s.err
}

func (s *queryServer) GetProofData(ctx context.Context, req mel.ProofDataRequest) (*daprovider.PreimagesResult, error) {
	s.requests <- req
	if s.err != nil {
		return nil, s.err
	}
	return &daprovider.PreimagesResult{Preimages: s.preimages}, nil
}

// startRPC registers namespace->service pairs on an in-process HTTP RPC server and returns its URL.
func startRPC(t *testing.T, services map[string]interface{}) string {
	t.Helper()
	srv := rpc.NewServer()
	for namespace, service := range services {
		require.NoError(t, srv.RegisterName(namespace, service))
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts.URL
}

func startServer(t *testing.T, srv *queryServer) string {
	t.Helper()
	return startRPC(t, map[string]interface{}{mel.RPCNamespace: srv})
}

func clientConfigFetcher(url string) rpcclient.ClientConfigFetcher {
	cfg := &rpcclient.ClientConfig{URL: url, Timeout: 5 * time.Second}
	return func() *rpcclient.ClientConfig { return cfg }
}

func startQueryClient(t *testing.T, url string) (*mel.Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := mel.NewClient(clientConfigFetcher(url), nil)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.StopAndWait)
	return client, ctx
}

func TestProofDataWireFormatMatchesTheRustProvider(t *testing.T) {
	encoded, err := json.Marshal(pinnedRequest)
	require.NoError(t, err)
	require.Equal(t, requestJSON, string(encoded))

	var decoded daprovider.PreimagesResult
	require.NoError(t, json.Unmarshal([]byte(proofDataJSON), &decoded))
	require.Equal(t, pinnedPreimages, decoded.Preimages)
	// The provider writes exactly what Go would.
	encoded, err = json.Marshal(daprovider.PreimagesResult{Preimages: pinnedPreimages})
	require.NoError(t, err)
	require.Equal(t, proofDataJSON, string(encoded))
}

func TestClient_GetProofData_ReturnsTheProvidersPreimages(t *testing.T) {
	srv := newQueryServer(pinnedPreimages, nil)
	client, ctx := startQueryClient(t, startServer(t, srv))

	preimages, err := client.GetProofData(ctx, pinnedRequest)
	require.NoError(t, err)
	require.Equal(t, pinnedPreimages, preimages)
	require.Equal(t, pinnedRequest, <-srv.requests)
}

func TestClient_GetProofData_ReinflatesUnsupportedSchemaVersion(t *testing.T) {
	srv := newQueryServer(nil, errors.New("unsupported proof data schema version 0, supported: [1]"))
	client, ctx := startQueryClient(t, startServer(t, srv))

	_, err := client.GetProofData(ctx, mel.ProofDataRequest{})
	require.ErrorIs(t, err, mel.ErrUnsupportedSchemaVersion)
}

func TestClient_GetProofData_PassesThroughUnrecognizedErrors(t *testing.T) {
	srv := newQueryServer(nil, errors.New("parent chain has no block 0x99"))
	client, ctx := startQueryClient(t, startServer(t, srv))

	_, err := client.GetProofData(ctx, pinnedRequest)
	require.Error(t, err)
	require.NotErrorIs(t, err, mel.ErrUnsupportedSchemaVersion)
	require.ErrorContains(t, err, "parent chain has no block 0x99")
}

func TestClient_SupportedSchemaVersions(t *testing.T) {
	client, ctx := startQueryClient(t, startServer(t, newQueryServer(nil, nil)))

	versions, err := client.SupportedSchemaVersions(ctx)
	require.NoError(t, err)
	require.Equal(t, []uint64{mel.ProofDataSchemaVersion}, versions)
}
