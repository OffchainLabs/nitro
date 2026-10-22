// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"math/big"
	"slices"
	"testing"

	"github.com/offchainlabs/nitro/arbstate"
	"github.com/offchainlabs/nitro/daprovider"
)

func TestFollowerReadsDABatches(t *testing.T) {
	isCertificate := map[DAMode]func(byte) bool{
		DAAnyTrust:    daprovider.IsAnyTrustMessageHeaderByte,
		DAReferenceDA: daprovider.IsDACertificateMessageHeaderByte,
	}
	for mode, isCert := range isCertificate {
		t.Run(string(mode), func(t *testing.T) {
			amount := big.NewInt(1e12)
			runOne(t, preBuildItem(func(env *Env) {
				env.L2.Info.GenerateAccount("User2")
				env.L2.TransferBalance("Owner", "User2", amount)
				env.WaitForFollowersSync()
				follower := env.Follower()
				env.EqualBig(amount, follower.BalanceAt(env.L2.Info.GetAddress("User2")), "follower balance")

				batch, _, err := follower.Consensus.InboxReader.GetSequencerMessageBytes(env.Ctx, 1)
				env.Require(err, "read batch 1")
				env.True(len(batch) > arbstate.SequencerMessageHeaderSize && isCert(batch[arbstate.SequencerMessageHeaderSize]),
					"batch 1 isn't a %s certificate", mode)
			}, WithDA(mode), WithFollower()))
		})
	}
}

func TestMatrixDACellsRegisterTheirBackend(t *testing.T) {
	b := newBuilder()
	b.name = "X"
	MatrixDA(DAOnchain, DAAnyTrust, DAReferenceDA)(b)
	for _, cell := range expandMatrix(b, scheduleParams{}) {
		anyTrust := cell.Spec.DA == DAAnyTrust
		if got := chainConfigFor(cell.Spec, cell.overrides).ArbitrumChainParams.DataAvailabilityCommittee; got != anyTrust {
			t.Errorf("%s: DataAvailabilityCommittee = %v, want %v", cell.Spec.Name, got, anyTrust)
		}
		for mode, backend := range map[DAMode]preBuilder{DAAnyTrust: anyTrustCommittee, DAReferenceDA: referenceDAProvider} {
			if got, want := slices.Contains(cell.overrides.preBuilds, backend), cell.Spec.DA == mode; got != want {
				t.Errorf("%s: %s pre-build registered = %v, want %v", cell.Spec.Name, mode, got, want)
			}
		}
	}
}
