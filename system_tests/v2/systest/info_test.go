// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	arbtest "github.com/offchainlabs/nitro/system_tests"
)

// infoChildEnv marks a re-run of this test binary. Tests that need a failing
// Info helper run it there, because the helper fails the *testing.T it was built with.
const infoChildEnv = "SYSTEST_INFO_CHILD"

const infoCtxCanceled = "info child: env.Ctx canceled"

func runInfoChild(t *testing.T, test, mode string) string {
	t.Helper()
	// #nosec G204 G702 -- re-runs this test binary on one of its own tests.
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.v")
	cmd.Env = append(os.Environ(), infoChildEnv+"="+mode)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("running the child test: %v", err)
	}
	return string(out)
}

func TestInfoFailureInEnvGoCancelsCtx(t *testing.T) {
	if os.Getenv(infoChildEnv) == "live" {
		t.Run("scenario", func(st *testing.T) {
			e := newEnv(st, context.Background(), Spec{})
			info := arbtest.NewL1TestInfo(st)
			e.Go(func() error {
				info.GetAddress("missing")
				return nil
			})
			select {
			case <-e.Ctx.Done():
				fmt.Println(infoCtxCanceled)
			case <-time.After(5 * time.Second): //nolint:forbidigo // deadline for a hang
			}
			e.wait(context.Background())
		})
		return
	}
	out := runInfoChild(t, "TestInfoFailureInEnvGoCancelsCtx", "live")
	if !strings.Contains(out, "not found account") || !strings.Contains(out, infoCtxCanceled) {
		t.Fatalf("a failing Info helper in env.Go must cancel env.Ctx; child output:\n%s", out)
	}
}

func TestInfoFailureAfterTeardownDoesNotPanic(t *testing.T) {
	if os.Getenv(infoChildEnv) == "late" {
		envWaitTimeout = 10 * time.Millisecond
		release := make(chan struct{})
		var e *Env
		t.Run("scenario", func(st *testing.T) {
			e = newEnv(st, context.Background(), Spec{Name: "late"})
			info := arbtest.NewL1TestInfo(st)
			e.Go(func() error {
				<-release
				info.GetAddress("missing")
				return nil
			})
			e.cancel()
			e.wait(context.Background())
		})
		close(release)
		e.goWG.Wait()
		return
	}
	out := runInfoChild(t, "TestInfoFailureAfterTeardownDoesNotPanic", "late")
	if !strings.Contains(out, "not found account") {
		t.Fatalf("child never reached the late Info failure; output:\n%s", out)
	}
	if strings.Contains(out, "panic:") || strings.Contains(out, "has completed") {
		t.Fatalf("a late Info failure must not panic the test binary; child output:\n%s", out)
	}
}

func TestInfoAccountsConcurrentAccess(t *testing.T) {
	e := newEnv(t, context.Background(), Spec{})
	info := arbtest.NewL1TestInfo(t)
	info.GenerateAccount("Shared")
	for i := range 8 {
		e.Go(func() error {
			name := fmt.Sprintf("Worker%d", i)
			info.GenerateAccount(name)
			info.GetAddress(name)
			info.GetAddress("Shared")
			return nil
		})
	}
	e.wait(context.Background())
}
