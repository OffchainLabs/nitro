// Copyright 2023-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package util

import (
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/log"
)

// EphemeralErrorHandler handles errors that are ephemeral in nature i.e. these are errors
// that we would like to log as a warning unless they repeat for more than a certain duration of time.
// lint:require-exhaustive-initialization
type EphemeralErrorHandler struct {
	Duration        time.Duration
	ErrorString     string
	Sentinel        error // when set, matched via errors.Is instead of ErrorString
	FirstOccurrence *time.Time

	IgnoreDuration     time.Duration
	IgnoredErrLogLevel func(string, ...interface{}) // Default IgnoredErrLogLevel is log.Debug
}

func NewEphemeralErrorHandler(duration time.Duration, errorString string, ignoreDuration time.Duration) *EphemeralErrorHandler {
	return &EphemeralErrorHandler{
		Duration:           duration,
		ErrorString:        errorString,
		Sentinel:           nil,
		FirstOccurrence:    &time.Time{},
		IgnoreDuration:     ignoreDuration,
		IgnoredErrLogLevel: log.Debug,
	}
}

// NewEphemeralErrorHandlerWithSentinel is like NewEphemeralErrorHandler but matches
// errors via errors.Is(err, sentinel), so it respects wrapping and survives message
// text changes.
func NewEphemeralErrorHandlerWithSentinel(duration time.Duration, sentinel error, ignoreDuration time.Duration) *EphemeralErrorHandler {
	return &EphemeralErrorHandler{
		Duration:           duration,
		ErrorString:        "",
		Sentinel:           sentinel,
		FirstOccurrence:    &time.Time{},
		IgnoreDuration:     ignoreDuration,
		IgnoredErrLogLevel: log.Debug,
	}
}

// LogLevel method defaults to returning the input currentLogLevel if the given error doesn't contain the errorSubstring,
// but if it does, then returns one of the corresponding loglevels as follows
//   - IgnoredErrLogLevel - if the error has been repeating for less than the IgnoreDuration of time. Defaults to log.Debug
//   - log.Warn - if the error has been repeating for less than the given duration of time
//   - log.Error - Otherwise
//
// # Usage Examples
//
//	ephemeralErrorHandler.Loglevel(err, log.Error)("msg")
//	ephemeralErrorHandler.Loglevel(err, log.Error)("msg", "key1", val1, "key2", val2)
//	ephemeralErrorHandler.Loglevel(err, log.Error)("msg", "key1", val1)
func (h *EphemeralErrorHandler) LogLevel(err error, currentLogLevel func(msg string, ctx ...interface{})) func(string, ...interface{}) {
	matches := true
	if h.Sentinel != nil {
		matches = errors.Is(err, h.Sentinel)
	} else if h.ErrorString != "" {
		matches = strings.Contains(err.Error(), h.ErrorString)
	}
	if !matches {
		h.Reset()
		return currentLogLevel
	}

	if h.FirstOccurrence.Equal(time.Time{}) {
		*h.FirstOccurrence = time.Now()
	}

	if h.IgnoreDuration != 0 && time.Since(*h.FirstOccurrence) < h.IgnoreDuration {
		if h.IgnoredErrLogLevel != nil {
			return h.IgnoredErrLogLevel
		}
		return log.Debug
	}

	if time.Since(*h.FirstOccurrence) < h.Duration {
		return log.Warn
	}
	return log.Error
}

func (h *EphemeralErrorHandler) Reset() {
	*h.FirstOccurrence = time.Time{}
}

// CompareLogLevels returns true if the logging functions provided are the same
func CompareLogLevels(f1, f2 func(msg string, ctx ...interface{})) bool {
	return reflect.ValueOf(f1).Pointer() == reflect.ValueOf(f2).Pointer()
}
