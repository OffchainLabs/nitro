// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package arbtest

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/gethhook"
)

func TestP256VerifyEnabled(t *testing.T) {
	gethhook.RequireHookedGeth()
	for _, tc := range []struct {
		stylusEnabled  bool
		wantP256Verify bool
	}{
		{
			stylusEnabled:  false,
			wantP256Verify: false,
		},
		{
			stylusEnabled:  true,
			wantP256Verify: true,
		},
	} {
		got := false
		for _, a := range vm.ActivePrecompiles(params.Rules{IsStylus: tc.stylusEnabled}) {
			got = got || (a == common.BytesToAddress([]byte{0x01, 0x00}))
		}
		if got != tc.wantP256Verify {
			t.Errorf("Got P256Verify enabled: %t, want: %t", got, tc.wantP256Verify)
		}
	}
}
