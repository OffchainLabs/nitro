// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/johannesboyne/gofakes3"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/s3client"
	"github.com/offchainlabs/nitro/util/s3syncer"
	"github.com/offchainlabs/nitro/util/s3syncer/s3syncertest"
)

// staticListed is the address the static list filters. The list is fixed when
// the node starts, so the address has to be known before the build.
var staticListed = common.HexToAddress("0x57a71c0000000000000000000000000000000001")

var listSalt = uuid.MustParse("3ccf0cbf-b23f-47ba-9c2f-4e7bd672b4c7")

// These serve lists the harness's AddressFilter() can't: more than one file,
// or another hashing scheme. Their tests run without that role.
var (
	twoFileLists     = newAddressLists(addressfilter.HashingSchemeRawBytesInput, 2)
	plaintextLists   = newAddressLists(addressfilter.HashingSchemePlaintext, 1)
	stringInputLists = newAddressLists(addressfilter.HashingSchemeStringInput, 1)
)

func init() {
	systest.Test(testRunAddressFilterEmptyList, systest.WithAddressFilter())
	systest.Test(testRunAddressFilterStaticList, systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
		c.Exec.TransactionFiltering.Enable = true
		c.Exec.TransactionFiltering.TransactionFiltererRPCClient.URL = gethexec.TransactionFiltererURLNone
		c.Exec.TransactionFiltering.AddressFilter.StaticList = string(hashListJSON(addressfilter.HashingSchemeRawBytesInput, staticListed))
	}))
	systest.Test(testRunAddressFilterMultiFile, withAddressLists(twoFileLists))
	systest.Test(testRunAddressFilterDirectTransferScheme(plaintextLists), systest.Named("AddressFilterDirectTransferPlaintextScheme"),
		withAddressLists(plaintextLists), withFilteringReport)
	systest.Test(testRunAddressFilterDirectTransferScheme(stringInputLists), systest.Named("AddressFilterDirectTransferStringInputScheme"),
		withAddressLists(stringInputLists), withFilteringReport)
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

// testRunAddressFilterMultiFile checks that the node filters the union of its files.
func testRunAddressFilterMultiFile(env *systest.Env) {
	lists := twoFileLists.Get(env)
	env.L2.Info.GenerateAccount("FilteredUser1")
	env.L2.Info.GenerateAccount("FilteredUser2")
	env.L2.Info.GenerateAccount("NormalUser")
	env.L2.Info.GenerateAccount("AnotherUser")
	env.L2.TransferBalance("Owner", "NormalUser", big.NewInt(1e18))

	lists.set(env, 0, env.L2.Info.GetAddress("FilteredUser1"))
	lists.set(env, 1, env.L2.Info.GetAddress("FilteredUser2"))

	tx := env.L2.Info.PrepareTx("NormalUser", "FilteredUser1", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	requireFilteredSend(env, tx, "a transfer to an address in the first file")
	tx = env.L2.Info.PrepareTx("NormalUser", "FilteredUser2", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
	requireFilteredSend(env, tx, "a transfer to an address in the second file")

	env.L2.TransferBalance("NormalUser", "AnotherUser", big.NewInt(1e12))
}

// testRunAddressFilterDirectTransferScheme checks a direct transfer against a list
// in the scheme lists serves.
func testRunAddressFilterDirectTransferScheme(lists *systest.PreBuild[*addressLists]) systest.Scenario {
	return func(env *systest.Env) {
		endpoint := filteringReport.Get(env).endpoint
		l := lists.Get(env)
		env.L2.Info.GenerateAccount("FilteredUser")
		env.L2.Info.GenerateAccount("NormalUser")
		env.L2.Info.GenerateAccount("AnotherUser")
		env.L2.TransferBalance("Owner", "NormalUser", big.NewInt(1e18))
		env.L2.TransferBalance("Owner", "FilteredUser", big.NewInt(1e18))

		l.set(env, 0, env.L2.Info.GetAddress("FilteredUser"))

		tx := env.L2.Info.PrepareTx("NormalUser", "FilteredUser", env.L2.Info.TransferGas, big.NewInt(1e12), nil)
		requireFilteredSend(env, tx, fmt.Sprintf("a transfer to an address listed under %s", l.scheme))
		checkCommonReportFields(env, nextReport(env, endpoint), tx)

		env.L2.TransferBalance("NormalUser", "AnotherUser", big.NewInt(1e12))

		env.Require(endpoint.NoReport(env.Ctx, 500*time.Millisecond))
	}
}

// addressLists is a fake S3 bucket of address lists that the node's address
// filter syncs from, one object per file.
type addressLists struct {
	backend gofakes3.Backend
	scheme  addressfilter.HashingScheme
	keys    []string
	files   []addressfilter.FileConfig
}

const addressListsBucket = "addressfilter-test"

// newAddressLists returns a pre-build that seeds files empty lists in scheme.
func newAddressLists(scheme addressfilter.HashingScheme, files int) *systest.PreBuild[*addressLists] {
	return systest.NewPreBuild(func(s *systest.PreBuildEnv) *addressLists {
		keys := make([]string, files)
		objects := make(map[string][]byte, files)
		for i := range keys {
			keys[i] = fmt.Sprintf("filtered-addresses-hashed-list-%d.json", i)
			objects[keys[i]] = hashListJSON(scheme)
		}
		endpoint, backend := s3syncertest.NewFakeS3(s.T, addressListsBucket, objects)

		fileConfigs := make([]addressfilter.FileConfig, files)
		for i, key := range keys {
			fileConfigs[i] = addressfilter.FileConfig{
				Config: s3syncer.Config{
					Config: s3client.Config{
						Region:    "us-east-1",
						AccessKey: "test-access-key",
						SecretKey: "test-secret-key",
						Endpoint:  endpoint,
					},
					Bucket:      addressListsBucket,
					ObjectKey:   key,
					ChunkSizeMB: s3syncer.DefaultS3Config.ChunkSizeMB,
					MaxRetries:  s3syncer.DefaultS3Config.MaxRetries,
					Concurrency: s3syncer.DefaultS3Config.Concurrency,
					DownloadDir: s.T.TempDir(),
				},
				PollInterval: addressfilter.DefaultFileConfig.PollInterval,
			}
		}
		return &addressLists{backend: backend, scheme: scheme, keys: keys, files: fileConfigs}
	})
}

// withAddressLists starts lists and points the node's address filter at them.
func withAddressLists(lists *systest.PreBuild[*addressLists]) systest.TestOption {
	return systest.Compose(
		systest.WithPreBuild(lists),
		systest.WithNodeConfig(func(c *systest.NodeConfig, env *systest.Env) {
			c.Exec.TransactionFiltering.Enable = true
			if c.Exec.TransactionFiltering.TransactionFiltererRPCClient.URL == "" {
				c.Exec.TransactionFiltering.TransactionFiltererRPCClient.URL = gethexec.TransactionFiltererURLNone
			}
			c.Exec.TransactionFiltering.AddressFilter.Files = lists.Get(env).files
		}),
	)
}

// set replaces file i's list with addrs and returns once the node has synced it.
func (l *addressLists) set(env *systest.Env, i int, addrs ...common.Address) {
	env.True(i >= 0 && i < len(l.keys), "file %d out of %d", i, len(l.keys))
	body := hashListJSON(l.scheme, addrs...)
	_, err := l.backend.PutObject(addressListsBucket, l.keys[i], map[string]string{},
		bytes.NewReader(body), int64(len(body)), &gofakes3.PutConditions{})
	env.Require(err)
	service := env.L2.Internals().Exec.AddressFilterService
	env.Require(service.TriggerSyncForTest(nil, env.Ctx))
	env.Equal(len(addrs), service.GetHashStore(nil, i).Size(), "file %d's list did not reach the node", i)
}

// hashListJSON is an address list in scheme, as the node reads it from S3 or
// from its static list. A plaintext list carries no salt.
func hashListJSON(scheme addressfilter.HashingScheme, addrs ...common.Address) []byte {
	hashes := make([]string, len(addrs))
	for i, addr := range addrs {
		switch scheme {
		case addressfilter.HashingSchemePlaintext:
			hashes[i] = addr.Hex()
		case addressfilter.HashingSchemeStringInput:
			hashes[i] = addressfilter.HashStringInputWithPrefix(addressfilter.GetHashStringInputPrefix(listSalt), addr).Hex()
		default:
			hashes[i] = addressfilter.HashRawBytesInput(listSalt, addr).Hex()
		}
	}
	payload := struct {
		Id            string   `json:"id"`
		Salt          string   `json:"salt,omitempty"`
		HashingScheme string   `json:"hashing_scheme"`
		Hashes        []string `json:"hashes"`
	}{
		Id:            uuid.New().String(),
		HashingScheme: string(scheme),
		Hashes:        hashes,
	}
	if scheme != addressfilter.HashingSchemePlaintext {
		payload.Salt = listSalt.String()
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err) // A struct of strings always marshals.
	}
	return data
}
