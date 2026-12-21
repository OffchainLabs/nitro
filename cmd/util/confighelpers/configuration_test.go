// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package confighelpers

import (
	"encoding/json"
	"testing"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/stretchr/testify/require"
)

func TestDumpConfigRedactsURLPassword(t *testing.T) {
	for _, tc := range []struct {
		configURL string
		want      string
	}{
		{configURL: "https://user:secret@example.com/config.json", want: "https://user:xxxxx@example.com/config.json"}, // #nosec G101
		{configURL: "https://example.com/config.json", want: "https://example.com/config.json"},
	} {
		k := koanf.New(".")
		config := map[string]interface{}{"conf.url": tc.configURL}
		require.NoError(t, k.Load(confmap.Provider(config, "."), nil))

		dump, err := dumpConfig(k, nil)
		require.NoError(t, err)
		var dumped struct {
			Conf struct {
				URL string `json:"url"`
			} `json:"conf"`
		}
		require.NoError(t, json.Unmarshal(dump, &dumped))
		require.Equal(t, tc.want, dumped.Conf.URL)
	}
}
