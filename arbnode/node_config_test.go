// Copyright 2025-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package arbnode

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/core/rawdb"

	"github.com/offchainlabs/nitro/cmd/chaininfo"
)

const melRPCTestURL = "http://localhost:1234"

// TestConfigValidateMEL covers the MEL cross-field assertions in Config.Validate: each case starts
// from a config that validates cleanly and flips only the fields under test.
func TestConfigValidateMEL(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		mutate  func(c *Config)
		wantErr string // empty means the config must validate
	}{
		{
			name:   "default has no MEL at all",
			mutate: func(c *Config) {},
		},
		{
			name: "mel over rpc",
			mutate: func(c *Config) {
				c.MELRPCClient.URL = melRPCTestURL
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Start from the production defaults rather than a ConfigDefault*Test variant: the
			// test variants only tune timings and disable services so real nodes boot quickly,
			// which is irrelevant to Validate and would make this baseline drift with unrelated
			// harness tweaks.
			config := ConfigDefault
			tc.mutate(&config)

			err := config.Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

type staticConfigFetcher struct{ config *Config }

func (f *staticConfigFetcher) Get() *Config          { return f.config }
func (f *staticConfigFetcher) Start(context.Context) {}
func (f *staticConfigFetcher) StopAndWait()          {}
func (f *staticConfigFetcher) Started() bool         { return true }

// TestGetInboxTrackerAndReader_ConstructsTrackerAndReader pins the wiring decision that the inbox
// tracker and reader are always the node's message source.
func TestGetInboxTrackerAndReader_ConstructsTrackerAndReader(t *testing.T) {
	t.Parallel()

	config := ConfigDefault
	require.NoError(t, config.Validate())

	// Only the arguments the constructors reach need to be real: they populate structs without
	// touching the parent chain.
	tracker, reader, err := getInboxTrackerAndReader(
		rawdb.NewMemoryDatabase(),
		nil, // txStreamer
		nil, // dapReaders
		&staticConfigFetcher{config: &config},
		nil, // l1client
		nil, // l1Reader
		&chaininfo.RollupAddresses{DeployedAt: 0},
		nil, // delayedBridge
		nil, // sequencerInbox
		nil, // fatalErrChan
	)
	require.NoError(t, err)
	require.NotNil(t, tracker)
	require.NotNil(t, reader)
}
