// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package forwarder

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/offchainlabs/nitro/cmd/filtering-report/signer"
	"github.com/offchainlabs/nitro/cmd/filtering-report/signer/signertest"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/util/sqsclient"
)

type MockExternalEndpoint struct {
	server       *httptest.Server
	reports      chan *addressfilter.FilteredTxReport
	requestCount atomic.Int64
}

func NewMockExternalEndpoint(t testing.TB, verifier *signertest.Verifier) *MockExternalEndpoint {
	t.Helper()
	m := &MockExternalEndpoint{
		reports: make(chan *addressfilter.FilteredTxReport, 100),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.requestCount.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if err := verifier.VerifyHTTPRequest(r, body); err != nil {
			t.Errorf("verifier rejected signed request: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var report addressfilter.FilteredTxReport
		if err := json.Unmarshal(body, &report); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.reports <- &report
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() { m.server.Close() })
	return m
}

func (m *MockExternalEndpoint) NextReport(t testing.TB) *addressfilter.FilteredTxReport {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := m.NextReportContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (m *MockExternalEndpoint) NextReportContext(ctx context.Context) (*addressfilter.FilteredTxReport, error) {
	select {
	case r := <-m.reports:
		return r, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for report: %w", ctx.Err())
	}
}

func (m *MockExternalEndpoint) URL() string {
	return m.server.URL
}

func (m *MockExternalEndpoint) ReceivedCount() int {
	return int(m.requestCount.Load())
}

func (m *MockExternalEndpoint) AssertNoReport(t testing.TB, within time.Duration) {
	t.Helper()
	if err := m.NoReport(context.Background(), within); err != nil {
		t.Fatal(err)
	}
}

func (m *MockExternalEndpoint) NoReport(ctx context.Context, within time.Duration) error {
	select {
	case r := <-m.reports:
		return fmt.Errorf("unexpected report: %s", r.TxHash.Hex())
	case <-time.After(within):
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for no report: %w", ctx.Err())
	}
}

func NewTestForwarder(t testing.TB, queueClient sqsclient.QueueClient, poisonQueueClient sqsclient.QueueClient, endpointURL string, sgn *signer.Signer) *Forwarder {
	t.Helper()
	config := &Config{
		Workers:            1,
		PollInterval:       10 * time.Millisecond,
		SQSWaitTimeSeconds: DefaultConfig.SQSWaitTimeSeconds,
		ExternalEndpoint: genericconf.HTTPClientConfig{
			URL:     endpointURL,
			Timeout: genericconf.HTTPClientConfigDefault.Timeout,
		},
		ExternalEndpointRetryableErrorSlowdown: DefaultExternalEndpointRetryableErrorSlowdownConfig,
	}
	return New(config, queueClient, poisonQueueClient, sgn)
}
