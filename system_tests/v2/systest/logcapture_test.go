// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/util/containers"
)

// useLogRouter installs a router over base for one test, because the untagged
// unit tests run without RunTestMain.
func useLogRouter(t *testing.T, base slog.Handler) {
	t.Helper()
	prevRoot := log.Root()
	log.SetDefault(log.NewLogger(base))
	installLogRouter()
	t.Cleanup(func() {
		activeCapture.Store(nil)
		log.SetDefault(prevRoot)
	})
}

func startTestCapture(t *testing.T) *logCapture {
	t.Helper()
	useLogRouter(t, log.DiscardHandler())
	return mustStartLogCapture(t)
}

func mustStartLogCapture(t *testing.T) *logCapture {
	t.Helper()
	c, err := startLogCapture(slog.LevelDebug)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func captured(c *logCapture, pattern string) bool {
	_, _, found := c.find(regexp.MustCompile(pattern), 0)
	return found
}

// recordingHandler is a base handler enabled at Info and above.
type recordingHandler struct {
	mu       sync.Mutex
	messages []string
}

func (h *recordingHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.messages = append(h.messages, r.Message)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func TestLogCaptureRecordsItsLevelOverDiscardingBase(t *testing.T) {
	for _, level := range []slog.Level{log.LevelTrace, slog.LevelDebug, slog.LevelInfo} {
		t.Run(log.LevelString(level), func(t *testing.T) {
			useLogRouter(t, log.DiscardHandler())
			c, err := startLogCapture(level)
			if err != nil {
				t.Fatal(err)
			}
			log.Root().Write(level, "at level")
			log.Root().Write(level-1, "below level")
			if !captured(c, "^at level$") {
				t.Errorf("%s record not captured", log.LevelString(level))
			}
			if captured(c, "^below level$") {
				t.Errorf("record below %s captured", log.LevelString(level))
			}
		})
	}
}

func TestLogCaptureKeepsDerivedLoggerAttrs(t *testing.T) {
	useLogRouter(t, log.DiscardHandler())
	derived := log.New("node", "follower0")
	c := mustStartLogCapture(t)
	derived.Info("derived line", "n", 1)
	rec, _, found := c.find(regexp.MustCompile("^derived line$"), 0)
	if !found {
		t.Fatal("record from a logger derived before the capture not captured")
	}
	var attrs []string
	rec.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a.String())
		return true
	})
	if want := []string{"node=follower0", "n=1"}; fmt.Sprint(attrs) != fmt.Sprint(want) {
		t.Errorf("attrs = %v, want %v", attrs, want)
	}
}

func TestLogCaptureSkipsRecordsBelowItsLevelThatTheBaseTakes(t *testing.T) {
	base := &recordingHandler{}
	useLogRouter(t, base)
	c, err := startLogCapture(slog.LevelWarn)
	if err != nil {
		t.Fatal(err)
	}
	log.Info("info line")
	if want := []string{"info line"}; fmt.Sprint(base.messages) != fmt.Sprint(want) {
		t.Errorf("base got %q, want %q", base.messages, want)
	}
	if captured(c, "^info line$") {
		t.Error("Info record captured below a Warn capture")
	}
}

func TestLogCaptureStillFeedsBase(t *testing.T) {
	base := &recordingHandler{}
	useLogRouter(t, base)
	c := mustStartLogCapture(t)
	log.Info("info line")
	log.Debug("debug line")
	if want := []string{"info line"}; fmt.Sprint(base.messages) != fmt.Sprint(want) {
		t.Errorf("base got %q, want %q", base.messages, want)
	}
	if !captured(c, "^info line$") || !captured(c, "^debug line$") {
		t.Error("capture missed a record the base did or didn't take")
	}
}

func TestLogCaptureWindowsAreSeparate(t *testing.T) {
	useLogRouter(t, log.DiscardHandler())
	first := mustStartLogCapture(t)
	log.Info("first")
	stopLogCapture(first)
	log.Info("between")
	second := mustStartLogCapture(t)
	log.Info("second")
	stopLogCapture(second)

	if !captured(first, "^first$") || captured(first, "^(between|second)$") {
		t.Errorf("first capture holds the wrong records: %d", len(first.records))
	}
	if !captured(second, "^second$") || captured(second, "^(first|between)$") {
		t.Errorf("second capture holds the wrong records: %d", len(second.records))
	}
}

func TestStartLogCaptureRefusesOverlapAndReplacedRoot(t *testing.T) {
	useLogRouter(t, log.DiscardHandler())
	c := mustStartLogCapture(t)
	if _, err := startLogCapture(slog.LevelDebug); err == nil {
		t.Error("second concurrent capture started")
	}
	stopLogCapture(c)

	log.SetDefault(log.NewLogger(log.DiscardHandler()))
	if _, err := startLogCapture(slog.LevelDebug); err == nil {
		t.Error("capture started after the root logger was replaced")
	}
}

func TestLogCaptureAttributionUnderPool(t *testing.T) {
	useLogRouter(t, log.DiscardHandler())
	logWhileRunning := func(msg string) {
		for range 20 {
			log.Info(msg)
			time.Sleep(time.Millisecond) //nolint:forbidigo // hold the slot so an overlapping scenario's records would reach the capture
		}
	}
	var items []scheduledTest
	for i := range 4 {
		name := fmt.Sprintf("plain%d", i)
		items = append(items, scheduledTest{
			Spec:     Spec{Name: name, Weight: weightLight},
			Scenario: func(*Env) { logWhileRunning(name + " marker") },
		})
	}
	captureRan := false
	items = append(items, scheduledTest{
		Spec: Spec{Name: "capture", Weight: weightLight, Exclusive: true, LogCapture: containers.Some(slog.LevelDebug)},
		Scenario: func(env *Env) {
			logWhileRunning("capture marker")
			env.WaitForLog("^capture marker$")
			env.RequireNotLogged("^(plain|after)")
			captureRan = true
		},
	})
	for i := range 4 {
		name := fmt.Sprintf("after%d", i)
		items = append(items, scheduledTest{
			Spec:     Spec{Name: name, Weight: weightLight},
			Scenario: func(*Env) { logWhileRunning(name + " marker") },
		})
	}

	t.Run("pool", func(t *testing.T) {
		runPool(t, 4, items, func(t *testing.T, item scheduledTest) {
			runOneWith(t, item, func(_ context.Context, _ *Env, _ overrides) func() {
				return func() {}
			})
		})
	})
	if !captureRan {
		t.Error("capture scenario did not finish")
	}
}

func TestWaitForLogWakesConcurrentWaiters(t *testing.T) {
	env := newEnv(t, t.Context(), Spec{})
	env.logs = startTestCapture(t)
	levels := make([]slog.Level, 2)
	g := env.Group()
	for i, msg := range []string{"first", "second"} {
		g.Go(func(context.Context) error {
			levels[i] = env.WaitForLog("^" + msg + "$").Level
			return nil
		})
	}
	time.Sleep(20 * time.Millisecond) //nolint:forbidigo // let both waiters subscribe and scan first
	log.Warn("second")
	log.Info("first")
	g.Wait()
	if levels[0] != slog.LevelInfo || levels[1] != slog.LevelWarn {
		t.Errorf("levels = %v, want [INFO WARN]", levels)
	}
}

func TestLogCursorSeesOnlyLaterRecords(t *testing.T) {
	env := newEnv(t, t.Context(), Spec{})
	env.logs = startTestCapture(t)
	log.Info("phase")
	cursor := env.LogCursor()
	cursor.RequireNotLogged("^phase$")
	log.Warn("phase")
	if level := cursor.WaitForLog("^phase$").Level; level != slog.LevelWarn {
		t.Errorf("level = %v, want WARN", level)
	}
}

func TestLogCursorRequireLoggedAtIgnoresLevelsBeforeTheCursor(t *testing.T) {
	env := newEnv(t, t.Context(), Spec{})
	env.logs = startTestCapture(t)
	log.Info("upgrade")
	cursor := env.LogCursor()
	log.Warn("upgrade")
	log.Warn("upgrade")
	cursor.RequireLoggedAt(slog.LevelWarn, "^upgrade$")
}

func TestLogAssertionsFail(t *testing.T) {
	c := startTestCapture(t)
	log.Info("present")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]func(*Env){
		"WaitForLog after env.Ctx ends": func(env *Env) {
			env.Ctx = canceled
			env.WaitForLog("^absent$")
		},
		"RequireNotLogged on a match": func(env *Env) { env.RequireNotLogged("^present$") },
		"without WithLogCapture": func(env *Env) {
			env.logs = nil
			env.RequireNotLogged("^absent$")
		},
		"LogCursor without WithLogCapture": func(env *Env) {
			env.logs = nil
			env.LogCursor()
		},
		"cursor WaitForLog on a match before the cursor": func(env *Env) {
			cursor := env.LogCursor()
			env.Ctx = canceled
			cursor.WaitForLog("^present$")
		},
		"cursor RequireNotLogged on a match after the cursor": func(env *Env) {
			cursor := env.LogCursor()
			log.Info("after cursor")
			cursor.RequireNotLogged("^after cursor$")
		},
		"RequireLoggedAt with no match": func(env *Env) {
			env.LogCursor().RequireLoggedAt(slog.LevelInfo, "^present$")
		},
		"RequireLoggedAt on a match at another level too": func(env *Env) {
			cursor := env.LogCursor()
			log.Info("mixed")
			log.Warn("mixed")
			cursor.RequireLoggedAt(slog.LevelInfo, "^mixed$")
		},
	}
	for name, assert := range cases {
		rt := &recordingT{}
		env := &Env{t: rt, Ctx: context.Background(), logs: c}
		done := make(chan struct{})
		go func() {
			defer close(done)
			assert(env)
		}()
		<-done
		if rt.errCount() == 0 {
			t.Errorf("%s: no failure reported", name)
		}
	}
}
