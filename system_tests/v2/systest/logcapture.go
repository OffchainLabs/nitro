// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/util/changefeed"
)

// activeCapture holds the open capture of a WithLogCapture scenario, or nil.
var activeCapture atomic.Pointer[logCapture]

// logRouter stays the root handler for the whole binary, because nodes derive
// their loggers from the root once. Only activeCapture changes.
type logRouter struct {
	base  slog.Handler
	attrs []slog.Attr
}

// installLogRouter wraps the current root handler, so whatever printed logs
// before still does, such as geth's INFO stderr default from internal/debug.
func installLogRouter() {
	log.SetDefault(log.NewLogger(&logRouter{base: log.Root().Handler()}))
}

// Enabled reports true for capturable levels while a capture is open, even when
// the base would drop them, because geth builds no record for a disabled level.
func (h *logRouter) Enabled(ctx context.Context, level slog.Level) bool {
	c := activeCapture.Load()
	return h.base.Enabled(ctx, level) || (c != nil && level >= c.level)
}

func (h *logRouter) Handle(ctx context.Context, r slog.Record) error {
	if c := activeCapture.Load(); c != nil && r.Level >= c.level {
		// A fresh record shares nothing with r and puts the derived logger's
		// attributes first, in the order geth prints them.
		rec := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
		rec.AddAttrs(h.attrs...)
		r.Attrs(func(a slog.Attr) bool {
			rec.AddAttrs(a)
			return true
		})
		c.add(rec)
	}
	if !h.base.Enabled(ctx, r.Level) {
		return nil
	}
	return h.base.Handle(ctx, r)
}

// WithAttrs adds a derived logger's attributes to the records captured through
// the derived logger, because geth keeps them in the handler, not the record.
func (h *logRouter) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &logRouter{base: h.base.WithAttrs(attrs), attrs: append(slices.Clip(h.attrs), attrs...)}
}

func (h *logRouter) WithGroup(string) slog.Handler {
	panic("systest: log groups are not supported, as in geth's handlers")
}

// startLogCapture fails if a capture is already open, because records carry no
// scenario identity to tell two captures apart.
func startLogCapture(level slog.Level) (*logCapture, error) {
	if _, ok := log.Root().Handler().(*logRouter); !ok {
		return nil, errors.New("the root logger isn't the systest router; TestMain must call systest.RunTestMain, and nothing may replace the root logger")
	}
	c := &logCapture{level: level}
	if !activeCapture.CompareAndSwap(nil, c) {
		return nil, errors.New("another scenario is already capturing logs")
	}
	return c, nil
}

func stopLogCapture(c *logCapture) {
	activeCapture.CompareAndSwap(c, nil)
}

// logCapture holds the records of one WithLogCapture scenario, in arrival order.
type logCapture struct {
	level   slog.Level
	mu      sync.Mutex
	records []slog.Record
	feed    changefeed.Feed
}

func (c *logCapture) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.records)
}

func (c *logCapture) add(r slog.Record) {
	c.mu.Lock()
	c.records = append(c.records, r)
	c.mu.Unlock()
	c.feed.Notify()
}

// find returns the first record at index from or later whose message matches
// re, and the index a later search resumes from.
func (c *logCapture) find(re *regexp.Regexp, from int) (slog.Record, int, bool) {
	c.mu.Lock()
	// Records are append-only, so the snapshot stays valid without the lock.
	recs := c.records[from:]
	c.mu.Unlock()
	for i, r := range recs {
		if re.MatchString(r.Message) {
			return r, from + i + 1, true
		}
	}
	return slog.Record{}, from + len(recs), false
}

// LogCursor scopes log assertions to the records captured after Env.LogCursor
// returned it, so a scenario can check one phase at a time.
type LogCursor struct {
	env  *Env
	from int
}

// LogCursor returns a cursor past every record captured so far. Requires
// WithLogCapture.
func (e *Env) LogCursor() LogCursor {
	e.t.Helper()
	e.requireLogCapture()
	return LogCursor{env: e, from: e.logs.len()}
}

// WaitForLog blocks until a captured record's message matches the regular
// expression pattern, and returns the earliest match. It has no deadline of its
// own and fails the scenario when env.Ctx ends. Requires WithLogCapture.
func (e *Env) WaitForLog(pattern string) slog.Record {
	e.t.Helper()
	return LogCursor{env: e}.WaitForLog(pattern)
}

// RequireNotLogged fails the scenario if a record captured so far matches
// pattern, including records from the shared validation node or a leaked
// goroutine. A record below the capture level can never match. Wait first for
// whatever follows an asynchronous log line.
func (e *Env) RequireNotLogged(pattern string) {
	e.t.Helper()
	LogCursor{env: e}.RequireNotLogged(pattern)
}

// WaitForLog is Env.WaitForLog over the records captured after Env.LogCursor
// returned c.
func (c LogCursor) WaitForLog(pattern string) slog.Record {
	e := c.env
	e.t.Helper()
	re := e.logPattern(pattern)
	wake, unsubscribe := e.logs.feed.Subscribe()
	defer unsubscribe()
	var rec slog.Record
	next := c.from
	desc := fmt.Sprintf("a log matching %q at %s or above", pattern, log.LevelString(e.logs.level))
	e.Require(e.await(waitSpec{
		desc:    desc,
		signals: []<-chan struct{}{wake},
		check: func() (bool, string, error) {
			var found bool
			rec, next, found = e.logs.find(re, next)
			return found, "", nil
		},
	}))
	return rec.Clone()
}

// RequireNotLogged is Env.RequireNotLogged over the records captured after
// Env.LogCursor returned c.
func (c LogCursor) RequireNotLogged(pattern string) {
	e := c.env
	e.t.Helper()
	re := e.logPattern(pattern)
	rec, _, found := e.logs.find(re, c.from)
	e.True(!found, "logged %q at %v, matching %q", rec.Message, rec.Level, pattern)
}

// RequireLoggedAt fails the scenario unless a record captured after
// Env.LogCursor returned c matches pattern and every match is exactly at level.
// It checks only records already captured. Wait first for an asynchronous line.
func (c LogCursor) RequireLoggedAt(level slog.Level, pattern string) {
	e := c.env
	e.t.Helper()
	re := e.logPattern(pattern)
	found := false
	for from := c.from; ; {
		rec, next, ok := e.logs.find(re, from)
		if !ok {
			break
		}
		e.True(rec.Level == level, "logged %q at %v, want %v", rec.Message, rec.Level, level)
		found, from = true, next
	}
	e.True(found, "nothing logged matching %q at %v, capturing %v and above", pattern, level, e.logs.level)
}

func (e *Env) requireLogCapture() {
	e.t.Helper()
	e.NotNil(e.logs, "log assertion on a scenario without log capture; register it with systest.WithLogCapture(level)")
}

func (e *Env) logPattern(pattern string) *regexp.Regexp {
	e.t.Helper()
	e.requireLogCapture()
	re, err := regexp.Compile(pattern)
	e.Require(err, "log pattern")
	return re
}
