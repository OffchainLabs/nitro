// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbnode

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/util/headerreader"
	"github.com/offchainlabs/nitro/util/testhelpers"
)

func TestConsensusExecutionSyncer_PushFinalityData_LogsMsgCountErrors(t *testing.T) {
	errFetch := errors.New("parent chain unavailable")

	tests := []struct {
		name         string
		safeErr      error
		finalizedErr error
		wantMsg      string
		wantLevel    slog.Level
		wantScenario string
	}{
		{
			name:         "safe count error",
			safeErr:      errFetch,
			wantMsg:      "Error getting finality msg count",
			wantLevel:    log.LevelWarn,
			wantScenario: "safe",
		},
		{
			name:         "finalized count error",
			finalizedErr: errFetch,
			wantMsg:      "Error getting finality msg count",
			wantLevel:    log.LevelWarn,
			wantScenario: "finalized",
		},
		{
			name:      "finality not supported",
			safeErr:   headerreader.ErrBlockNumberNotSupported,
			wantMsg:   "Finality not supported",
			wantLevel: log.LevelDebug,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logHandler := testhelpers.InitTestLog(t, slog.LevelDebug)
			syncer := newTestConsensusExecutionSyncer(&stubMessageCountFetcher{
				safeErr:      tt.safeErr,
				finalizedErr: tt.finalizedErr,
			})

			delay := syncer.pushFinalityDataFromConsensusToExecution(t.Context())

			if delay != TestConsensusExecutionSyncerConfig.SyncInterval {
				t.Fatalf("expected retry after %v, got %v", TestConsensusExecutionSyncerConfig.SyncInterval, delay)
			}
			if !logHandler.WasLoggedAtLevel(tt.wantMsg, tt.wantLevel) {
				t.Fatalf("expected %q to be logged at level %v", tt.wantMsg, tt.wantLevel)
			}
			if tt.wantScenario != "" && !logHandler.WasLoggedWithAttr(tt.wantMsg, "scenario", tt.wantScenario) {
				t.Fatalf("expected %q to be logged with scenario %q", tt.wantMsg, tt.wantScenario)
			}
		})
	}
}

// Test helpers

// stubMessageCountFetcher reports a zero message count, so no message results
// are looked up, unless configured to fail.
type stubMessageCountFetcher struct {
	safeErr      error
	finalizedErr error
}

func (s *stubMessageCountFetcher) GetSafeMsgCount(context.Context) (arbutil.MessageIndex, error) {
	return 0, s.safeErr
}

func (s *stubMessageCountFetcher) GetFinalizedMsgCount(context.Context) (arbutil.MessageIndex, error) {
	return 0, s.finalizedErr
}

func (s *stubMessageCountFetcher) SupportsPushingFinalityData() bool {
	return true
}

func newTestConsensusExecutionSyncer(fetcher MessageCountFetcher) *ConsensusExecutionSyncer {
	return NewConsensusExecutionSyncer(
		func() *ConsensusExecutionSyncerConfig { return &TestConsensusExecutionSyncerConfig },
		fetcher,
		nil,
		nil,
		nil,
		nil,
	)
}
