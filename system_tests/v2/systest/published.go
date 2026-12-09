// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package systest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"sync"

	"github.com/ethereum/go-ethereum/common"
)

// Release is a consensus release whose machine the Dockerfile downloads.
type Release struct {
	Tag string
	// Machine is the release's directory under target/machines, for WithModuleRoot.
	Machine string
	ArbOS   uint64
}

// A pre-release tag such as consensus-v61-rc.2 doesn't match, because master may still change
// that ArbOS version. Keep in sync with scripts/download-published-machine.sh.
var dockerfileMachine = regexp.MustCompile(`(?m)^RUN[ \t]+\./download-machine\.sh[ \t]+(consensus-v(\d+)(?:\.\d+)*)[ \t]+(0x[0-9a-fA-F]{64})`)

// PublishedRelease returns the newest consensus release whose machine the Dockerfile downloads.
// Panics if the Dockerfile names none.
func PublishedRelease() Release { return publishedRelease() }

var publishedRelease = sync.OnceValue(func() Release {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		panic("systest: no caller to find the Dockerfile from")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "Dockerfile"))
	if err != nil {
		panic(fmt.Sprintf("systest: %v", err))
	}
	r, err := lastDockerfileRelease(string(data))
	if err != nil {
		panic(err)
	}
	return r
})

func lastDockerfileRelease(dockerfile string) (Release, error) {
	matches := dockerfileMachine.FindAllStringSubmatch(dockerfile, -1)
	if len(matches) == 0 {
		return Release{}, errors.New("systest: the Dockerfile downloads no consensus machine")
	}
	m := matches[len(matches)-1]
	arbOS, err := strconv.ParseUint(m[2], 10, 64)
	if err != nil {
		return Release{}, fmt.Errorf("systest: ArbOS version in %s: %w", m[1], err)
	}
	return Release{Tag: m[1], Machine: common.HexToHash(m[3]).Hex(), ArbOS: arbOS}, nil
}

// WithPublishedMachine deploys and validates on PublishedRelease's machine, at the release's ArbOS
// version or a lower one a flag names. A test that needs a later version composes WithModuleRoot.
func WithPublishedMachine() TestOption {
	r := PublishedRelease()
	return func(b *builder) {
		WithModuleRoot(r.Machine)(b)
		MaxArbOS(r.ArbOS)(b)
	}
}
