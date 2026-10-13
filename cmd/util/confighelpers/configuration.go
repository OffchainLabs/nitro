// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package confighelpers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/knadh/koanf"
	"github.com/knadh/koanf/parsers/json"
	"github.com/knadh/koanf/providers/confmap"
	"github.com/knadh/koanf/providers/env"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/providers/posflag"
	"github.com/knadh/koanf/providers/rawbytes"
	"github.com/knadh/koanf/providers/s3"
	"github.com/mitchellh/mapstructure"
	"github.com/spf13/pflag"

	"github.com/offchainlabs/nitro/nitroversion"
)

func ApplyOverrides(ctx context.Context, f *pflag.FlagSet, k *koanf.Koanf) error {
	// Apply command line options and environment variables
	if err := applyOverrideOverrides(f, k); err != nil {
		return err
	}

	configURL := k.String("conf.url")
	loadS3 := len(k.String("conf.s3.secret-key")) != 0
	if loadS3 && len(configURL) > 0 {
		return errors.New("conf.s3 and conf.url are mutually exclusive")
	}

	// Load configuration file from S3 if setup
	if loadS3 {
		if err := loadS3Variables(k); err != nil {
			return fmt.Errorf("error loading S3 settings: %w", err)
		}

		if err := applyOverrideOverrides(f, k); err != nil {
			return err
		}
	}

	// Load configuration file from URL if setup
	if len(configURL) > 0 {
		if err := loadURLConfig(ctx, k, configURL, k.Duration("conf.url-timeout"), k.Int("conf.url-max-size")); err != nil {
			return fmt.Errorf("error loading config from URL: %w", err)
		}

		if err := applyOverrideOverrides(f, k); err != nil {
			return err
		}
	}

	// Local config file overrides S3 or URL config file
	configFiles := k.Strings("conf.file")
	for _, configFile := range configFiles {
		if len(configFile) > 0 {
			if err := k.Load(file.Provider(configFile), json.Parser()); err != nil {
				return fmt.Errorf("error loading local config file: %w", err)
			}

			if err := applyOverrideOverrides(f, k); err != nil {
				return err
			}
		}
	}

	if k.String("conf.url") != configURL {
		return errors.New("conf.url must be set on the command line, in conf.string or through an environment variable, not in a config file")
	}

	return nil
}

// applyOverrideOverrides for configuration values that need to be re-applied for each configuration item applied
func applyOverrideOverrides(f *pflag.FlagSet, k *koanf.Koanf) error {
	// Command line overrides config file or config string
	if err := k.Load(posflag.Provider(f, ".", k), nil); err != nil {
		return fmt.Errorf("error loading command line config: %w", err)
	}

	// Config string overrides any config file
	configString := k.String("conf.string")
	if len(configString) > 0 {
		if err := k.Load(rawbytes.Provider([]byte(configString)), json.Parser()); err != nil {
			return fmt.Errorf("error loading config string config: %w", err)
		}

		// Command line overrides config file or config string
		if err := k.Load(posflag.Provider(f, ".", k), nil); err != nil {
			return fmt.Errorf("error loading command line config: %w", err)
		}
	}

	// Environment variables overrides config files or command line options
	if err := loadEnvironmentVariables(k); err != nil {
		return fmt.Errorf("error loading environment variables: %w", err)
	}

	return nil
}

var envvarsToSplitOnComma map[string]any = map[string]any{
	"auth.api":                              struct{}{},
	"auth.origins":                          struct{}{},
	"chain.info-files":                      struct{}{},
	"conf.file":                             struct{}{},
	"execution.secondary-forwarding-target": struct{}{},
	"execution.sequencer.sender-whitelist":  struct{}{},
	"graphql.corsdomain":                    struct{}{},
	"graphql.vhosts":                        struct{}{},
	"http.api":                              struct{}{},
	"http.corsdomain":                       struct{}{},
	"http.vhosts":                           struct{}{},
	"node.batch-poster.data-poster.blob-tx-replacement-times":        time.Duration(0),
	"node.batch-poster.data-poster.replacement-times":                time.Duration(0),
	"node.data-availability.rest-aggregator.urls":                    struct{}{},
	"node.feed.input.secondary-url":                                  struct{}{},
	"node.feed.input.url":                                            struct{}{},
	"node.feed.input.verify.allowed-addresses":                       struct{}{},
	"node.seq-coordinator.signer.ecdsa.allowed-addresses":            struct{}{},
	"node.staker.batch-poster.data-poster.blob-tx-replacement-times": time.Duration(0),
	"node.staker.batch-poster.data-poster.replacement-times":         time.Duration(0),
	"p2p.bootnodes":       struct{}{},
	"p2p.bootnodes-v5":    struct{}{},
	"validation.api-auth": struct{}{},
	"validation.arbitrator.redis-validation-server-config.module-roots": struct{}{},
	"validation.wasm.allowed-wasm-module-roots":                         struct{}{},
	"ws.api":     struct{}{},
	"ws.origins": struct{}{},
}

func loadEnvironmentVariables(k *koanf.Koanf) error {
	envPrefix := k.String("conf.env-prefix")
	if len(envPrefix) != 0 {
		return k.Load(env.ProviderWithValue(envPrefix+"_", ".", func(key string, v string) (string, interface{}) {
			// FOO__BAR -> foo-bar to handle dash in config names
			key = strings.ReplaceAll(strings.ToLower(
				strings.TrimPrefix(key, envPrefix+"_")), "__", "-")
			key = strings.ReplaceAll(key, "_", ".")

			if value, found := envvarsToSplitOnComma[key]; found {
				// If there are commas in the value, split the value into a slice.
				if _, ok := value.(time.Duration); ok {
					// Special case for time.Duration
					// v[1:len(v)-1] removes the '[' , ']' around the string
					durationStrings := strings.Split(v[1:len(v)-1], ",")
					var durations []time.Duration
					for _, durationString := range durationStrings {
						duration, err := time.ParseDuration(durationString)
						if err != nil {
							return key, nil
						}
						durations = append(durations, duration)
					}
					return key, durations
				}
				if strings.Contains(v, ",") {
					return key, strings.Split(v, ",")

				}
			}

			return key, v
		}), nil)
	}

	return nil
}

func loadS3Variables(k *koanf.Koanf) error {
	return k.Load(s3.Provider(s3.Config{
		AccessKey: k.String("conf.s3.access-key"),
		SecretKey: k.String("conf.s3.secret-key"),
		Region:    k.String("conf.s3.region"),
		Bucket:    k.String("conf.s3.bucket"),
		ObjectKey: k.String("conf.s3.object-key"),
	}), nil)
}

// Don't add the URL to returned errors: it may carry a password, which net/http redacts in its own errors.
func loadURLConfig(ctx context.Context, k *koanf.Koanf, configURL string, timeout time.Duration, maxSize int) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, configURL, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	var body io.Reader = resp.Body
	if maxSize > 0 {
		body = io.LimitReader(resp.Body, int64(maxSize)+1)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if maxSize > 0 && len(data) > maxSize {
		return fmt.Errorf("config is larger than conf.url-max-size (%d bytes)", maxSize)
	}
	return k.Load(rawbytes.Provider(data), json.Parser())
}

var ErrVersion = errors.New("configuration: version requested")

func PrintErrorAndExit(err error, usage func(string)) {
	fmt.Println(nitroversion.Current())
	if err != nil && errors.Is(err, ErrVersion) {
		// Already printed version, just exit
		os.Exit(0)
	}
	if !errors.Is(err, nitroversion.ErrInvalidVersionRange) && !errors.Is(err, nitroversion.ErrUnsupportedVersion) {
		usage(os.Args[0])
	}
	if err != nil && !errors.Is(err, pflag.ErrHelp) {
		fmt.Printf("\nFatal configuration error: %s\n", err.Error())
		os.Exit(1)
	} else {
		os.Exit(0)
	}
}

func devFlagArgs() []string {
	args := []string{
		"--init.dev-init",
		"--init.dev-init-address", "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E",
		"--node.dangerous.no-l1-listener",
		"--node.parent-chain-reader.enable=false",
		"--parent-chain.id=1337",
		"--chain.id=412346",
		"--persistent.chain", "/tmp/dev-test",
		"--node.sequencer",
		"--execution.sequencer.enable",
		"--execution.stylus-target.allow-offchain-activation",
		"--node.dangerous.no-sequencer-coordinator",
		"--node.staker.enable=false",
		"--init.empty=false",
		"--http.port", "8547",
		"--http.addr", "127.0.0.1",
		"--http.api=net,web3,eth,arb,arbdebug,debug",
		"--node.transaction-streamer.track-block-metadata-from=1",
	}
	return args
}

func BeginCommonParse(ctx context.Context, f *pflag.FlagSet, args []string) (*koanf.Koanf, error) {
	return BeginCommonParseWithVersion(ctx, f, args, nitroversion.Current())
}

// BeginCommonParseWithVersion parses common configuration using an explicitly
// supplied Nitro version. Tests can use this without mutating process-global
// version state.
func BeginCommonParseWithVersion(ctx context.Context, f *pflag.FlagSet, args []string, version nitroversion.Version) (*koanf.Koanf, error) {
	var expandedArgs []string
	for _, arg := range args {
		if arg == "--version" || arg == "-v" {
			return nil, ErrVersion
		} else if arg == "--dev" {
			expandedArgs = append(expandedArgs, devFlagArgs()...)
		} else {
			expandedArgs = append(expandedArgs, arg)
		}
	}
	if err := f.Parse(expandedArgs); err != nil {
		return nil, err
	}

	if f.NArg() != 0 {
		// Unexpected number of parameters
		return nil, fmt.Errorf("unexpected parameter: %s", f.Arg(0))
	}

	var k = koanf.New(".")

	// Initial application of command line parameters and environment variables so other methods can be applied
	if err := ApplyOverrides(ctx, f, k); err != nil {
		return nil, err
	}

	// Check the nitro version range the configuration declares before any other
	// field is interpreted, so that a configuration written for a different
	// nitro version reports that rather than surfacing later as EndCommonParse's
	// "has invalid keys".
	var minVersion, maxVersion nitroversion.CanonicalVersion
	if value := k.String("conf.min-version"); value != "" {
		parsed, err := nitroversion.ParseCanonicalVersion(value)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid conf.min-version %q, expected a semantic version such as v3.9.0: %w", nitroversion.ErrInvalidVersionRange, value, err)
		}
		minVersion = parsed
	}
	if value := k.String("conf.max-version"); value != "" {
		parsed, err := nitroversion.ParseCanonicalVersion(value)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid conf.max-version %q, expected a semantic version such as v3.9.0: %w", nitroversion.ErrInvalidVersionRange, value, err)
		}
		maxVersion = parsed
	}
	if err := version.CheckVersionBounds(minVersion, maxVersion); err != nil {
		return nil, err
	}

	return k, nil
}

func EndCommonParse(k *koanf.Koanf, config interface{}) error {
	decoderConfig := mapstructure.DecoderConfig{
		ErrorUnused: true,

		// Default values
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			stringToSliceDurationHookFunc(","),
			mapstructure.StringToTimeDurationHookFunc()),
		Metadata:         nil,
		Result:           config,
		WeaklyTypedInput: true,
	}
	err := k.UnmarshalWithConf("", config, koanf.UnmarshalConf{DecoderConfig: &decoderConfig})
	if err != nil {
		return err
	}

	return nil
}

func stringToSliceDurationHookFunc(sep string) mapstructure.DecodeHookFunc {
	return func(
		f reflect.Type,
		t reflect.Type,
		data interface{}) (interface{}, error) {
		if f.Kind() != reflect.String {
			return data, nil
		}
		if t != reflect.TypeOf([]time.Duration{}) {
			return data, nil
		}

		raw, _ := data.(string)
		if raw == "" {
			return []time.Duration{}, nil
		}
		// raw[1:len(raw)-1] removes the '[' , ']' around the string
		durationStrings := strings.Split(raw[1:len(raw)-1], sep)
		var durations []time.Duration
		for _, durationString := range durationStrings {
			duration, err := time.ParseDuration(durationString)
			if err != nil {
				return nil, err
			}
			durations = append(durations, duration)
		}
		return durations, nil
	}
}

func DumpConfig(k *koanf.Koanf, extraOverrideFields map[string]interface{}) error {
	c, err := dumpConfig(k, extraOverrideFields)
	if err != nil {
		return err
	}

	fmt.Println(string(c))
	os.Exit(0)
	return fmt.Errorf("Unreachable")
}

func dumpConfig(k *koanf.Koanf, extraOverrideFields map[string]interface{}) ([]byte, error) {
	overrideFields := map[string]interface{}{"conf.dump": false}
	if configURL := k.String("conf.url"); configURL != "" {
		overrideFields["conf.url"] = redactURL(configURL)
	}

	// Don't keep printing configuration file
	for k, v := range extraOverrideFields {
		overrideFields[k] = v
	}

	err := k.Load(confmap.Provider(overrideFields, "."), nil)
	if err != nil {
		return nil, fmt.Errorf("error removing extra parameters before dump: %w", err)
	}

	c, err := k.Marshal(json.Parser())
	if err != nil {
		return nil, fmt.Errorf("unable to marshal config file to JSON: %w", err)
	}
	return c, nil
}

func redactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Redacted()
}
