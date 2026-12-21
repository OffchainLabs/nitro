// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package anytrust

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/blsSignatures"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/daprovider/data_streaming"
	"github.com/offchainlabs/nitro/util/pretty"
	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/util/signature"
)

var (
	rpcClientStoreRequestCounter     = metrics.NewRegisteredCounter("arb/das/rpcclient/store/requests", nil)
	rpcClientStoreSuccessCounter     = metrics.NewRegisteredCounter("arb/das/rpcclient/store/success", nil)
	rpcClientStoreFailureCounter     = metrics.NewRegisteredCounter("arb/das/rpcclient/store/failure", nil)
	rpcClientStoreStoredBytesCounter = metrics.NewRegisteredCounter("arb/das/rpcclient/store/bytes", nil)
	rpcClientStoreDurationHistogram  = metrics.NewRegisteredHistogram("arb/das/rpcclient/store/duration", nil, metrics.NewBoundedHistogramSample())
)

// lint:require-exhaustive-initialization
type RPCClient struct {
	clnt         *rpc.Client
	url          string
	signer       signature.DataSignerFunc
	dataStreamer *data_streaming.DataStreamer[StoreResult]
}

func nilSigner(_ []byte) ([]byte, error) {
	return []byte{}, nil
}

// lint:require-exhaustive-initialization
type RPCClientConfig struct {
	EnableChunkedStore bool                              `koanf:"enable-chunked-store"`
	DataStream         data_streaming.DataStreamerConfig `koanf:"data-stream"`
	RPC                rpcclient.ClientConfig            `koanf:"rpc"`
}

func RPCClientConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable-chunked-store", true, "enable data to be sent to AnyTrust in chunks instead of all at once")
	data_streaming.DataStreamerConfigAddOptions(prefix+".data-stream", f, DefaultDataStreamRpcMethods)
	rpcclient.RPCClientAddOptions(prefix+".rpc", f, &rpcclient.DefaultClientConfig)
}

var DefaultDataStreamRpcMethods = data_streaming.DataStreamingRPCMethods{
	StartStream:    "das_startChunkedStore",
	StreamChunk:    "das_sendChunk",
	FinalizeStream: "das_commitChunkedStore",
}

func NewRPCClient(config *RPCClientConfig, signer signature.DataSignerFunc) (*RPCClient, error) {
	// Chunked store requires a valid signer for replay protection.
	// The signature is used as a unique request identifier, so nil/empty signatures would cause all requests to be blocked after the first one.
	if config.EnableChunkedStore && signer == nil {
		return nil, errors.New("chunked store requires a valid signer for replay protection; cannot use nil signer")
	}

	if signer == nil {
		signer = nilSigner
	}

	clnt, err := rpc.Dial(config.RPC.URL)
	if err != nil {
		log.Error("Failed to dial AnyTrust RPC server", "url", config.RPC.URL, "err", err)
		return nil, err
	}

	var dataStreamer *data_streaming.DataStreamer[StoreResult]
	if config.EnableChunkedStore {
		payloadSigner := data_streaming.CustomPayloadSigner(func(bytes []byte, extras ...uint64) ([]byte, error) {
			return applyAnyTrustSigner(signer, bytes, extras...)
		})

		rpcClient := rpcclient.NewRpcClient(func() *rpcclient.ClientConfig {
			return &config.RPC
		}, nil)
		err := rpcClient.Start(context.Background())
		if err != nil {
			log.Error("Failed to start AnyTrust RPC client", "url", config.RPC.URL, "err", err)
			return nil, err
		}

		dataStreamer, err = data_streaming.NewDataStreamer[StoreResult](config.DataStream, payloadSigner, rpcClient)
		if err != nil {
			log.Error("Failed to create data streamer", "url", config.RPC.URL, "err", err)
			return nil, err
		}
	}

	return &RPCClient{
		clnt:         clnt,
		url:          config.RPC.URL,
		signer:       signer,
		dataStreamer: dataStreamer,
	}, nil
}

func (c *RPCClient) Store(ctx context.Context, message []byte, timeout uint64) (*anytrustutil.DataAvailabilityCertificate, error) {
	rpcClientStoreRequestCounter.Inc(1)
	start := time.Now()
	success := false
	defer func() {
		if success {
			rpcClientStoreSuccessCounter.Inc(1)
		} else {
			rpcClientStoreFailureCounter.Inc(1)
		}
		rpcClientStoreDurationHistogram.Update(time.Since(start).Nanoseconds())
	}()

	if c.dataStreamer == nil {
		log.Debug("Legacy store is being force-used by the AnyTrust client", "url", c.url)
		return c.legacyStore(ctx, message, timeout)
	}

	storeResult, err := c.dataStreamer.StreamData(ctx, message, timeout)
	if err != nil {
		if strings.Contains(err.Error(), "the method das_startChunkedStore does not exist") {
			log.Info("Legacy store is used by the AnyTrust client", "url", c.url)
			return c.legacyStore(ctx, message, timeout)
		}
		return nil, err
	}

	respSig, err := blsSignatures.SignatureFromBytes(storeResult.Sig)
	if err != nil {
		return nil, err
	}
	version, err := certificateVersion(storeResult.Version)
	if err != nil {
		return nil, err
	}

	rpcClientStoreStoredBytesCounter.Inc(int64(len(message)))
	success = true

	return &anytrustutil.DataAvailabilityCertificate{
		DataHash:    common.BytesToHash(storeResult.DataHash),
		Timeout:     uint64(storeResult.Timeout),
		SignersMask: uint64(storeResult.SignersMask),
		Sig:         respSig,
		KeysetHash:  common.BytesToHash(storeResult.KeysetHash),
		Version:     version,
	}, nil
}

func (c *RPCClient) legacyStore(ctx context.Context, message []byte, timeout uint64) (*anytrustutil.DataAvailabilityCertificate, error) {
	// #nosec G115
	log.Trace("anytrust.RPCClient.Store(...)", "message", pretty.FirstFewBytes(message), "timeout", time.Unix(int64(timeout), 0), "this", *c)

	reqSig, err := applyAnyTrustSigner(c.signer, message, timeout)
	if err != nil {
		return nil, err
	}

	var ret StoreResult
	if err := c.clnt.CallContext(ctx, &ret, "das_store", hexutil.Bytes(message), hexutil.Uint64(timeout), hexutil.Bytes(reqSig)); err != nil {
		return nil, err
	}
	respSig, err := blsSignatures.SignatureFromBytes(ret.Sig)
	if err != nil {
		return nil, err
	}
	version, err := certificateVersion(ret.Version)
	if err != nil {
		return nil, err
	}
	return &anytrustutil.DataAvailabilityCertificate{
		DataHash:    common.BytesToHash(ret.DataHash),
		Timeout:     uint64(ret.Timeout),
		SignersMask: uint64(ret.SignersMask),
		Sig:         respSig,
		KeysetHash:  common.BytesToHash(ret.KeysetHash),
		Version:     version,
	}, nil
}

func certificateVersion(version hexutil.Uint64) (byte, error) {
	if version > math.MaxUint8 {
		return 0, fmt.Errorf("AnyTrust server returned certificate version %d, which doesn't fit in a byte", version)
	}
	return byte(version), nil
}

func (c *RPCClient) String() string {
	return fmt.Sprintf("RPCClient{url:%s}", c.url)
}

func (c *RPCClient) HealthCheck(ctx context.Context) error {
	return c.clnt.CallContext(ctx, nil, "das_healthCheck")
}

func (c *RPCClient) ExpirationPolicy(ctx context.Context) (anytrustutil.ExpirationPolicy, error) {
	var res string
	err := c.clnt.CallContext(ctx, &res, "das_expirationPolicy")
	if err != nil {
		return -1, err
	}
	return anytrustutil.StringToExpirationPolicy(res)
}
