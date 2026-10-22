// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
)

// recordFailures runs check against a recording env and returns the failures check reported.
func recordFailures(check func(e *Env)) []string {
	tb := &recordingT{}
	e := newEnv(tb, context.Background(), Spec{})
	runIsolated(func() { check(e) })
	return tb.errors
}

func TestNewAssertions(t *testing.T) {
	for _, tc := range []struct {
		name         string
		check        func(e *Env)
		wantFailures int
	}{
		{"False/false", func(e *Env) { e.False(false) }, 0},
		{"False/true", func(e *Env) { e.False(true) }, 1},
		{"Nil/nil", func(e *Env) { e.Nil(nil) }, 0},
		{"Nil/typed nil", func(e *Env) { e.Nil((*int)(nil)) }, 0},
		{"Nil/value", func(e *Env) { e.Nil(new(int)) }, 1},
		{"Error/error", func(e *Env) { e.Error(errors.New("x")) }, 0},
		{"Error/nil", func(e *Env) { e.Error(nil) }, 1},
		{"ErrorIs/wrapped", func(e *Env) { e.ErrorIs(errors.Join(fs.ErrNotExist), fs.ErrNotExist) }, 0},
		{"ErrorIs/other", func(e *Env) { e.ErrorIs(fs.ErrExist, fs.ErrNotExist) }, 1},
		{"Fail", func(e *Env) { e.Fail("unreachable") }, 1},
	} {
		if got := len(recordFailures(tc.check)); got != tc.wantFailures {
			t.Errorf("%s: %d failures, want %d", tc.name, got, tc.wantFailures)
		}
	}
}

// revertError stands in for a node's revert. Its message reaches the client as the
// JSON-RPC error text, the only part RevertedWith reads.
type revertError struct{ msg string }

func (e revertError) Error() string  { return e.msg }
func (e revertError) ErrorCode() int { return 3 }
func (e revertError) ErrorData() any { return "0x" }

type revertingAPI struct{}

func (revertingAPI) Revert(msg string) error { return revertError{msg} }

func TestRevertedWith(t *testing.T) {
	srv := rpc.NewServer()
	if err := srv.RegisterName("test", revertingAPI{}); err != nil {
		t.Fatalf("RegisterName: %v", err)
	}
	t.Cleanup(srv.Stop)
	client := rpc.DialInProc(srv)
	t.Cleanup(client.Close)
	answer := func(msg string) error {
		err := client.Call(nil, "test_revert", msg)
		if err == nil {
			t.Fatal("test_revert returned no error")
		}
		return err
	}

	for _, tc := range []struct {
		name         string
		err          error
		reason       string
		wantFailures int
	}{
		{"bare", answer("execution reverted"), "", 0},
		{"bare, reason expected", answer("execution reverted"), "nope", 1},
		{"reason", answer("execution reverted: not owner"), "not owner", 0},
		{"reason, none expected", answer("execution reverted: not owner"), "", 1},
		{"reason, prefix expected", answer("execution reverted: not owner"), "not", 1},
		{"rendered precompile error", answer("execution reverted: error ProgramNotActivated()"), "error ProgramNotActivated()", 0},
		{"decoded by a binding", errors.New("execution reverted: Unauthorized(0x01)"), "Unauthorized(0x01)", 0},
		{"not a revert", errors.New("nonce too low"), "", 1},
		{"no error", nil, "", 1},
	} {
		if got := len(recordFailures(func(e *Env) { e.RevertedWith(tc.err, tc.reason) })); got != tc.wantFailures {
			t.Errorf("%s: %d failures, want %d", tc.name, got, tc.wantFailures)
		}
	}
}

func TestNever(t *testing.T) {
	if got := recordFailures(func(e *Env) { e.Never("nothing", 100*time.Millisecond, func() bool { return false }) }); len(got) != 0 {
		t.Fatalf("a condition that stays false recorded %q, want no failures", got)
	}
	if got := recordFailures(func(e *Env) { e.Never("something", time.Minute, func() bool { return true }) }); len(got) != 1 || !strings.Contains(got[0], "something happened within 1m0s") {
		t.Fatalf("a condition that turns true recorded %q, want one naming it", got)
	}
	// The backoff polls at about 0, 50, 125, and 237ms, so only the check at d sees this turn true.
	start := time.Now()
	late := func() bool { return time.Since(start) > 300*time.Millisecond }
	if got := recordFailures(func(e *Env) { e.Never("something late", 400*time.Millisecond, late) }); len(got) != 1 {
		t.Fatalf("a condition that turns true near d recorded %q, want one failure", got)
	}
	ended := recordFailures(func(e *Env) {
		e.cancel()
		e.Never("nothing", time.Minute, func() bool { return false })
	})
	if len(ended) != 1 {
		t.Fatalf("a scenario that ends first recorded %q, want one failure", ended)
	}
}

func TestTempDir(t *testing.T) {
	e := newEnv(t, t.Context(), Spec{})
	if info, err := os.Stat(e.TempDir()); err != nil || !info.IsDir() {
		t.Fatalf("TempDir: %v", err)
	}
}
