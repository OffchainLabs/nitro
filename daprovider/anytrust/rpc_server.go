// Copyright 2021-2025, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package anytrust

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/offchainlabs/nitro/blsSignatures"
	"github.com/offchainlabs/nitro/cmd/genericconf"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/daprovider/data_streaming"
	"github.com/offchainlabs/nitro/util/pretty"
)

var (
	rpcStoreRequestCounter     = metrics.NewRegisteredCounter("arb/das/rpc/store/requests", nil)
	rpcStoreSuccessCounter     = metrics.NewRegisteredCounter("arb/das/rpc/store/success", nil)
	rpcStoreFailureCounter     = metrics.NewRegisteredCounter("arb/das/rpc/store/failure", nil)
	rpcStoreStoredBytesCounter = metrics.NewRegisteredCounter("arb/das/rpc/store/bytes", nil)
	rpcStoreDurationHistogram  = metrics.NewRegisteredHistogram("arb/das/rpc/store/duration", nil, metrics.NewBoundedHistogramSample())

	rpcSendChunkSuccessCounter = metrics.NewRegisteredCounter("arb/das/rpc/sendchunk/success", nil)
	rpcSendChunkFailureCounter = metrics.NewRegisteredCounter("arb/das/rpc/sendchunk/failure", nil)
)

// lint:require-exhaustive-initialization
type RPCServer struct {
	daReader        anytrustutil.Reader
	daWriter        anytrustutil.Writer
	daHealthChecker ServiceHealthChecker

	signatureVerifier *SignatureVerifier

	dataStreamReceiver *data_streaming.DataStreamReceiver
}

func StartRPCServer(ctx context.Context, addr string, portNum uint64, rpcServerTimeouts genericconf.HTTPServerTimeoutConfig, rpcServerBodyLimit int, daReader anytrustutil.Reader, daWriter anytrustutil.Writer, daHealthChecker ServiceHealthChecker, signatureVerifier *SignatureVerifier) (*http.Server, error) {
	listener, err := net.Listen("tcp", fmt.Sprintf("%s:%d", addr, portNum))
	if err != nil {
		return nil, err
	}
	return StartRPCServerOnListener(ctx, listener, rpcServerTimeouts, rpcServerBodyLimit, daReader, daWriter, daHealthChecker, signatureVerifier)
}

func StartRPCServerOnListener(ctx context.Context, listener net.Listener, rpcServerTimeouts genericconf.HTTPServerTimeoutConfig, rpcServerBodyLimit int, daReader anytrustutil.Reader, daWriter anytrustutil.Writer, daHealthChecker ServiceHealthChecker, signatureVerifier *SignatureVerifier) (*http.Server, error) {
	if daWriter == nil {
		return nil, errors.New("No writer backend was configured for AnyTrust RPC server. Has the BLS signing key been set up (--data-availability.key.key-dir or --data-availability.key.priv-key options)?")
	}
	rpcServer := rpc.NewServer()
	if legacyAnyTrustStoreAPIOnly {
		rpcServer.ApplyAPIFilter(map[string]bool{"das_store": true})
	}
	if rpcServerBodyLimit > 0 {
		rpcServer.SetHTTPBodyLimit(rpcServerBodyLimit)
	}

	var dataStreamPayloadVerifier *data_streaming.PayloadVerifier
	if signatureVerifier == nil {
		// When signature checking is disabled, accept any signature without verification
		dataStreamPayloadVerifier = data_streaming.NoopPayloadVerifier()
	} else {
		dataStreamPayloadVerifier = data_streaming.CustomPayloadVerifier(func(ctx context.Context, signature []byte, bytes []byte, extras ...uint64) error {
			return signatureVerifier.verify(ctx, bytes, signature, extras...)
		})
	}

	dataStreamReceiver := data_streaming.NewDataStreamReceiver(dataStreamPayloadVerifier, data_streaming.DefaultMaxPendingMessages, data_streaming.DefaultMessageCollectionExpiry, data_streaming.DefaultRequestValidity, func(id data_streaming.MessageId) {
		rpcStoreFailureCounter.Inc(1)
	})
	dataStreamReceiver.Start(ctx)

	err := rpcServer.RegisterName("das", &RPCServer{
		daReader:           daReader,
		daWriter:           daWriter,
		daHealthChecker:    daHealthChecker,
		signatureVerifier:  signatureVerifier,
		dataStreamReceiver: dataStreamReceiver,
	})
	if err != nil {
		return nil, err
	}

	srv := &http.Server{
		Handler:           rpcServer,
		ReadTimeout:       rpcServerTimeouts.ReadTimeout,
		ReadHeaderTimeout: rpcServerTimeouts.ReadHeaderTimeout,
		WriteTimeout:      rpcServerTimeouts.WriteTimeout,
		IdleTimeout:       rpcServerTimeouts.IdleTimeout,
	}

	go func() {
		err := srv.Serve(listener)
		if err != nil {
			return
		}
	}()
	go func() {
		<-ctx.Done()
		dataStreamReceiver.StopAndWait()
		_ = srv.Shutdown(context.WithoutCancel(ctx))
	}()
	return srv, nil
}

// lint:require-exhaustive-initialization
type StoreResult struct {
	DataHash    hexutil.Bytes  `json:"dataHash,omitempty"`
	Timeout     hexutil.Uint64 `json:"timeout,omitempty"`
	SignersMask hexutil.Uint64 `json:"signersMask,omitempty"`
	KeysetHash  hexutil.Bytes  `json:"keysetHash,omitempty"`
	Sig         hexutil.Bytes  `json:"sig,omitempty"`
	Version     hexutil.Uint64 `json:"version,omitempty"`
}

// The legacy storing API.
func (s *RPCServer) Store(ctx context.Context, message hexutil.Bytes, timeout hexutil.Uint64, sig hexutil.Bytes) (*StoreResult, error) {
	// #nosec G115
	log.Trace("anytrust.RPCServer.Store", "message", pretty.FirstFewBytes(message), "message length", len(message), "timeout", time.Unix(int64(timeout), 0), "sig", pretty.FirstFewBytes(sig), "this", s)
	rpcStoreRequestCounter.Inc(1)
	start := time.Now()
	success := false
	defer func() {
		if success {
			rpcStoreSuccessCounter.Inc(1)
		} else {
			rpcStoreFailureCounter.Inc(1)
		}
		rpcStoreDurationHistogram.Update(time.Since(start).Nanoseconds())
	}()

	if s.signatureVerifier != nil {
		if err := s.signatureVerifier.verify(ctx, message, sig, uint64(timeout)); err != nil {
			return nil, err
		}
	}

	cert, err := s.daWriter.Store(ctx, message, uint64(timeout))
	if err != nil {
		return nil, err
	}
	rpcStoreStoredBytesCounter.Inc(int64(len(message)))
	success = true
	return &StoreResult{
		KeysetHash:  cert.KeysetHash[:],
		DataHash:    cert.DataHash[:],
		Timeout:     hexutil.Uint64(cert.Timeout),
		SignersMask: hexutil.Uint64(cert.SignersMask),
		Sig:         blsSignatures.SignatureToBytes(cert.Sig),
		Version:     hexutil.Uint64(cert.Version),
	}, nil
}

// exposed global for test control
var (
	legacyAnyTrustStoreAPIOnly = false
)

// StartChunkedStore opens a chunked store of a message of totalSize bytes, sent as nChunks
// chunks of chunkSize bytes, and returns the message ID to pass to SendChunk and
// CommitChunkedStore. The timestamp is the Unix time at which the request was signed;
// requests that are too old or replayed are rejected.
func (s *RPCServer) StartChunkedStore(ctx context.Context, timestamp, nChunks, chunkSize, totalSize, timeout hexutil.Uint64, sig hexutil.Bytes) (*data_streaming.StartStreamingResult, error) {
	rpcStoreRequestCounter.Inc(1)
	failed := true
	defer func() {
		if failed {
			rpcStoreFailureCounter.Inc(1)
		}
	}()

	result, err := s.dataStreamReceiver.StartReceiving(ctx, uint64(timestamp), uint64(nChunks), uint64(chunkSize), uint64(totalSize), uint64(timeout), sig)
	if err != nil {
		return nil, err
	}

	failed = false
	return result, nil
}

// SendChunk adds the chunk with the given chunk ID to the chunked store opened by
// StartChunkedStore for the given message ID.
func (s *RPCServer) SendChunk(ctx context.Context, messageId, chunkId hexutil.Uint64, chunk hexutil.Bytes, sig hexutil.Bytes) error {
	success := false
	defer func() {
		if success {
			rpcSendChunkSuccessCounter.Inc(1)
		} else {
			rpcSendChunkFailureCounter.Inc(1)
		}
	}()

	if err := s.dataStreamReceiver.ReceiveChunk(ctx, data_streaming.MessageId(messageId), uint64(chunkId), chunk, sig); err != nil {
		return err
	}

	success = true
	return nil
}

// CommitChunkedStore assembles the chunks received for the given message ID, stores the
// message and returns the signed data availability certificate.
func (s *RPCServer) CommitChunkedStore(ctx context.Context, messageId hexutil.Uint64, sig hexutil.Bytes) (*StoreResult, error) {
	message, timeout, startTime, err := s.dataStreamReceiver.FinalizeReceiving(ctx, data_streaming.MessageId(messageId), sig)
	if err != nil {
		return nil, err
	}

	cert, err := s.daWriter.Store(ctx, message, timeout)
	success := false
	defer func() {
		if success {
			rpcStoreSuccessCounter.Inc(1)
		} else {
			rpcStoreFailureCounter.Inc(1)
		}
		rpcStoreDurationHistogram.Update(time.Since(startTime).Nanoseconds())
	}()
	if err != nil {
		return nil, err
	}
	rpcStoreStoredBytesCounter.Inc(int64(len(message)))
	success = true
	return &StoreResult{
		KeysetHash:  cert.KeysetHash[:],
		DataHash:    cert.DataHash[:],
		Timeout:     hexutil.Uint64(cert.Timeout),
		SignersMask: hexutil.Uint64(cert.SignersMask),
		Sig:         blsSignatures.SignatureToBytes(cert.Sig),
		Version:     hexutil.Uint64(cert.Version),
	}, nil
}

// HealthCheck returns an error if the storage backend of the data availability server is
// not healthy.
func (s *RPCServer) HealthCheck(ctx context.Context) error {
	return s.daHealthChecker.HealthCheck(ctx)
}

func (s *RPCServer) ExpirationPolicy(ctx context.Context) (string, error) {
	expirationPolicy, err := s.daReader.ExpirationPolicy(ctx)
	if err != nil {
		return "", err
	}
	return expirationPolicy.String()
}
