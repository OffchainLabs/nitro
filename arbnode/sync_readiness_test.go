// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import "testing"

func TestSyncReadinessNotStarted(t *testing.T) {
	monitor := NewSyncMonitor(func() *SyncMonitorConfig { return &TestSyncMonitorConfig })
	if got := monitor.Readiness(); got != SyncNotStarted {
		t.Fatalf("Readiness = %q, want %q", got, SyncNotStarted)
	}
	if monitor.Synced() {
		t.Fatal("unstarted monitor reported synced")
	}
}
