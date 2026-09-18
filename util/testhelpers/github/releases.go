// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
package github

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/google/go-github/v62/github"
	"golang.org/x/oauth2"
)

var wasmRootExp = regexp.MustCompile(`\*\*WAVM Module Root\*\*: (0x[a-f0-9]{64})`)

var RequiredMachineAssets = []string{
	"machine.v2.wavm.br",
	"replay.wasm",
	"forward.wasm",
	"program_exec.wasm",
	"user_host.wasm",
}

type ConsensusRelease struct {
	ArbosVersion   uint64
	WavmModuleRoot string
	Assets         map[string]url.URL
}

func (cr *ConsensusRelease) RequiredAssets() (map[string]url.URL, error) {
	assets := make(map[string]url.URL, len(RequiredMachineAssets))
	for _, name := range RequiredMachineAssets {
		assetURL, ok := cr.Assets[name]
		if !ok || assetURL.String() == "" {
			return nil, fmt.Errorf("consensus-v%d release is missing machine asset: %s", cr.ArbosVersion, name)
		}
		assets[name] = assetURL
	}
	return assets, nil
}

func getAuthGitClient(ctx context.Context) *github.Client {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return github.NewClient(nil)
	}
	tokenSource := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
	return github.NewClient(oauth2.NewClient(ctx, tokenSource))
}

// NitroReleases returns the most recent 50 releases of the Nitro repository.
func NitroReleases(ctx context.Context) ([]*github.RepositoryRelease, error) {
	client := getAuthGitClient(ctx)
	opts := &github.ListOptions{
		PerPage: 100,
	}
	releases, _, err := client.Repositories.ListReleases(ctx, "OffchainLabs", "nitro", opts)
	return releases, err
}

// LatestConsensusRelease returns data about the latest consensus release.
func LatestConsensusRelease(ctx context.Context) (*ConsensusRelease, error) {
	releases, err := NitroReleases(ctx)
	if err != nil {
		return nil, err
	}
	var found *ConsensusRelease
	for _, release := range releases {
		if strings.HasPrefix(release.GetTagName(), "consensus") && !release.GetPrerelease() {
			if found, err = fromRelease(release); err != nil {
				return nil, err
			}
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no consensus release found")
	}
	return found, nil
}

func fromRelease(release *github.RepositoryRelease) (*ConsensusRelease, error) {
	// TODO(eljobe): Consider making the module-root.txt a release asset.
	// This is currently brittle because it relies on the release body format.
	matches := wasmRootExp.FindStringSubmatch(release.GetBody())
	if len(matches) != 2 {
		return nil, fmt.Errorf("no WAVM module root found in release body")
	}
	wavmModuleRoot := matches[1]
	assets := make(map[string]url.URL, len(release.Assets))
	for _, asset := range release.Assets {
		assetURL, err := url.Parse(asset.GetBrowserDownloadURL())
		if err != nil {
			return nil, fmt.Errorf("parsing download URL of asset %s: %w", asset.GetName(), err)
		}
		assets[asset.GetName()] = *assetURL
	}
	var arbosVersion uint64
	if _, err := fmt.Sscanf(release.GetTagName(), "consensus-v%d", &arbosVersion); err != nil {
		return nil, fmt.Errorf("error identifying arbosVersion number from consensus release's tagName: %w", err)
	}
	return &ConsensusRelease{
		ArbosVersion:   arbosVersion,
		WavmModuleRoot: wavmModuleRoot,
		Assets:         assets,
	}, nil
}
