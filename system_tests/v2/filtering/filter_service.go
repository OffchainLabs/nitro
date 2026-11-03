// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package filtering

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/ethereum/go-ethereum/common"

	filteringreportapi "github.com/offchainlabs/nitro/cmd/filtering-report/api"
	"github.com/offchainlabs/nitro/cmd/filtering-report/signer/signertest"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/execution"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/execution/gethexec/addressfilter"
	"github.com/offchainlabs/nitro/system_tests/v2/systest"
	"github.com/offchainlabs/nitro/util/s3client"
	"github.com/offchainlabs/nitro/util/s3syncer"
	"github.com/offchainlabs/nitro/util/sqsclient"
)

func init() {
	systest.Test(testRunSyncBlockedUntilFilteringReady, systest.WithNodeConfig(func(c *systest.NodeConfig, _ *systest.Env) {
		c.Exec.SyncMonitor.MsgLag = time.Hour
	}))
	systest.Test(testRunPeriodicFilterSetIDReporting, withFilterSetReports)
}

type filterSetReportService struct {
	rpcURL  string
	reports chan addressfilter.FilterSetIDsReport
}

// filterSetReports starts a filtering-report service that signs the sequencer's
// filter-set ID reports and posts them to an endpoint feeding the result's channel.
var filterSetReports = systest.NewPreBuild(func(s *systest.PreBuildEnv) filterSetReportService {
	pair := signertest.NewSigningPair(s.T)
	reports := make(chan addressfilter.FilterSetIDsReport, 100)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType := r.Header.Get("Content-Type"); r.Method != http.MethodPost || contentType != "application/json" {
			s.T.Errorf("filter-set IDs report sent as %s with content type %q", r.Method, contentType)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var report addressfilter.FilterSetIDsReport
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = pair.Verifier.VerifyHTTPRequest(r, body)
		}
		if err == nil {
			err = json.Unmarshal(body, &report)
		}
		if err != nil {
			s.T.Errorf("filter-set IDs report: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case reports <- report:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	s.T.Cleanup(endpoint.Close)
	stack := filteringreportapi.NewTestStack(s.T, &sqsclient.MockQueueClient{},
		&genericconf.HTTPClientConfig{URL: endpoint.URL, Timeout: genericconf.HTTPClientConfigDefault.Timeout}, pair.Signer)
	return filterSetReportService{rpcURL: stack.HTTPEndpoint(), reports: reports}
})

var withFilterSetReports = systest.Compose(
	systest.WithPreBuild(filterSetReports),
	systest.WithNodeConfig(func(c *systest.NodeConfig, env *systest.Env) {
		c.Exec.TransactionFiltering.FilteringReportRPCClient.URL = filterSetReports.Get(env).rpcURL
		c.Exec.Sequencer.FilterSetReportingInterval = 200 * time.Millisecond
	}),
)

func testRunSyncBlockedUntilFilteringReady(env *systest.Env) {
	// The syncer pushes its own sync data as it starts. Stopping it waits that push out
	// and keeps a later one from replacing the data set below.
	env.L2.Consensus().ConsensusExecutionSyncer.StopAndWait()
	exec := env.L2.Internals().Exec
	exec.SyncMonitor.SetConsensusSyncData(&execution.ConsensusSyncData{Synced: true, MaxMessageCount: 1, UpdatedAt: time.Now()})
	env.True(exec.SyncMonitor.Synced(env.Ctx), "the sync monitor should be synced")

	service := newFilterService(env, 1, "")
	exec.Sequencer.SetAddressFilterServiceForTest(nil, service)
	env.False(exec.Sequencer.FilteringReady(), "filtering shouldn't be ready before its list loads")
	env.False(exec.Synced(env.Ctx), "the node shouldn't be synced before filtering is ready")

	storeFilterSet(env, service, 0, uuid.New())
	env.True(exec.Sequencer.FilteringReady(), "filtering should be ready once its list loads")
	env.True(exec.Synced(env.Ctx), "the node should be synced once filtering is ready")
}

// testRunPeriodicFilterSetIDReporting requires an active sequencer to keep reporting
// its current filter-set IDs, and a paused one to report none.
func testRunPeriodicFilterSetIDReporting(env *systest.Env) {
	reports := filterSetReports.Get(env).reports
	seq := env.L2.Internals().Exec.Sequencer
	chainID := env.L2.ChainID().Uint64()
	staticID := uuid.New()
	service := newFilterService(env, 2, fmt.Sprintf(`{"id":%q,"hashing_scheme":"plaintext","hashes":[]}`, staticID))
	seq.SetAddressFilterServiceForTest(nil, service)
	file0, file1 := uuid.New(), uuid.New()
	storeFilterSet(env, service, 0, file0)
	storeFilterSet(env, service, 1, file1)

	// nextReportWith skips reports of earlier IDs, which ticks before a change still send.
	nextReportWith := func(ids ...uuid.UUID) addressfilter.FilterSetIDsReport {
		var found addressfilter.FilterSetIDsReport
		env.WaitFor(fmt.Sprintf("a report of filter sets %v", ids), func() bool {
			for {
				select {
				case report := <-reports:
					if slices.Equal(ids, report.FilterSetIDs) {
						found = report
						return true
					}
				default:
					return false
				}
			}
		})
		env.Equal(chainID, found.ChainID, "chain ID")
		env.False(found.ReportedAt.IsZero(), "reported-at should be set")
		return found
	}
	first := nextReportWith(file0, file1, staticID)
	file0 = uuid.New()
	storeFilterSet(env, service, 0, file0)
	second := nextReportWith(file0, file1, staticID)
	env.False(second.ReportedAt.Before(first.ReportedAt), "reports should go out in order")

	// A tick already past its active check when Pause returns can still report.
	seq.Pause()
	waitForNextReportTick(env, seq)
	for len(reports) > 0 {
		<-reports
	}
	file0 = uuid.New()
	storeFilterSet(env, service, 0, file0)
	waitForNextReportTick(env, seq)
	env.Len(reports, 0, "a paused sequencer shouldn't report")

	seq.Activate()
	nextReportWith(file0, file1, staticID)
}

// waitForNextReportTick waits for seq to finish its next filter-set reporting tick, which
// may be one already running.
func waitForNextReportTick(env *systest.Env, seq *gethexec.Sequencer) {
	tick := seq.FilterSetReportTicksForTesting() + 1
	env.WaitFor(fmt.Sprintf("filter-set reporting tick %d", tick), func() bool { return seq.FilterSetReportTicksForTesting() >= tick })
}

// newFilterService returns an address-filter service with the given number of file
// lists, which it never syncs from S3, so the scenario stores each list itself.
func newFilterService(env *systest.Env, files int, staticList string) *addressfilter.FilterService {
	config := &addressfilter.Config{StaticList: staticList, CacheSize: 100, AddressCheckerWorkerCount: 1, AddressCheckerQueueSize: 10}
	for i := range files {
		config.Files = append(config.Files, addressfilter.FileConfig{
			Config: s3syncer.Config{
				Config:      s3client.Config{Region: "us-east-1"},
				Bucket:      "test-bucket",
				ObjectKey:   fmt.Sprintf("test-key-%d", i),
				DownloadDir: env.TempDir(),
			},
			PollInterval: addressfilter.DefaultFileConfig.PollInterval,
		})
	}
	service, err := addressfilter.NewFilterService(config)
	env.Require(err)
	return service
}

// storeFilterSet loads an empty filter set with id into service's file-th list.
func storeFilterSet(env *systest.Env, service *addressfilter.FilterService, file int, id uuid.UUID) {
	env.Require(service.GetHashStore(nil, file).Store(id.String(), 0, func(func(common.Hash)) (*addressfilter.ListMeta, error) {
		return &addressfilter.ListMeta{ID: id, Salt: listSalt, Scheme: addressfilter.HashingSchemeRawBytesInput}, nil
	}))
}
