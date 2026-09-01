package server_arb

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/offchainlabs/nitro/daprovider"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/validator"
)

// Use the spawner config to ask for pre-BOLD hashing, making sure it reaches the machines the spawner loads.
func TestSpawnerPreBoldConfig(t *testing.T) {
	config := DefaultArbitratorSpawnerConfig
	config.PreBold = true
	spawner := &ArbitratorSpawner{
		config: func() *ArbitratorSpawnerConfig { return &config },
	}

	machine := erroredMachine(t, func(m *ArbitratorMachine) {
		input := &validator.ValidationInput{
			Id:            0,
			HasDelayedMsg: false,
			DelayedMsgNr:  0,
			Preimages:     daprovider.PreimagesMap{},
			UserWasms:     make(map[rawdb.WasmTarget]map[common.Hash][]byte),
			BatchInfo:     []validator.BatchInfo{},
			DelayedMsg:    []byte{},
			StartState:    erroredGlobalState,
			DebugChain:    false,
		}

		testhelpers.RequireImpl(t, spawner.loadEntryToMachine(context.Background(), input, m))
	})
	defer machine.Destroy()

	expected := crypto.Keccak256Hash([]byte("Machine errored:"))
	if machine.Hash() != expected {
		t.Fatal("got errored machine hash", machine.Hash(), "expected pre-BOLD hash", expected)
	}
}
