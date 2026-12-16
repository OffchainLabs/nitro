// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLastDockerfileRelease(t *testing.T) {
	const dockerfile = `
RUN ./download-machine.sh consensus-v50 0x2c54f6e9e378ba320ed9c713a1d9f067a572b1437e4f1c40b1a915d3066c04f2
RUN ./download-machine.sh consensus-v51.1 0xC2C02DF561D4AFAF9A1D6785F70098EC3874765C638E3CB6DBE8D3C83333E14C && true
RUN ./download-machine.sh consensus-v61-rc.2 0x00000000000000000000000000000000000000000000000000000000000000bb
#RUN ./download-machine.sh consensus-v62 0x00000000000000000000000000000000000000000000000000000000000000cc
`
	got, err := lastDockerfileRelease(dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	want := Release{Tag: "consensus-v51.1", Machine: "0xc2c02df561d4afaf9a1d6785f70098ec3874765c638e3cb6dbe8d3c83333e14c", ArbOS: 51}
	if got != want {
		t.Fatalf("lastDockerfileRelease = %+v, want %+v", got, want)
	}
	if _, err := lastDockerfileRelease("#RUN ./download-machine.sh consensus-v61 0x00\n"); err == nil {
		t.Fatal("lastDockerfileRelease succeeded on a Dockerfile with no active machine")
	}
}

func TestPublishedReleaseMatchesDownloadTarget(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	repo := filepath.Join(filepath.Dir(file), "..", "..", "..")
	cmd := exec.Command("scripts/download-published-machine.sh", "--print")
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("download-published-machine.sh --print: %v", err)
	}
	r := PublishedRelease()
	if got := strings.TrimSpace(string(out)); got != r.Tag+" "+r.Machine {
		t.Fatalf("PublishedRelease = %+v, but make download-published-machine downloads %s", r, got)
	}
}

func TestPublishedMachineRunsAtTheReleaseArbOS(t *testing.T) {
	want := PublishedRelease().ArbOS
	runs := expandMatrix(registered("X", WithPublishedMachine()), scheduleParams{})
	if got := runs[0].Spec.ArbOSVersion.UnwrapOr(defaultArbOSVersion()); got != want {
		t.Fatalf("ArbOS = %d, want %d", got, want)
	}
}
