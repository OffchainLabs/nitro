// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/knadh/koanf/parsers/json"
	"github.com/spf13/pflag"

	"github.com/offchainlabs/nitro/cmd/conf"
	"github.com/offchainlabs/nitro/cmd/filtering-report/api"
	"github.com/offchainlabs/nitro/cmd/filtering-report/forwarder"
	"github.com/offchainlabs/nitro/cmd/filtering-report/signer"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/cmd/util"
	"github.com/offchainlabs/nitro/cmd/util/confighelpers"
	"github.com/offchainlabs/nitro/nitroversion"
	"github.com/offchainlabs/nitro/util/sqsclient"
)

type FilteringReportConfig struct {
	Conf       genericconf.ConfConfig `koanf:"conf"`
	Persistent conf.PersistentConfig  `koanf:"persistent"`

	FileLogging genericconf.FileLoggingConfig `koanf:"file-logging" reload:"hot"`
	LogLevel    string                        `koanf:"log-level"`
	LogType     string                        `koanf:"log-type"`

	Metrics       bool                            `koanf:"metrics"`
	MetricsServer genericconf.MetricsServerConfig `koanf:"metrics-server"`

	PProf    bool              `koanf:"pprof"`
	PprofCfg genericconf.PProf `koanf:"pprof-cfg"`

	HTTP genericconf.HTTPConfig    `koanf:"http"`
	WS   genericconf.WSConfig      `koanf:"ws"`
	IPC  genericconf.IPCConfig     `koanf:"ipc"`
	Auth genericconf.AuthRPCConfig `koanf:"auth"`

	Queue              sqsclient.QueueConfig        `koanf:"queue"`
	ReportForwarder    forwarder.Config             `koanf:"report-forwarder"`
	FilterSetReporting genericconf.HTTPClientConfig `koanf:"filter-set-reporting"`
	Signer             signer.Config                `koanf:"signer"`
}

var HTTPConfigDefault = genericconf.HTTPConfig{
	Addr:           "",
	Port:           genericconf.HTTPConfigDefault.Port,
	API:            []string{},
	RPCPrefix:      genericconf.HTTPConfigDefault.RPCPrefix,
	CORSDomain:     genericconf.HTTPConfigDefault.CORSDomain,
	VHosts:         genericconf.HTTPConfigDefault.VHosts,
	ServerTimeouts: genericconf.HTTPConfigDefault.ServerTimeouts,
}

var WSConfigDefault = genericconf.WSConfig{
	Addr:      "",
	Port:      genericconf.WSConfigDefault.Port,
	API:       []string{},
	RPCPrefix: genericconf.WSConfigDefault.RPCPrefix,
	Origins:   genericconf.WSConfigDefault.Origins,
	ExposeAll: genericconf.WSConfigDefault.ExposeAll,
}

var IPCConfigDefault = genericconf.IPCConfig{
	Path: "",
}

var DefaultFilteringReportConfig = FilteringReportConfig{
	Conf:               genericconf.ConfConfigDefault,
	Persistent:         conf.PersistentConfigDefaultNoReadCompact,
	LogLevel:           "INFO",
	LogType:            "plaintext",
	Metrics:            false,
	MetricsServer:      genericconf.MetricsServerConfigDefault,
	PProf:              false,
	PprofCfg:           genericconf.PProfDefault,
	HTTP:               HTTPConfigDefault,
	WS:                 WSConfigDefault,
	IPC:                IPCConfigDefault,
	Auth:               genericconf.AuthRPCConfigDefault,
	Queue:              sqsclient.DefaultQueueConfig,
	ReportForwarder:    forwarder.DefaultConfig,
	FilterSetReporting: genericconf.HTTPClientConfigDefault,
	Signer:             signer.DefaultConfig,
}

func (c *FilteringReportConfig) Validate() error {
	if err := c.Queue.Validate(); err != nil {
		return fmt.Errorf("queue config: %w", err)
	}
	if err := c.ReportForwarder.Validate(); err != nil {
		return fmt.Errorf("report-forwarder config: %w", err)
	}
	// FilterSetReporting is optional; an empty URL disables the feature, so
	// only validate when the operator configured a URL.
	if c.FilterSetReporting.URL != "" {
		if err := c.FilterSetReporting.Validate(); err != nil {
			return fmt.Errorf("filter-set-reporting config: %w", err)
		}
	}
	if err := c.Signer.Validate(); err != nil {
		return fmt.Errorf("signer config: %w", err)
	}
	return nil
}

func addFlags(f *pflag.FlagSet) {
	genericconf.ConfConfigAddOptions("conf", f)
	conf.PersistentConfigAddOptions("persistent", f, DefaultFilteringReportConfig.Persistent)

	genericconf.FileLoggingConfigAddOptions("file-logging", f)
	f.String("log-level", DefaultFilteringReportConfig.LogLevel, "log level, valid values are CRIT, ERROR, WARN, INFO, DEBUG, TRACE")
	f.String("log-type", DefaultFilteringReportConfig.LogType, "log type (plaintext or json)")

	f.Bool("metrics", DefaultFilteringReportConfig.Metrics, "enable metrics")
	genericconf.MetricsServerAddOptions("metrics-server", f)

	f.Bool("pprof", DefaultFilteringReportConfig.PProf, "enable pprof")
	genericconf.PProfAddOptions("pprof-cfg", f)

	genericconf.HTTPConfigAddOptions("http", f)
	genericconf.WSConfigAddOptions("ws", f)
	genericconf.IPCConfigAddOptions("ipc", f)

	sqsclient.QueueConfigAddOptions("queue", f, "SQS queue URL for filtered transaction reports")
	forwarder.ConfigAddOptions("report-forwarder", f)
	genericconf.HTTPClientConfigAddOptions("filter-set-reporting", f)
	signer.ConfigAddOptions("signer", f)
}

func parseConfig(ctx context.Context, args []string) (*FilteringReportConfig, error) {
	f := pflag.NewFlagSet("", pflag.ContinueOnError)

	addFlags(f)

	k, err := confighelpers.BeginCommonParse(ctx, f, args)
	if err != nil {
		return nil, err
	}

	var config FilteringReportConfig
	if err := confighelpers.EndCommonParse(k, &config); err != nil {
		return nil, err
	}
	if config.Conf.Dump {
		err = confighelpers.DumpConfig(k, map[string]interface{}{
			"queue.sqs-client.access-key":                         "",
			"queue.sqs-client.secret-key":                         "",
			"report-forwarder.poison-queue.sqs-client.access-key": "",
			"report-forwarder.poison-queue.sqs-client.secret-key": "",
		})
		if err != nil {
			return nil, fmt.Errorf("error removing extra parameters before dump: %w", err)
		}

		c, err := k.Marshal(json.Parser())
		if err != nil {
			return nil, fmt.Errorf("unable to marshal config file to JSON: %w", err)
		}

		fmt.Println(string(c))
		os.Exit(0)
	}

	return &config, nil
}

func printSampleUsage(progname string) {
	fmt.Printf("\n")
	fmt.Printf("Sample usage:                  %s --help \n", progname)
}

func mainImpl() int {
	ctx, cancelFunc := context.WithCancel(context.Background())
	defer cancelFunc()

	nitroVersion := nitroversion.Current()
	config, err := parseConfig(ctx, os.Args[1:])
	if err != nil {
		confighelpers.PrintErrorAndExit(err, printSampleUsage)
	}

	stackConf := api.DefaultStackConfig
	config.HTTP.Apply(&stackConf)
	config.WS.Apply(&stackConf)
	config.IPC.Apply(&stackConf)
	config.Auth.Apply(&stackConf)
	stackConf.Version = nitroVersion.GethVersion()

	if stackConf.JWTSecret == "" && stackConf.AuthAddr != "" {
		filename := genericconf.DefaultPathResolver(config.Persistent.GlobalConfig)("jwtsecret")
		if err := genericconf.TryCreatingJWTSecret(filename); err != nil {
			fmt.Fprintf(os.Stderr, "failed to prepare jwt secret file: %v\n", err)
			return 1
		}
		stackConf.JWTSecret = filename
	}

	err = genericconf.InitLog(config.LogType, config.LogLevel, &config.FileLogging, genericconf.DefaultPathResolver(config.Persistent.LogDir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error initializing log: %v\n", err)
		return 1
	}

	if err := util.StartMetrics(config.Metrics, config.PProf, &config.MetricsServer, &config.PprofCfg); err != nil {
		fmt.Fprintf(os.Stderr, "error starting metrics server: %v\n", err)
		return 1
	}

	if err := config.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	queueClient, err := sqsclient.NewQueueClient(ctx, &config.Queue)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating SQS client: %v\n", err)
		return 1
	}
	var poisonQueueClient sqsclient.QueueClient
	if config.ReportForwarder.PoisonQueue.QueueURL != "" {
		poisonQueueClient, err = sqsclient.NewQueueClient(ctx, &config.ReportForwarder.PoisonQueue)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error creating poison queue SQS client: %v\n", err)
			return 1
		}
	}
	sgn, err := signer.NewSigner(&config.Signer)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating signer: %v\n", err)
		return 1
	}
	sgn.Start(ctx)
	defer sgn.StopAndWait()

	fwd := forwarder.New(&config.ReportForwarder, queueClient, poisonQueueClient, sgn)
	fwd.Start(ctx)
	defer fwd.StopAndWait()

	stack, err := api.NewStack(&stackConf, queueClient, &config.FilterSetReporting, sgn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error creating stack: %v\n", err)
		return 1
	}

	err = stack.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error starting stack: %v\n", err)
		return 1
	}
	defer stack.Close()

	sigint := make(chan os.Signal, 1)
	signal.Notify(sigint, os.Interrupt, syscall.SIGTERM)
	<-sigint

	return 0
}

func main() {
	os.Exit(mainImpl())
}
