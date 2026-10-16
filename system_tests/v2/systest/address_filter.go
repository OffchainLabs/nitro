// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/johannesboyne/gofakes3"

	"github.com/ethereum/go-ethereum/common"

	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/util/s3client"
	"github.com/offchainlabs/nitro/util/s3syncer"
	"github.com/offchainlabs/nitro/util/s3syncer/s3syncertest"
)

const (
	addressFilterBucket    = "addressfilter-test"
	addressFilterObjectKey = "filtered-addresses-hashed-list.json"
)

var addressFilterSalt = uuid.MustParse("3ccf0cbf-b23f-47ba-9c2f-4e7bd672b4c7")

// newAddressFilter returns a nil backend and a no-op check unless spec asks for a
// filter. The fake S3 has to exist before the build because the node syncs the
// bucket in Initialize. check errors if a config hook replaced the filter's Files.
func newAddressFilter(t *testing.T, spec Spec, execCfg *gethexec.Config) (backend gofakes3.Backend, check func(*gethexec.Config) error) {
	t.Helper()
	if !spec.AddressFilter {
		return nil, func(*gethexec.Config) error { return nil }
	}
	emptyList, err := hashListJSON(nil)
	if err != nil {
		t.Fatalf("empty address filter list: %v", err)
	}
	endpoint, backend := s3syncertest.NewFakeS3(t, addressFilterBucket,
		map[string][]byte{addressFilterObjectKey: emptyList})

	filtering := &execCfg.TransactionFiltering
	filtering.Enable = true
	if filtering.TransactionFiltererRPCClient.URL == "" {
		filtering.TransactionFiltererRPCClient.URL = gethexec.TransactionFiltererURLNone
	}
	filtering.AddressFilter.Files = []addressfilter.FileConfig{{
		Config: s3syncer.Config{
			Config: s3client.Config{
				Region:    "us-east-1",
				AccessKey: "test-access-key",
				SecretKey: "test-secret-key",
				Endpoint:  endpoint,
			},
			Bucket:      addressFilterBucket,
			ObjectKey:   addressFilterObjectKey,
			ChunkSizeMB: s3syncer.DefaultS3Config.ChunkSizeMB,
			MaxRetries:  s3syncer.DefaultS3Config.MaxRetries,
			Concurrency: s3syncer.DefaultS3Config.Concurrency,
			DownloadDir: t.TempDir(),
		},
		PollInterval: addressfilter.DefaultFileConfig.PollInterval,
	}}
	files := slices.Clone(filtering.AddressFilter.Files)
	return backend, func(execCfg *gethexec.Config) error {
		if !reflect.DeepEqual(execCfg.TransactionFiltering.AddressFilter.Files, files) {
			return errors.New("systest: WithAddressFilter conflicts with a config hook that sets AddressFilter.Files")
		}
		return nil
	}
}

// SetFilteredAddresses replaces the filtered set with addrs and returns once
// the node has synced it. Only a WithAddressFilter scenario's sequencer has a filter.
func (h *L2Handle) SetFilteredAddresses(addrs ...common.Address) {
	e := h.e
	e.t.Helper()
	e.NotNil(h.addressFilter, "%s has no address filter; the scenario needs WithAddressFilter", h.name)
	body, err := hashListJSON(addrs)
	e.Require(err)
	_, err = h.addressFilter.PutObject(addressFilterBucket, addressFilterObjectKey, map[string]string{},
		bytes.NewReader(body), int64(len(body)), &gofakes3.PutConditions{})
	e.Require(err)
	service := h.ExecNode.AddressFilterService
	e.Require(service.TriggerSyncForTest(nil, e.Ctx))
	e.Equal(len(addrs), service.GetHashStore(nil, 0).Size(), "filter list did not reach the node")
}

func hashListJSON(addrs []common.Address) ([]byte, error) {
	hashes := make([]string, len(addrs))
	for i, addr := range addrs {
		hashes[i] = addressfilter.HashRawBytesInput(addressFilterSalt, addr).Hex()
	}
	return json.Marshal(struct {
		Id            string   `json:"id"`
		Salt          string   `json:"salt"`
		HashingScheme string   `json:"hashing_scheme"`
		Hashes        []string `json:"hashes"`
	}{
		Id:            uuid.New().String(),
		Salt:          addressFilterSalt.String(),
		HashingScheme: string(addressfilter.HashingSchemeRawBytesInput),
		Hashes:        hashes,
	})
}
