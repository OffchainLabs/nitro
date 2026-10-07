// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package staker

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/ethereum/go-ethereum/node"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/validator"
)

type catchUpCancellationTracker struct {
	InboxTrackerInterface
	batchCount     uint64
	batchMsgCounts map[uint64]arbutil.MessageIndex
}

func (t *catchUpCancellationTracker) GetBatchCount() (uint64, error) {
	return t.batchCount, nil
}

func (t *catchUpCancellationTracker) GetBatchMessageCount(batch uint64) (arbutil.MessageIndex, error) {
	return t.batchMsgCounts[batch], nil
}

type catchUpCancellationStreamer struct {
	TransactionStreamerInterface
	cancel context.CancelFunc
	calls  int
}

func (s *catchUpCancellationStreamer) GetProcessedMessageCount(ctx context.Context) (arbutil.MessageIndex, error) {
	s.calls++
	if s.calls == 1 {
		s.cancel()
		return 5, nil
	}
	return 0, ctx.Err()
}

func TestCheckValidatedGSCaughtUpPropagatesDiagnosticCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	streamer := &catchUpCancellationStreamer{cancel: cancel}
	tracker := &catchUpCancellationTracker{
		batchCount:     2,
		batchMsgCounts: map[uint64]arbutil.MessageIndex{1: 10},
	}
	blockValidator := &BlockValidator{
		StatelessBlockValidator: &StatelessBlockValidator{
			inboxTracker: tracker,
			streamer:     streamer,
		},
		lastValidGS: validator.GoGlobalState{Batch: 2},
	}

	caughtUp, err := blockValidator.checkValidatedGSCaughtUp(ctx)
	if caughtUp {
		t.Fatal("expected validator not to be caught up")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v", err)
	}
}

func TestNewBlockValidator_RegistersWithInboxTrackerAndStreamer(t *testing.T) {
	stack, err := node.New(&node.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()

	config := DefaultBlockValidatorConfig
	config.MemoryFreeLimit = ""
	config.Dangerous.ResetBlockValidation = true
	tracker := &registrationRecordingTracker{}
	streamer := &registrationRecordingStreamer{}

	blockValidator, err := NewBlockValidator(
		&StatelessBlockValidator{stack: stack},
		tracker,
		streamer,
		func() *BlockValidatorConfig { return &config },
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	assert.Same(t, blockValidator, tracker.registered, "block validator did not register with the inbox tracker")
	assert.Same(t, blockValidator, streamer.registered, "block validator did not register with the transaction streamer")
}

type registrationRecordingTracker struct {
	InboxTrackerInterface
	registered *BlockValidator
}

func (t *registrationRecordingTracker) SetBlockValidator(v *BlockValidator) {
	t.registered = v
}

type registrationRecordingStreamer struct {
	TransactionStreamerInterface
	registered *BlockValidator
}

func (s *registrationRecordingStreamer) SetBlockValidator(v *BlockValidator) {
	s.registered = v
}
