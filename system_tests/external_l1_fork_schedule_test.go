// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"encoding/json"
	"os/exec"
	"slices"
	"testing"
)

// TestExternalL1DevGenesisForkSchedule is only a staleness alarm: it pins the
// fork schedule of the external geth's developer genesis so we notice when a
// geth bump changes it. The presets in CreateExternalL1 assume exactly this
// schedule ("current" strips bogotaTime and relies on osaka being the newest
// remaining fork; "amsterdam" additionally schedules amsterdamTime). If this
// test fails, review those presets against the new schedule, then update the
// expected list here.
func TestExternalL1DevGenesisForkSchedule(t *testing.T) {
	t.Parallel()
	gethBinary, _ := resolveExternalL1Fork(t)
	devGenesis, err := exec.Command(gethBinary, "--dev", "dumpgenesis").Output()
	Require(t, err, "could not dump the developer genesis")
	var genesis struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	Require(t, json.Unmarshal(devGenesis, &genesis))
	var forkTimes []string
	for key := range genesis.Config {
		if len(key) > len("Time") && key[len(key)-len("Time"):] == "Time" {
			forkTimes = append(forkTimes, key)
		}
	}
	slices.Sort(forkTimes)
	expected := []string{"bogotaTime", "cancunTime", "osakaTime", "pragueTime", "shanghaiTime"}
	if !slices.Equal(forkTimes, expected) {
		t.Fatalf("External geth developer genesis schedules forks %v, expected %v; the geth pin changed its fork schedule — review the CreateExternalL1 presets and update this list", forkTimes, expected)
	}
}
