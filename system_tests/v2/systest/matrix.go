// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"fmt"
	"log"
	"maps"
	"strings"

	"github.com/offchainlabs/nitro/util/containers"
)

// Matrix expansion model
//
// A test can declare multiple axes (ArbOS version, state scheme, db engine, DA mode, validator).
// The runner expands one scheduled test per cell in the cartesian product of
// axis variants. Example: MatrixArbOS(30, 40) × MatrixStateScheme("hash") =
// two scheduled tests (arbos30/hash, arbos40/hash).
//
// scheduleParams matrix axes can supply variants at runtime;
// they override a declared axis on the same key unless the test pinned the
// axis with WithArbOS / WithStateScheme / WithDBEngine / WithValidatorKind. No param
// supplies DA modes, and only params supply the execution client.
// The validator axis applies only to a test that validates.

// axis identifies one matrix dimension over which a test can be expanded.
// Possible values: ArbOS version, state scheme, db engine, DA mode, validator, execution
// client. Used as the key into builder.dims so pin/matrix conflict detection is a single
// map lookup.
type axis int

const (
	axisArbOS axis = iota
	axisStateScheme
	axisDBEngine
	axisValidator
	axisDA
	axisExecClient
)

// axisOrder is the deterministic iteration order for matrix expansion —
// guarantees stable subtest names across runs.
var axisOrder = []axis{axisArbOS, axisStateScheme, axisDBEngine, axisDA, axisValidator, axisExecClient}

// axisVariant is one value along an axis: a display name plus a mutator that
// applies the value to a cloned builder during expansion.
type axisVariant struct {
	name  string
	apply func(*builder)
}

func mkArbOSAxis(vs []uint64) []axisVariant {
	var out []axisVariant
	for _, v := range vs {
		out = append(out, axisVariant{
			name:  fmt.Sprintf("arbos%d", v),
			apply: func(b *builder) { b.arbOS = containers.Some(v) },
		})
	}
	return out
}

func mkStateSchemeAxis(ss []StateScheme) []axisVariant {
	var out []axisVariant
	for _, s := range ss {
		out = append(out, axisVariant{
			name:  string(s),
			apply: func(b *builder) { b.stateScheme = containers.Some(s) },
		})
	}
	return out
}

func mkDBEngineAxis(es []DBEngine) []axisVariant {
	var out []axisVariant
	for _, e := range es {
		out = append(out, axisVariant{
			name:  string(e),
			apply: func(b *builder) { b.dbEngine = containers.Some(e) },
		})
	}
	return out
}

func mkDAAxis(ms []DAMode) []axisVariant {
	var out []axisVariant
	for _, m := range ms {
		out = append(out, axisVariant{
			name:  string(m),
			apply: func(b *builder) { applyDA(b, m) },
		})
	}
	return out
}

func mkValidatorAxis(ks []ValidatorKind) []axisVariant {
	var out []axisVariant
	for _, k := range ks {
		out = append(out, axisVariant{
			name:  string(k),
			apply: func(b *builder) { b.validator = containers.Some(k) },
		})
	}
	return out
}

func mkExecClientAxis(cs []execClient, rethPath string) []axisVariant {
	var out []axisVariant
	for _, c := range cs {
		if c == execClientReth && rethPath == "" {
			panic("systest: a reth run needs -systest.follower-exec")
		}
		out = append(out, axisVariant{
			name:  string(c),
			apply: func(b *builder) { b.useExecClient(c, rethPath) },
		})
	}
	return out
}

func expandMatrix(base *builder, sp scheduleParams) []scheduledTest {
	dims := effectiveAxes(base, sp)

	total := 1
	for _, variants := range dims {
		total *= len(variants)
	}
	if total == 0 {
		panic(fmt.Sprintf("systest: matrix axis with zero variants for test %q", base.name))
	}
	idx := make([]int, len(dims))
	var out []scheduledTest
	for n := range total {
		// Decode cell number n as a mixed-radix number: digit i selects the
		// variant on axis i, rightmost axis fastest.
		rem := n
		for i := len(dims) - 1; i >= 0; i-- {
			idx[i] = rem % len(dims[i])
			rem /= len(dims[i])
		}
		clone := base.clone()
		var parts []string
		for i, variants := range dims {
			v := variants[idx[i]]
			v.apply(clone)
			parts = append(parts, v.name)
		}
		clone.mergeParams(sp)
		checks := append(clone.harnessChecks(), clone.checks...)
		reason, optedOut := clone.shouldSkip(sp)
		out = append(out, scheduledTest{
			Spec:       clone.freeze(strings.Join(parts, "/")),
			Scenario:   base.scenario,
			Setups:     clone.setups,
			Checks:     checks,
			SkipReason: reason,
			OptedOut:   optedOut,
			pkgPath:    base.pkgPath,
			overrides:  overrides{NodeConfig: clone.nodeConfig, Sequencer: clone.sequencer, InitData: clone.initDataOverrides, ChainConfig: clone.chainConfigOverrides, RollupConfig: clone.rollupConfigOverrides, Followers: clone.followers, L3Followers: clone.l3Followers, L3RollupConfig: clone.l3RollupConfig, preBuilds: clone.preBuilds, coordinator: clone.coordinator},
		})
	}
	return out
}

// effectiveAxes returns the declared axes plus any params-driven matrix axes,
// emitted in deterministic axisOrder. A params matrix overrides a declared axis
// on the same key, but only when the axis isn't pinned by the test.
func effectiveAxes(base *builder, sp scheduleParams) [][]axisVariant {
	merged := maps.Clone(base.dims)
	if merged == nil {
		merged = map[axis][]axisVariant{}
	}
	replaceAxis := func(ax axis, name string, variants []axisVariant) {
		if _, declared := merged[ax]; declared {
			log.Printf("systest: matrix param %s overrides declared matrix for test %q", name, base.name)
		}
		merged[ax] = variants
	}
	if len(sp.MatrixArbOS) > 0 && base.arbOS.IsNone() {
		replaceAxis(axisArbOS, "arbos", mkArbOSAxis(sp.MatrixArbOS))
	}
	if len(sp.MatrixStates) > 0 && base.stateScheme.IsNone() {
		replaceAxis(axisStateScheme, "state-scheme", mkStateSchemeAxis(sp.MatrixStates))
	}
	if len(sp.MatrixDBs) > 0 && base.dbEngine.IsNone() {
		replaceAxis(axisDBEngine, "db-engine", mkDBEngineAxis(sp.MatrixDBs))
	}
	if len(sp.MatrixValidators) > 0 && base.validator.IsNone() && base.usesValnode() {
		replaceAxis(axisValidator, "validator", mkValidatorAxis(sp.MatrixValidators))
	}
	clients := sp.MatrixExecClients
	if len(clients) == 0 && sp.FollowerExec != "" {
		clients = []execClient{execClientReth}
	}
	if len(clients) > 0 {
		merged[axisExecClient] = mkExecClientAxis(clients, sp.FollowerExec)
	}
	var out [][]axisVariant
	for _, ax := range axisOrder {
		if v, ok := merged[ax]; ok {
			out = append(out, v)
		}
	}
	return out
}
