// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"encoding/json"
	"math/big"

	"github.com/google/uuid"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
)

// staticListed is the address the static list filters. The list is fixed when
// the node starts, so the address has to be known before the build.
var staticListed = common.HexToAddress("0x57a71c0000000000000000000000000000000001")

var listSalt = uuid.MustParse("3ccf0cbf-b23f-47ba-9c2f-4e7bd672b4c7")

func init() {
	systest.Test(testRunAddressFilterEmptyList, systest.WithAddressFilter())
	systest.Test(testRunAddressFilterStaticList, systest.WithExecConfigOverride(func(c *gethexec.Config) {
		c.TransactionFiltering.Enable = true
		c.TransactionFiltering.TransactionFiltererRPCClient.URL = gethexec.TransactionFiltererURLNone
		c.TransactionFiltering.AddressFilter.StaticList = string(hashListJSON(staticListed))
	}))
}

// testRunAddressFilterEmptyList checks that a filter seeded with an empty list filters nothing.
func testRunAddressFilterEmptyList(env *systest.Env) {
	env.L2.Info.GenerateAccount("TestUser")
	env.L2.TransferBalance("Owner", "TestUser", big.NewInt(1e18))

	env.L2.TransferBalance("Owner", "TestUser", big.NewInt(1e12))
	env.L2.TransferBalance("TestUser", "Owner", big.NewInt(1e12))
}

func testRunAddressFilterStaticList(env *systest.Env) {
	env.L2.Info.GenerateAccount("NormalUser")
	env.L2.Info.GenerateAccount("AnotherUser")
	env.L2.TransferBalance("Owner", "NormalUser", big.NewInt(1e18))

	tx := env.L2.Info.PrepareTxTo("NormalUser", &staticListed, env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	requireFilteredSend(env, tx, "a transfer to an address in the static list")

	env.L2.TransferBalance("NormalUser", "AnotherUser", big.NewInt(1e12))
}

// hashListJSON is an address list in the sha256-rawbytesinput scheme, as the
// node reads it from S3 or from its static list.
func hashListJSON(addrs ...common.Address) []byte {
	hashes := make([]string, len(addrs))
	for i, addr := range addrs {
		hashes[i] = addressfilter.HashRawBytesInput(listSalt, addr).Hex()
	}
	data, err := json.Marshal(struct {
		Id            string   `json:"id"`
		Salt          string   `json:"salt"`
		HashingScheme string   `json:"hashing_scheme"`
		Hashes        []string `json:"hashes"`
	}{
		Id:            uuid.New().String(),
		Salt:          listSalt.String(),
		HashingScheme: string(addressfilter.HashingSchemeRawBytesInput),
		Hashes:        hashes,
	})
	if err != nil {
		panic(err) // A struct of strings always marshals.
	}
	return data
}
