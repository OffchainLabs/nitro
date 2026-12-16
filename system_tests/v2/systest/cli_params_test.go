// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/params"
)

func TestBuildCLIParamsValidation(t *testing.T) {
	cases := []struct {
		name                                        string
		stateScheme, dbEngine                       string
		mArbOS, mStates, mDBs, mValidators, wantErr string
	}{
		{name: "valid empty"},
		{name: "bad state scheme", stateScheme: "bogus", wantErr: "invalid -systest.state-scheme"},
		{name: "bad db engine", dbEngine: "rocksdb", wantErr: "invalid -systest.db-engine"},
		{name: "bad matrix arbos", mArbOS: "30,abc", wantErr: "invalid -systest.matrix.arbos"},
		{name: "bad matrix state", mStates: "hash,bogus", wantErr: "invalid -systest.matrix.state-scheme"},
		{name: "bad matrix db", mDBs: "rocksdb", wantErr: "invalid -systest.matrix.db-engine"},
		{name: "dup matrix arbos", mArbOS: "30,30", wantErr: "duplicate -systest.matrix.arbos"},
		{name: "dup matrix state", mStates: "hash,hash", wantErr: "duplicate -systest.matrix.state-scheme"},
		{name: "dup matrix db", mDBs: "pebble,pebble", wantErr: "duplicate -systest.matrix.db-engine"},
		{name: "bad matrix validator", mValidators: "jit,prover", wantErr: "invalid -systest.matrix.validator"},
		{name: "dup matrix validator", mValidators: "jit,jit", wantErr: "duplicate -systest.matrix.validator"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := buildCLIParams("", "default", 0, c.stateScheme, c.dbEngine, c.mArbOS, c.mStates, c.mDBs, c.mValidators)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("got %v, want error containing %q", err, c.wantErr)
			}
		})
	}
}

func TestBuildCLIParamsRejectsBadGlob(t *testing.T) {
	if _, err := buildCLIParams("Transfer[", "default", 0, "", "", "", "", "", ""); err == nil {
		t.Fatal("expected error for malformed -systest.tests glob")
	} else if !strings.Contains(err.Error(), "invalid -systest.tests pattern") {
		t.Fatalf("got %v, want invalid-pattern error", err)
	}
	if _, err := buildCLIParams("Transfer*,Deploy*", "default", 0, "", "", "", "", "", ""); err != nil {
		t.Fatalf("valid globs rejected: %v", err)
	}
}

func TestBuildCLIParamsMatrixParsing(t *testing.T) {
	p, err := buildCLIParams("", "default", 0, "", "", "30,40", "hash,path", "pebble", "arbitrator,jit")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.MatrixArbOS) != 2 || p.MatrixArbOS[0] != params.ArbosVersion_30 || p.MatrixArbOS[1] != params.ArbosVersion_40 {
		t.Fatalf("MatrixArbOS = %v, want [30 40]", p.MatrixArbOS)
	}
	if len(p.MatrixStates) != 2 || len(p.MatrixDBs) != 1 {
		t.Fatalf("matrix states=%v dbs=%v, want 2 and 1", p.MatrixStates, p.MatrixDBs)
	}
	if !slices.Equal(p.MatrixValidators, []ValidatorKind{ValidatorArbitrator, ValidatorJIT}) {
		t.Fatalf("MatrixValidators = %v, want [arbitrator jit]", p.MatrixValidators)
	}
}

func TestNodesColumn(t *testing.T) {
	cases := []struct {
		name string
		opts []TestOption
		sp   scheduleParams
		want string
	}{
		{"sequencer alone", nil, scheduleParams{}, "seq"},
		{"parent chain", []TestOption{WithL1()}, scheduleParams{}, "l1 seq"},
		{"implied parent chain", []TestOption{WithModuleRoot("mel")}, scheduleParams{}, "l1 seq"},
		{"validating nodes", []TestOption{WithSequencer(Validates()), WithFollower(Validates())}, scheduleParams{}, "l1 seq(validates) follower(validates)"},
		{"follower without a parent chain", []TestOption{WithFollower()}, scheduleParams{}, "seq follower"},
		{"parent-chain faults", []TestOption{WithSequencer(ParentChainFaults()), WithFollower(ParentChainFaults())}, scheduleParams{}, "l1 seq(parent-chain-faults) follower(parent-chain-faults)"},
		{"follower roles", []TestOption{WithL1(), WithFollower(Sequences()), WithFollower(ExecutionClientOnly())}, scheduleParams{}, "l1 seq follower(sequences) follower(exec-client-only)"},
		{"validating on request", []TestOption{WithSequencer(ValidatesOnRequest()), WithFollower(ValidatesOnRequest())}, scheduleParams{}, "l1 seq(validates-on-request) follower(validates-on-request)"},
		{"late follower", []TestOption{WithL1(), WithFollower(StartsLater())}, scheduleParams{}, "l1 seq follower(starts-later)"},
		{"follower expecting a fatal", []TestOption{WithL1(), WithFollower(ExpectsFatal())}, scheduleParams{}, "l1 seq follower(expects-fatal)"},
		{"staking", []TestOption{WithFollower(Stakes())}, scheduleParams{}, "l1 seq follower(stakes)"},
		{"staking sequencer", []TestOption{WithSequencer(Stakes()), WithFollower()}, scheduleParams{}, "l1 seq(stakes) follower"},
		{"two stakers", []TestOption{WithFollower(Stakes()), WithFollower(Stakes())}, scheduleParams{}, "l1 seq follower(stakes) follower(stakes)"},
		{"external follower", []TestOption{WithL1()}, scheduleParams{FollowerExec: "arb-reth"}, "l1 seq follower(external)"},
		{"external exec-client-only follower", []TestOption{WithL1(), WithFollower(ExecutionClientOnly())}, scheduleParams{FollowerExec: "arb-reth"}, "l1 seq follower(external,exec-client-only)"},
		{"external parent-chain-only follower", []TestOption{WithFollower(ParentChainOnly())}, scheduleParams{FollowerExec: "arb-reth"}, "l1 seq follower(external,parent-chain-only)"},
		{"external first of two followers", []TestOption{WithFollower(ParentChainOnly()), WithFollower()}, scheduleParams{FollowerExec: "arb-reth"}, "l1 seq follower(external,parent-chain-only) follower"},
		{"L3", []TestOption{WithL1(), WithL3(), WithL3Follower()}, scheduleParams{}, "l1 seq l3 l3-follower"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := newBuilder()
			b.name = "X"
			Compose(c.opts...)(b)
			b.validate()
			out := expandMatrix(b, c.sp)
			if got := nodesColumn(out[0]); got != c.want {
				t.Fatalf("nodesColumn = %q, want %q", got, c.want)
			}
		})
	}
}

func TestParseExecClients(t *testing.T) {
	cases := []struct {
		list, followerExec string
		want               []execClient
		wantErr            bool
	}{
		{"", "", nil, false},
		{"geth", "", []execClient{execClientGeth}, false},
		{"geth,reth", "arb-reth", []execClient{execClientGeth, execClientReth}, false},
		{"reth", "", nil, true},
		{"besu", "arb-reth", nil, true},
		{"geth,geth", "", nil, true},
	}
	for _, c := range cases {
		got, err := parseExecClients(c.list, c.followerExec)
		if (err != nil) != c.wantErr || !slices.Equal(got, c.want) {
			t.Errorf("parseExecClients(%q, %q) = %v, %v; want %v, error %v", c.list, c.followerExec, got, err, c.want, c.wantErr)
		}
	}
}
