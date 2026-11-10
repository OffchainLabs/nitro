// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//go:build !race

package client_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/offchainlabs/nitro/util/rpcclient"
	"github.com/offchainlabs/nitro/validator/client"
)

// TestRustValidationServerAPI verifies that the Go ValidationClient can connect
// to the Rust validation server and that all handshake API methods work.
//
// Prerequisites: make build-validation-server && make build-replay-env
func TestRustValidationServerAPI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	rvAddr := startRustValidatorServer(t, ctx, "")
	valClient := connectValidationClient(t, ctx, rvAddr, "")
	defer valClient.Stop()
	assertAPIHandshake(t, valClient)
}

// startRustValidatorServer starts the Rust validation server and returns its address.
// If jwtSecretFile is non-empty the server is started with --jwt-secret pointing at that file.
func startRustValidatorServer(t *testing.T, ctx context.Context, jwtSecretFile string) string {
	t.Helper()
	root := projectRoot(t)

	validatorBin := filepath.Join(root, "target", "bin", "validator")
	if _, err := os.Stat(validatorBin); os.IsNotExist(err) {
		t.Skipf("Rust validator binary not found at %s; run 'make build-validation-server'", validatorBin)
	}

	// Pass port 0 so the OS assigns a free port, avoiding TOCTOU races.
	args := []string{"--address", "127.0.0.1:0"}
	if jwtSecretFile != "" {
		args = append(args, "--jwt-secret", jwtSecretFile)
	}
	cmd := exec.CommandContext(ctx, validatorBin, args...)
	// The test discovers the kernel-assigned port from the server's info log.
	cmd.Env = append(os.Environ(), "RUST_LOG=info")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	// The server prints "Listening on <addr>" to stdout once bound.
	addr := scanListeningAddr(t, stdout)
	waitForTCP(t, addr, 30*time.Second)
	return addr
}

// writeJWTSecretFile generates a random 32-byte secret, writes it as a hex file,
// and returns both the file path and the hex string.
func writeJWTSecretFile(t *testing.T) (filePath string, hexSecret string) {
	t.Helper()
	var secret [32]byte
	_, err := rand.Read(secret[:])
	require.NoError(t, err)
	hexSecret = hex.EncodeToString(secret[:])

	dir := t.TempDir()
	filePath = filepath.Join(dir, "jwt.hex")
	require.NoError(t, os.WriteFile(filePath, []byte(hexSecret), 0600))
	return filePath, hexSecret
}

// scanListeningAddr reads lines from the validator's stdout until it finds
// a line containing "Listening on <addr>" (emitted by the tracing info! log)
// and returns the address.
func scanListeningAddr(t *testing.T, r io.Reader) string {
	t.Helper()
	const marker = "Listening on "
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.Index(line, marker); idx >= 0 {
			return strings.TrimSpace(line[idx+len(marker):])
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal("error reading validator stdout: ", err)
	}
	t.Fatal("validator process exited without printing listening address")
	return ""
}

func connectValidationClient(t *testing.T, ctx context.Context, addr, jwtSecretFile string) *client.ValidationClient {
	t.Helper()
	config := rustValidatorClientConfig(addr, jwtSecretFile)
	valClient := client.NewValidationClient(staticClientConfig(t, &config), nil)
	require.NoError(t, valClient.Start(ctx))
	return valClient
}

func assertAPIHandshake(t *testing.T, valClient *client.ValidationClient) {
	t.Helper()
	if valClient.Name() != "Rust JIT validator" {
		t.Fatal("unexpected validator name:", valClient.Name())
	}
	if valClient.Capacity() < 2 {
		t.Fatal("unexpected capacity:", valClient.Capacity())
	}
	roots, err := valClient.WasmModuleRoots()
	require.NoError(t, err)
	if len(roots) == 0 {
		t.Fatal("server reported no WASM module roots")
	}
	archs := valClient.StylusArchs()
	if len(archs) == 0 {
		t.Fatal("server reported no stylus architectures")
	}
}

func rustValidatorClientConfig(addr string, jwtSecretFile string) rpcclient.ClientConfig {
	return rpcclient.ClientConfig{
		URL:       "http://" + addr,
		JWTSecret: jwtSecretFile,
		Timeout:   120 * time.Second,
		Retries:   3,
	}
}

// TestRustValidationServerAPIWithJWT verifies that when the Rust server is started
// with a JWT secret, a client carrying the correct secret can connect and use all
// handshake API methods.
//
// Prerequisites: make build-validation-server && make build-replay-env
func TestRustValidationServerAPIWithJWT(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	secretFile, _ := writeJWTSecretFile(t)
	rvAddr := startRustValidatorServer(t, ctx, secretFile)
	valClient := connectValidationClient(t, ctx, rvAddr, secretFile)
	defer valClient.Stop()
	assertAPIHandshake(t, valClient)
}

// TestRustValidationServerJWTRejected verifies that a client with a missing or
// wrong JWT secret cannot connect to a server that requires one.
//
// Prerequisites: make build-validation-server && make build-replay-env
func TestRustValidationServerJWTRejected(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	secretFile, _ := writeJWTSecretFile(t)
	rvAddr := startRustValidatorServer(t, ctx, secretFile)

	wrongSecretFile, _ := writeJWTSecretFile(t)
	tests := []struct {
		name         string
		clientSecret string
	}{
		{"no secret", ""},
		{"wrong secret", wrongSecretFile},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config := rustValidatorClientConfig(rvAddr, tc.clientSecret)
			valClient := client.NewValidationClient(staticClientConfig(t, &config), nil)
			defer valClient.Stop()
			err := valClient.Start(ctx)
			if err == nil {
				t.Fatal("expected connection to fail with", tc.name, "but it succeeded")
			}
			if !strings.Contains(err.Error(), "401") {
				t.Fatal("expected HTTP 401 error, got:", err)
			}
		})
	}
}

func projectRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine project root")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(filename)))
}

func staticClientConfig(t *testing.T, config *rpcclient.ClientConfig) func() *rpcclient.ClientConfig {
	t.Helper()
	require.NoError(t, config.Validate())
	return func() *rpcclient.ClientConfig { return config }
}

func waitForTCP(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			err := conn.Close()
			if err != nil {
				t.Logf("warning: failed to close connection: %v", err)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("timed out waiting for TCP", addr)
}
