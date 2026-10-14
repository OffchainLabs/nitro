// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package genericconf

import (
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
)

type ConfConfig struct {
	Dump      bool     `koanf:"dump"`
	EnvPrefix string   `koanf:"env-prefix"`
	File      []string `koanf:"file"`
	// MaxVersion and MinVersion are read straight out of koanf by
	// confighelpers.BeginCommonParse, before this struct is populated. They are
	// declared here so the keys are accepted by EndCommonParse and show up in
	// --help and --conf.dump.
	MaxVersion     string        `koanf:"max-version" reload:"hot"`
	MinVersion     string        `koanf:"min-version" reload:"hot"`
	S3             S3Config      `koanf:"s3"`
	String         string        `koanf:"string"`
	URL            string        `koanf:"url"`
	URLMaxSize     int           `koanf:"url-max-size"`
	URLTimeout     time.Duration `koanf:"url-timeout"`
	ReloadInterval time.Duration `koanf:"reload-interval" reload:"hot"`
}

func ConfConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".dump", ConfConfigDefault.Dump, "print out currently active configuration file")
	f.String(prefix+".env-prefix", ConfConfigDefault.EnvPrefix, "environment variables with given prefix will be loaded as configuration values")
	f.StringSlice(prefix+".file", ConfConfigDefault.File, "name of configuration file")
	f.String(prefix+".max-version", ConfConfigDefault.MaxVersion, "highest nitro version this configuration supports, as a semantic version (e.g. \"v3.10.0\"); a release build newer than this exits at startup (empty = no maximum)")
	f.String(prefix+".min-version", ConfConfigDefault.MinVersion, "lowest nitro version this configuration supports, as a semantic version (e.g. \"v3.9.0\"); a release build older than this exits at startup (empty = no minimum)")
	S3ConfigAddOptions(prefix+".s3", f)
	f.String(prefix+".string", ConfConfigDefault.String, "configuration as JSON string")
	f.String(prefix+".url", ConfConfigDefault.URL, "URL of a JSON configuration file to download; refetched on every reload")
	f.Int(prefix+".url-max-size", ConfConfigDefault.URLMaxSize, "maximum size in bytes of the configuration file downloaded from conf.url (0 = no limit)")
	f.Duration(prefix+".url-timeout", ConfConfigDefault.URLTimeout, "timeout for downloading the configuration file from conf.url (0 = no timeout)")
	f.Duration(prefix+".reload-interval", ConfConfigDefault.ReloadInterval, "how often to reload configuration (0=disable periodic reloading)")
}

var ConfConfigDefault = ConfConfig{
	Dump:           false,
	EnvPrefix:      "",
	File:           []string{},
	MaxVersion:     "",
	MinVersion:     "",
	S3:             DefaultS3Config,
	String:         "",
	URL:            "",
	URLMaxSize:     64 * 1024 * 1024,
	URLTimeout:     30 * time.Second,
	ReloadInterval: 0,
}

type S3Config struct {
	AccessKey string `koanf:"access-key"`
	Bucket    string `koanf:"bucket"`
	ObjectKey string `koanf:"object-key"`
	Region    string `koanf:"region"`
	SecretKey string `koanf:"secret-key"`
}

func S3ConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.String(prefix+".access-key", DefaultS3Config.AccessKey, "S3 access key for fetching the node configuration file from S3")
	f.String(prefix+".bucket", DefaultS3Config.Bucket, "S3 bucket containing the node configuration file")
	f.String(prefix+".object-key", DefaultS3Config.ObjectKey, "S3 object key of the node configuration file (JSON format)")
	f.String(prefix+".region", DefaultS3Config.Region, "S3 region of the bucket containing the node configuration file")
	f.String(prefix+".secret-key", DefaultS3Config.SecretKey, "S3 secret key for fetching the node configuration file from S3 (triggers S3 config loading)")
}

var DefaultS3Config = S3Config{
	AccessKey: "",
	Bucket:    "",
	ObjectKey: "",
	Region:    "",
	SecretKey: "",
}

func HandlerFromLogType(logType string, output io.Writer) (slog.Handler, error) {
	if logType == "plaintext" {
		return log.NewTerminalHandler(output, false), nil
	} else if logType == "json" {
		return log.JSONHandler(output), nil
	}
	return nil, errors.New("invalid log type")
}

type FileLoggingConfig struct {
	Enable     bool   `koanf:"enable"`
	File       string `koanf:"file"`
	MaxSize    int    `koanf:"max-size"`
	MaxAge     int    `koanf:"max-age"`
	MaxBackups int    `koanf:"max-backups"`
	LocalTime  bool   `koanf:"local-time"`
	Compress   bool   `koanf:"compress"`
	BufSize    int    `koanf:"buf-size"`
}

var DefaultFileLoggingConfig = FileLoggingConfig{
	Enable:     true,
	File:       "nitro.log",
	MaxSize:    5,     // 5Mb
	MaxAge:     0,     // don't remove old files based on age
	MaxBackups: 40,    // keep 40 files
	LocalTime:  false, // use UTC time
	Compress:   true,
	BufSize:    512,
}

func FileLoggingConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultFileLoggingConfig.Enable, "enable logging to file")
	f.String(prefix+".file", DefaultFileLoggingConfig.File, "path to log file")
	f.Int(prefix+".max-size", DefaultFileLoggingConfig.MaxSize, "log file size in Mb that will trigger log file rotation (0 = trigger disabled)")
	f.Int(prefix+".max-age", DefaultFileLoggingConfig.MaxAge, "maximum number of days to retain old log files based on the timestamp encoded in their filename (0 = no limit)")
	f.Int(prefix+".max-backups", DefaultFileLoggingConfig.MaxBackups, "maximum number of old log files to retain (0 = no limit)")
	f.Bool(prefix+".local-time", DefaultFileLoggingConfig.LocalTime, "if true: local time will be used in old log filename timestamps")
	f.Bool(prefix+".compress", DefaultFileLoggingConfig.Compress, "enable compression of old log files")
	f.Int(prefix+".buf-size", DefaultFileLoggingConfig.BufSize, "size of intermediate log records buffer")
}

type RpcConfig struct {
	MaxBatchResponseSize int `koanf:"max-batch-response-size"`
	BatchRequestLimit    int `koanf:"batch-request-limit"`
}

var DefaultRpcConfig = RpcConfig{
	MaxBatchResponseSize: 10_000_000, // 10MB
	BatchRequestLimit:    node.DefaultConfig.BatchRequestLimit,
}

func (c *RpcConfig) Apply(stackConf *node.Config) {
	stackConf.BatchResponseMaxSize = c.MaxBatchResponseSize
	stackConf.BatchRequestLimit = c.BatchRequestLimit
}

func RpcConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Int(prefix+".max-batch-response-size", DefaultRpcConfig.MaxBatchResponseSize, "the maximum response size for a JSON-RPC request measured in bytes (0 means no limit)")
	f.Int(prefix+".batch-request-limit", DefaultRpcConfig.BatchRequestLimit, "the maximum number of requests in a batch (0 means no limit)")
}
