// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package relay

import (
	"context"
	"errors"
	"net"

	"github.com/spf13/pflag"

	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/broadcastclient"
	"github.com/offchainlabs/nitro/broadcastclients"
	"github.com/offchainlabs/nitro/broadcaster"
	"github.com/offchainlabs/nitro/broadcaster/message"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	"github.com/offchainlabs/nitro/cmd/util/confighelpers"
	"github.com/offchainlabs/nitro/util/sharedmetrics"
	"github.com/offchainlabs/nitro/util/stopwaiter"
	"github.com/offchainlabs/nitro/wsbroadcastserver"
)

type Relay struct {
	stopwaiter.StopWaiter
	broadcastClients            *broadcastclients.BroadcastClients
	broadcaster                 *broadcaster.Broadcaster
	confirmedSequenceNumberChan chan arbutil.MessageIndex
	messageChan                 chan message.BroadcastFeedMessage
}

type MessageQueue struct {
	queue chan message.BroadcastFeedMessage
}

func (q *MessageQueue) AddBroadcastMessages(feedMessages []*message.BroadcastFeedMessage) error {
	for _, feedMessage := range feedMessages {
		q.queue <- *feedMessage
	}

	return nil
}

func NewRelay(config *Config, feedErrChan chan error) (*Relay, error) {

	q := MessageQueue{make(chan message.BroadcastFeedMessage, config.Queue)}

	confirmedSequenceNumberListener := make(chan arbutil.MessageIndex, config.Queue)

	clients, err := broadcastclients.NewBroadcastClients(
		func() *broadcastclient.Config { return &config.Node.Feed.Input },
		config.Chain.ID,
		0,
		&q,
		nil, // the relay rebroadcasts the feed, so it must never be served the capped catchup window
		confirmedSequenceNumberListener,
		feedErrChan,
		nil,
	)
	if err != nil {
		return nil, err
	}
	if clients == nil {
		return nil, errors.New("no feed servers found")
	}

	dataSignerErr := func([]byte) ([]byte, error) {
		return nil, errors.New("relay attempted to sign feed message")
	}
	return &Relay{
		broadcaster:                 broadcaster.NewBroadcaster(func() *wsbroadcastserver.BroadcasterConfig { return &config.Node.Feed.Output }, config.Chain.ID, feedErrChan, dataSignerErr),
		broadcastClients:            clients,
		confirmedSequenceNumberChan: confirmedSequenceNumberListener,
		messageChan:                 q.queue,
	}, nil
}

func (r *Relay) Start(ctx context.Context) error {
	r.StopWaiter.Start(ctx, r)
	err := r.broadcaster.Initialize()
	if err != nil {
		return errors.New("broadcast unable to initialize")
	}
	err = r.broadcaster.Start(r.GetContext())
	if err != nil {
		return errors.New("broadcast unable to start")
	}

	r.broadcastClients.Start(r.GetContext())

	r.LaunchThread(func(ctx context.Context) {
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-r.messageChan:
				sharedmetrics.UpdateSequenceNumberGauge(msg.SequenceNumber)
				if err = r.broadcaster.BroadcastFeedMessages([]*message.BroadcastFeedMessage{&msg}); err != nil {
					return
				}
			case cs := <-r.confirmedSequenceNumberChan:
				r.broadcaster.Confirm(cs)
			}
		}
	})

	return nil
}

func (r *Relay) GetListenerAddr() net.Addr {
	return r.broadcaster.ListenerAddr()
}

func (r *Relay) StopAndWait() {
	r.broadcastClients.StopAndWait()
	r.broadcaster.StopAndWait()
	r.StopWaiter.StopAndWait()
}

type Config struct {
	Conf          genericconf.ConfConfig          `koanf:"conf"`
	Chain         L2Config                        `koanf:"chain"`
	LogLevel      string                          `koanf:"log-level"`
	LogType       string                          `koanf:"log-type"`
	Metrics       bool                            `koanf:"metrics"`
	MetricsServer genericconf.MetricsServerConfig `koanf:"metrics-server"`
	PProf         bool                            `koanf:"pprof"`
	PprofCfg      genericconf.PProf               `koanf:"pprof-cfg"`
	Node          NodeConfig                      `koanf:"node"`
	Queue         int                             `koanf:"queue"`
}

var ConfigDefault = Config{
	Conf:          genericconf.ConfConfigDefault,
	Chain:         L2ConfigDefault,
	LogLevel:      "INFO",
	LogType:       "plaintext",
	Metrics:       false,
	MetricsServer: genericconf.MetricsServerConfigDefault,
	PProf:         false,
	PprofCfg:      genericconf.PProfDefault,
	Node:          NodeConfigDefault,
	Queue:         1024,
}

func ConfigAddOptions(f *pflag.FlagSet) {
	genericconf.ConfConfigAddOptions("conf", f)
	L2ConfigAddOptions("chain", f)
	f.String("log-level", ConfigDefault.LogLevel, "log level, valid values are CRIT, ERROR, WARN, INFO, DEBUG, TRACE")
	f.String("log-type", ConfigDefault.LogType, "log type")
	f.Bool("metrics", ConfigDefault.Metrics, "enable metrics")
	genericconf.MetricsServerAddOptions("metrics-server", f)
	f.Bool("pprof", ConfigDefault.PProf, "enable pprof")
	genericconf.PProfAddOptions("pprof-cfg", f)
	NodeConfigAddOptions("node", f)
	f.Int("queue", ConfigDefault.Queue, "queue for incoming messages from sequencer")
}

type NodeConfig struct {
	Feed broadcastclient.FeedConfig `koanf:"feed"`
}

var NodeConfigDefault = NodeConfig{
	Feed: broadcastclient.FeedConfigDefault,
}

func NodeConfigAddOptions(prefix string, f *pflag.FlagSet) {
	broadcastclient.ConfigAddOptions(prefix+".feed.input", f)
	wsbroadcastserver.BroadcasterConfigAddOptions(prefix+".feed.output", f)
}

type L2Config struct {
	ID uint64 `koanf:"id"`
}

var L2ConfigDefault = L2Config{
	ID: 0,
}

func L2ConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Uint64(prefix+".id", L2ConfigDefault.ID, "L2 chain ID")
}

func ParseRelay(_ context.Context, args []string) (*Config, error) {
	f := pflag.NewFlagSet("", pflag.ContinueOnError)

	ConfigAddOptions(f)

	k, err := confighelpers.BeginCommonParse(f, args)
	if err != nil {
		return nil, err
	}

	var relayConfig Config
	if err := confighelpers.EndCommonParse(k, &relayConfig); err != nil {
		return nil, err
	}
	if relayConfig.Node.Feed.Input.Rest.Enable {
		return nil, errors.New("--node.feed.input.rest.enable is not supported by the relay")
	}

	if relayConfig.Conf.Dump {
		err = confighelpers.DumpConfig(k, map[string]interface{}{})
		if err != nil {
			return nil, err
		}
	}

	return &relayConfig, nil
}
