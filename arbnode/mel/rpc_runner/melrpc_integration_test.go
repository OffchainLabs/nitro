// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

// Package melrpcrunner_test covers the meldataprovider transport end to end: a Go server on
// the namespace, the real client against it.
//
// TODO(NIT-5724): the proof-data API replaces getProofData's stub. Extend this harness rather
// than rebuilding it.
package melrpcrunner_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/arbnode/mel"
	melrpcclient "github.com/offchainlabs/nitro/arbnode/mel/rpc_runner/rpc_client"
	"github.com/offchainlabs/nitro/util/rpcclient"
)

// queryServer serves the meldataprovider namespace. Method names must match the client's.
type queryServer struct{ err error }

func (s *queryServer) GetProofData(ctx context.Context) error { return s.err }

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

func startQueryClient(t *testing.T, url string) (*melrpcclient.Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	client := melrpcclient.NewClient(clientConfigFetcher(url), nil, nil)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(client.StopAndWait)
	return client, ctx
}

func TestClient_GetProofData_ReinflatesNotSupportedSentinel(t *testing.T) {
	url := startServer(t, &queryServer{err: errors.New("getProofData not yet supported")})
	client, ctx := startQueryClient(t, url)

	err := client.GetProofData(ctx)
	require.ErrorIs(t, err, melrpcclient.ErrProofDataNotSupported)
}

func TestClient_GetProofData_ReturnsNilWhenServerSucceeds(t *testing.T) {
	url := startServer(t, &queryServer{err: nil})
	client, ctx := startQueryClient(t, url)

	require.NoError(t, client.GetProofData(ctx))
}

func TestClient_GetProofData_PassesThroughUnrecognizedErrors(t *testing.T) {
	url := startServer(t, &queryServer{err: errors.New("provider unreachable")})
	client, ctx := startQueryClient(t, url)

	err := client.GetProofData(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, melrpcclient.ErrProofDataNotSupported)
	require.ErrorContains(t, err, "provider unreachable")
}
