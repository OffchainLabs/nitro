// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package nitroinit

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/cmd/conf"
	"github.com/offchainlabs/nitro/cmd/nitro/config"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util/dbutil"
	"github.com/offchainlabs/nitro/util/testhelpers"
	"github.com/offchainlabs/nitro/util/testhelpers/env"
)

const (
	archiveName = "random_data.tar.gz"
	numParts    = 3
	partSize    = 1024 * 1024
	dataSize    = numParts * partSize
	filePerm    = 0600
	dirPerm     = 0700
)

func TestInitializeAndDownloadInit(t *testing.T) {
	// Create archive with random data
	serverDir := t.TempDir()
	data := testhelpers.RandomSlice(dataSize)

	// Write archive file
	archiveFile := fmt.Sprintf("%s/%s", serverDir, archiveName)
	err := os.WriteFile(archiveFile, data, filePerm)
	Require(t, err, "failed to write archive")

	// Start HTTP server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, server := startFileServer(t, serverDir)
	defer gracefulShutdown(t, ctx, server)

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	// Download file
	initConfig := conf.InitConfigDefault
	initConfig.Url = fmt.Sprintf("http://%s/%s", addr, archiveName)
	initConfig.ValidateChecksum = false
	initConfig.DownloadPath = ""
	receivedArchive, cleanUpTmp, err := initializeAndDownloadInit(ctx, &initConfig, stack)
	Require(t, err, "failed to download")

	// Check archive contents
	receivedData, err := os.ReadFile(receivedArchive)
	Require(t, err, "failed to read received archive")
	if !bytes.Equal(receivedData, data) {
		t.Error("downloaded archive is different from generated one")
	}

	// Check if initConfig.DownloadPath is as expected and that the cleanup function deletes temporary directory (tmp) inside chain directory
	expectedDownloadPath := filepath.Join(stack.InstanceDir(), "tmp")
	if initConfig.DownloadPath != expectedDownloadPath {
		t.Errorf("unexpected default download path. Want: %s Got: %s", expectedDownloadPath, initConfig.DownloadPath)
	}
	_, err = os.Stat(initConfig.DownloadPath)
	Require(t, err)
	cleanUpTmp()
	_, err = os.Stat(initConfig.DownloadPath)
	if !os.IsNotExist(err) {
		t.Errorf("expecting os.stat to return os.ErrNotExist error after tmp directory cleanup, found: %s", err.Error())
	}
}

func TestDownloadInitWithoutChecksum(t *testing.T) {
	// Create archive with random data
	serverDir := t.TempDir()
	data := testhelpers.RandomSlice(dataSize)

	// Write archive file
	archiveFile := fmt.Sprintf("%s/%s", serverDir, archiveName)
	err := os.WriteFile(archiveFile, data, filePerm)
	Require(t, err, "failed to write archive")

	// Start HTTP server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, server := startFileServer(t, serverDir)
	defer gracefulShutdown(t, ctx, server)

	// Download file
	initConfig := conf.InitConfigDefault
	initConfig.Url = fmt.Sprintf("http://%s/%s", addr, archiveName)
	initConfig.DownloadPath = t.TempDir()
	initConfig.ValidateChecksum = false
	receivedArchive, err := downloadInit(ctx, &initConfig)
	Require(t, err, "failed to download")

	// Check archive contents
	receivedData, err := os.ReadFile(receivedArchive)
	Require(t, err, "failed to read received archive")
	if !bytes.Equal(receivedData, data) {
		t.Error("downloaded archive is different from generated one")
	}
}

func TestDownloadInitWithChecksum(t *testing.T) {
	// Create archive with random data
	serverDir := t.TempDir()
	data := testhelpers.RandomSlice(dataSize)
	checksumBytes := sha256.Sum256(data)
	checksum := hex.EncodeToString(checksumBytes[:])

	// Write archive file
	archiveFile := fmt.Sprintf("%s/%s", serverDir, archiveName)
	err := os.WriteFile(archiveFile, data, filePerm)
	Require(t, err, "failed to write archive")

	// Write checksum file
	checksumFile := archiveFile + ".sha256"
	err = os.WriteFile(checksumFile, []byte(checksum), filePerm)
	Require(t, err, "failed to write checksum")

	// Start HTTP server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, server := startFileServer(t, serverDir)
	defer gracefulShutdown(t, ctx, server)

	// Download file
	initConfig := conf.InitConfigDefault
	initConfig.Url = fmt.Sprintf("http://%s/%s", addr, archiveName)
	initConfig.DownloadPath = t.TempDir()
	receivedArchive, err := downloadInit(ctx, &initConfig)
	Require(t, err, "failed to download")

	// Check archive contents
	receivedData, err := os.ReadFile(receivedArchive)
	Require(t, err, "failed to read received archive")
	if !bytes.Equal(receivedData, data) {
		t.Error("downloaded archive is different from generated one")
	}
}

func TestDownloadInitInPartsWithoutChecksum(t *testing.T) {
	// Create parts with random data
	serverDir := t.TempDir()
	data := testhelpers.RandomSlice(dataSize)
	manifest := bytes.NewBuffer(nil)
	for i := 0; i < numParts; i++ {
		partData := data[partSize*i : partSize*(i+1)]
		partName := fmt.Sprintf("%s.part%d", archiveName, i)
		fmt.Fprintf(manifest, "%s  %s\n", strings.Repeat("0", 64), partName)
		err := os.WriteFile(path.Join(serverDir, partName), partData, filePerm)
		Require(t, err, "failed to write part")
	}
	manifestFile := fmt.Sprintf("%s/%s.manifest.txt", serverDir, archiveName)
	err := os.WriteFile(manifestFile, manifest.Bytes(), filePerm)
	Require(t, err, "failed to write manifest file")

	// Start HTTP server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, server := startFileServer(t, serverDir)
	defer gracefulShutdown(t, ctx, server)

	// Download file
	initConfig := conf.InitConfigDefault
	initConfig.Url = fmt.Sprintf("http://%s/%s", addr, archiveName)
	initConfig.DownloadPath = t.TempDir()
	initConfig.ValidateChecksum = false
	receivedArchive, err := downloadInit(ctx, &initConfig)
	Require(t, err, "failed to download")

	// check database contents
	receivedData, err := os.ReadFile(receivedArchive)
	Require(t, err, "failed to read received archive")
	if !bytes.Equal(receivedData, data) {
		t.Error("downloaded archive is different from generated one")
	}

	// Check if the function deleted the temporary files
	entries, err := os.ReadDir(initConfig.DownloadPath)
	Require(t, err, "failed to read temp dir")
	if len(entries) != 1 {
		t.Error("download function did not delete temp files")
	}
}

func TestDownloadInitInPartsWithChecksum(t *testing.T) {
	// Create parts with random data
	serverDir := t.TempDir()
	data := testhelpers.RandomSlice(dataSize)
	manifest := bytes.NewBuffer(nil)
	for i := 0; i < numParts; i++ {
		// Create part and checksum
		partData := data[partSize*i : partSize*(i+1)]
		partName := fmt.Sprintf("%s.part%d", archiveName, i)
		checksumBytes := sha256.Sum256(partData)
		checksum := hex.EncodeToString(checksumBytes[:])
		fmt.Fprintf(manifest, "%s  %s\n", checksum, partName)
		// Write part file
		err := os.WriteFile(path.Join(serverDir, partName), partData, filePerm)
		Require(t, err, "failed to write part")
	}
	manifestFile := fmt.Sprintf("%s/%s.manifest.txt", serverDir, archiveName)
	err := os.WriteFile(manifestFile, manifest.Bytes(), filePerm)
	Require(t, err, "failed to write manifest file")

	// Start HTTP server
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, server := startFileServer(t, serverDir)
	defer gracefulShutdown(t, ctx, server)

	// Download file
	initConfig := conf.InitConfigDefault
	initConfig.Url = fmt.Sprintf("http://%s/%s", addr, archiveName)
	initConfig.DownloadPath = t.TempDir()
	receivedArchive, err := downloadInit(ctx, &initConfig)
	Require(t, err, "failed to download")

	// check database contents
	receivedData, err := os.ReadFile(receivedArchive)
	Require(t, err, "failed to read received archive")
	if !bytes.Equal(receivedData, data) {
		t.Error("downloaded archive is different from generated one")
	}

	// Check if the function deleted the temporary files
	entries, err := os.ReadDir(initConfig.DownloadPath)
	Require(t, err, "failed to read temp dir")
	if len(entries) != 1 {
		t.Error("download function did not delete temp files")
	}
}

func TestLatestSnapshotKind(t *testing.T) {
	testCases := []struct {
		kind        string
		stateScheme string
		want        string
		wantErr     bool
	}{
		{kind: conf.SnapshotKindArchive, stateScheme: rawdb.HashScheme, want: conf.SnapshotKindArchive},
		{kind: conf.SnapshotKindPruned, stateScheme: rawdb.HashScheme, want: conf.SnapshotKindPruned},
		{kind: conf.SnapshotKindGenesis, stateScheme: rawdb.HashScheme, want: conf.SnapshotKindGenesis},
		{kind: conf.SnapshotKindArchive, stateScheme: rawdb.PathScheme, want: "archive-path"},
		{kind: conf.SnapshotKindPruned, stateScheme: rawdb.PathScheme, want: "full-path"},
		{kind: conf.SnapshotKindGenesis, stateScheme: rawdb.PathScheme, wantErr: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.stateScheme+" "+testCase.kind, func(t *testing.T) {
			got, err := latestSnapshotKind(testCase.kind, testCase.stateScheme)
			if testCase.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, testCase.want, got)
		})
	}
}

func TestSetLatestSnapshotUrl(t *testing.T) {
	const (
		chain             = "arb1"
		snapshotKind      = conf.SnapshotKindArchive
		defaultLatestFile = "latest-" + snapshotKind + ".txt"
	)

	testCases := []struct {
		name           string
		chain          string
		stateScheme    string
		latestFile     string
		latestContents string
		wantUrl        func(string) string
	}{
		{
			name:           "latest file with path",
			latestContents: "/arb1/2024/21/archive.tar.gz",
			wantUrl:        func(serverAddr string) string { return serverAddr + "/arb1/2024/21/archive.tar.gz" },
		},
		{
			name:           "latest file with rootless path",
			latestContents: "arb1/2024/21/archive.tar.gz",
			wantUrl:        func(serverAddr string) string { return serverAddr + "/arb1/2024/21/archive.tar.gz" },
		},
		{
			name:           "latest file with http url",
			latestContents: "http://some.domain.com/arb1/2024/21/archive.tar.gz",
			wantUrl:        func(serverAddr string) string { return "http://some.domain.com/arb1/2024/21/archive.tar.gz" },
		},
		{
			name:           "latest file with https url",
			latestContents: "https://some.domain.com/arb1/2024/21/archive.tar.gz",
			wantUrl:        func(serverAddr string) string { return "https://some.domain.com/arb1/2024/21/archive.tar.gz" },
		},
		{
			name:           "path state scheme",
			stateScheme:    rawdb.PathScheme,
			latestFile:     "latest-archive-path.txt",
			latestContents: "/arb1/2024/21/archive-path.tar.gz",
			wantUrl:        func(serverAddr string) string { return serverAddr + "/arb1/2024/21/archive-path.tar.gz" },
		},
		{
			name:           "chain and contents with upper case",
			chain:          "ARB1",
			latestContents: "ARB1/2024/21/ARCHIVE.TAR.GZ",
			wantUrl:        func(serverAddr string) string { return serverAddr + "/arb1/2024/21/archive.tar.gz" },
		},
	}

	for _, testCase := range testCases {
		func() {
			t.Log("running test case", testCase.name)

			// Create latest file
			serverDir := t.TempDir()

			err := os.Mkdir(filepath.Join(serverDir, chain), dirPerm)
			Require(t, err)
			latestFile := testCase.latestFile
			if latestFile == "" {
				latestFile = defaultLatestFile
			}
			err = os.WriteFile(filepath.Join(serverDir, chain, latestFile), []byte(testCase.latestContents), filePerm)
			Require(t, err)

			// Start HTTP server
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			addr, server := startFileServer(t, serverDir)
			defer gracefulShutdown(t, ctx, server)
			addr = "http://" + addr

			// Set latest snapshot URL
			initConfig := conf.InitConfigDefault
			initConfig.Latest = snapshotKind
			initConfig.LatestBase = addr
			configChain := testCase.chain
			if configChain == "" {
				configChain = chain
			}
			stateScheme := testCase.stateScheme
			if stateScheme == "" {
				stateScheme = rawdb.HashScheme
			}
			err = setLatestSnapshotUrl(ctx, &initConfig, configChain, stateScheme)
			Require(t, err)

			// Check url
			want := testCase.wantUrl(addr)
			if initConfig.Url != want {
				t.Fatalf("initConfig.Url = %s; want: %s", initConfig.Url, want)
			}
		}()
	}
}

func startFileServer(t *testing.T, dir string) (string, *http.Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	Require(t, err, "failed to listen")
	addr := ln.Addr().String()
	server := &http.Server{
		Addr:              addr,
		Handler:           http.FileServer(http.Dir(dir)),
		ReadHeaderTimeout: time.Second,
	}
	go func() {
		err := server.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error("failed to shutdown server")
		}
	}()
	return addr, server
}

func TestEmptyDatabaseDir(t *testing.T) {
	testCases := []struct {
		name    string
		files   []string
		force   bool
		wantErr string
	}{
		{
			name: "succeed with empty dir",
		},
		{
			name:  "succeed with expected files",
			files: []string{"LOCK", "classic-msg", "l2chaindata", "wasm"},
		},
		{
			name:    "fail with unexpected files",
			files:   []string{"LOCK", "a", "b", "c", "d"},
			wantErr: "found 4 unexpected files in database directory",
		},
		{
			name:    "truncate a long list of unexpected files",
			files:   []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"},
			wantErr: "including: a, b, c, d, e, f, g, h, i, j, ...",
		},
		{
			name:    "fail with unexpected files when forcing",
			files:   []string{"LOCK", "a", "b", "c", "d"},
			force:   true,
			wantErr: "trying to overwrite old database directory",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range tc.files {
				const filePerm = 0600
				err := os.WriteFile(path.Join(dir, file), []byte{1, 2, 3}, filePerm)
				Require(t, err)
			}
			err := checkEmptyDatabaseDir(dir, tc.force)
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("expected nil error, got %q", err)
				}
			} else {
				if err == nil {
					t.Error("expected error, got nil")
				} else if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("expected %q, got %q", tc.wantErr, err)
				}
			}
		})
	}
}

func TestOpenInitializeExecutionDBStateScheme(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = 42161
	nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
	nodeConfig.Init.DevInit = true

	// no database yet: an unset state scheme tunes pebble for hash
	persistentConfig, err := ResolvePersistentConfig(stack, &nodeConfig)
	Require(t, err)
	if got := persistentConfig.Pebble.Experimental.ReadSamplingMultiplier; got != conf.HashdbReadSamplingMultiplier {
		t.Fatalf("unset state scheme without a database got read sampling multiplier %d", got)
	}

	nodeConfig.Execution.Caching.StateScheme = rawdb.PathScheme
	nodeConfig.Init.DevInitAddress = "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	nodeConfig.Init.ValidateGenesisAssertion = false

	l1Client := ethclient.NewClient(stack.Attach())

	// opening for the first time doesn't error
	executionDB, _, blockchain, _, err := OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)
	blockchain.Stop()
	err = executionDB.Close()
	Require(t, err)

	// opening for the second time doesn't error
	executionDB, _, blockchain, _, err = OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)
	blockchain.Stop()
	err = executionDB.Close()
	Require(t, err)

	// opening with an unset state scheme follows the stored one
	nodeConfig.Execution.Caching.StateScheme = ""
	cacheConfig := gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching)
	executionDB, _, blockchain, _, err = OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		cacheConfig,
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)
	if cacheConfig.StateScheme != rawdb.PathScheme || blockchain.TrieDB().Scheme() != rawdb.PathScheme {
		t.Fatalf("unset state scheme resolved to %q, trie db uses %q", cacheConfig.StateScheme, blockchain.TrieDB().Scheme())
	}
	blockchain.Stop()
	err = executionDB.Close()
	Require(t, err)
	persistentConfig, err = ResolvePersistentConfig(stack, &nodeConfig)
	Require(t, err)
	if got := persistentConfig.Pebble.Experimental.ReadSamplingMultiplier; got != conf.PathdbReadSamplingMultiplier {
		t.Fatalf("unset state scheme on path database got read sampling multiplier %d", got)
	}

	// opening with a different state scheme errors
	nodeConfig.Execution.Caching.StateScheme = rawdb.HashScheme
	_, _, _, _, err = OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	if !strings.Contains(err.Error(), "incompatible state scheme, stored: path, provided: hash") {
		t.Fatalf("Failed to detect incompatible state scheme")
	}
}

func writeKeys(t *testing.T, db ethdb.Database, keys [][]byte) {
	t.Helper()
	batch := db.NewBatch()
	for _, key := range keys {
		err := batch.Put(key, []byte("some data"))
		if err != nil {
			t.Fatal("Internal test error - failed to insert key:", err)
		}
	}
	err := batch.Write()
	if err != nil {
		t.Fatal("Internal test error - failed to write batch:", err)
	}
	batch.Reset()
}

func checkKeys(t *testing.T, db ethdb.Database, keys [][]byte, shouldExist bool) {
	t.Helper()
	for _, key := range keys {
		has, err := db.Has(key)
		if err != nil {
			t.Fatal("Failed to check key existence, key: ", key)
		}
		if shouldExist && !has {
			t.Fatal("Key not found:", key)
		}
		if !shouldExist && has {
			t.Fatal("Key found:", key, "k3:", string(key[:3]), "len", len(key))
		}
	}
}

func generateKeys(prefix []byte, numKeys int) [][]byte {
	var keys [][]byte
	for i := 0; i < numKeys; i++ {
		keys = append(keys, append(prefix, testhelpers.RandomSlice(32)...))
	}
	return keys
}

func TestWasmerSerializeVersionMatchesRust(t *testing.T) {
	got := programs.WasmerSerializeVersion()
	if WasmerSerializeVersion != got {
		t.Fatalf("WasmerSerializeVersion mismatch: Go constant = %d, wasmer "+
			"MetadataHeader::CURRENT_VERSION = %d. Update WasmerSerializeVersion in "+
			"cmd/nitro/init/init.go to match wasmer.", WasmerSerializeVersion, got)
	}
}

func TestPurgeIncompatibleWasmerSerializeVersionEntries(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	version0Keys := generateKeys([]byte{0x00, 'w', 'a'}, 20)
	version0Keys = append(version0Keys, generateKeys([]byte{0x00, 'w', 'm'}, 20)...)
	wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, 20)
	armKeys := generateKeys([]byte{0x00, 'w', 'r'}, 20)
	x86Keys := generateKeys([]byte{0x00, 'w', 'x'}, 20)
	hostKeys := generateKeys([]byte{0x00, 'w', 'h'}, 20)

	var otherKeys [][]byte
	for i := 0x00; i <= 0xff; i++ {
		if byte(i) == 'a' || byte(i) == 'm' || byte(i) == 'w' || byte(i) == 'r' || byte(i) == 'x' || byte(i) == 'h' {
			continue
		}
		for k := 0x00; k <= 0xff; k++ {
			otherKeys = append(otherKeys, generateKeys([]byte{0x00, byte(k), byte(i)}, 2)...)
		}
	}

	// write all keys and check they exist in the db
	writeKeys(t, db, version0Keys)
	writeKeys(t, db, wavmKeys)
	writeKeys(t, db, armKeys)
	writeKeys(t, db, x86Keys)
	writeKeys(t, db, hostKeys)
	writeKeys(t, db, otherKeys)
	checkKeys(t, db, version0Keys, true)
	checkKeys(t, db, wavmKeys, true)
	checkKeys(t, db, armKeys, true)
	checkKeys(t, db, x86Keys, true)
	checkKeys(t, db, hostKeys, true)
	checkKeys(t, db, otherKeys, true)

	// if Nitro's WasmerSerializeVersion is compatible with WasmerSerializeVersion
	// stored in the database then all keys should still exist
	err = rawdb.WriteWasmerSerializeVersion(db, WasmerSerializeVersion)
	Require(t, err)
	err = validateOrUpgradeWasmerSerializeVersion(db)
	Require(t, err)
	checkKeys(t, db, version0Keys, true)
	checkKeys(t, db, wavmKeys, true)
	checkKeys(t, db, armKeys, true)
	checkKeys(t, db, x86Keys, true)
	checkKeys(t, db, hostKeys, true)
	checkKeys(t, db, otherKeys, true)
	currWasmerSerializeVersion, err := rawdb.ReadWasmerSerializeVersion(db)
	Require(t, err)
	if currWasmerSerializeVersion != WasmerSerializeVersion {
		t.Fatalf("Expected current WasmerSerializeVersion to be %d, got %d", WasmerSerializeVersion, currWasmerSerializeVersion)
	}

	// if Nitro's WasmerSerializeVersion is not compatible with WasmerSerializeVersion
	// stored in the database then all keys, except wavm and other keys, should be removed
	err = rawdb.WriteWasmerSerializeVersion(db, WasmerSerializeVersion-1)
	Require(t, err)
	err = validateOrUpgradeWasmerSerializeVersion(db)
	Require(t, err)
	checkKeys(t, db, version0Keys, false)
	checkKeys(t, db, wavmKeys, true)
	checkKeys(t, db, armKeys, false)
	checkKeys(t, db, x86Keys, false)
	checkKeys(t, db, hostKeys, false)
	checkKeys(t, db, otherKeys, true)
	currWasmerSerializeVersion, err = rawdb.ReadWasmerSerializeVersion(db)
	Require(t, err)
	if currWasmerSerializeVersion != WasmerSerializeVersion {
		t.Fatalf("Expected current WasmerSerializeVersion to be %d, got %d", WasmerSerializeVersion, currWasmerSerializeVersion)
	}
}

func TestPurgeIncompatibleWavmSerializeVersionEntries(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	// Seed all the wasmdb prefixes the production validators interact with.
	// The wavm validator must purge only `wavmKeys` and leave everything else.
	wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, 20)
	armKeys := generateKeys([]byte{0x00, 'w', 'r'}, 20)
	x86Keys := generateKeys([]byte{0x00, 'w', 'x'}, 20)
	hostKeys := generateKeys([]byte{0x00, 'w', 'h'}, 20)
	otherKeys := generateKeys([]byte{0x01, 'z', 'z'}, 20)

	writeKeys(t, db, wavmKeys)
	writeKeys(t, db, armKeys)
	writeKeys(t, db, x86Keys)
	writeKeys(t, db, hostKeys)
	writeKeys(t, db, otherKeys)

	// Case 1: no WavmSerializeVersion key in the DB. The validator must treat
	// this as incompatible (existing nodes upgrading from bincode have no key
	// and their stored bytes are in the old format), purge wavm entries, leave
	// the wasmer-managed prefixes untouched, and write the current version.
	purged, err := reconcileWavmSerializeVersion(db)
	Require(t, err)
	if !purged {
		t.Fatal("Case 1: validator must report purged=true when wavm keys existed without a version key")
	}
	checkKeys(t, db, wavmKeys, false)
	checkKeys(t, db, armKeys, true)
	checkKeys(t, db, x86Keys, true)
	checkKeys(t, db, hostKeys, true)
	checkKeys(t, db, otherKeys, true)
	got, err := rawdb.ReadWavmSerializeVersion(db)
	Require(t, err)
	if got != WavmSerializeVersion {
		t.Fatalf("after missing-key purge, expected version %d, got %d", WavmSerializeVersion, got)
	}

	// Case 2: matching version. Re-seed wavm keys and confirm the validator
	// preserves them and reports purged=false.
	writeKeys(t, db, wavmKeys)
	purged, err = reconcileWavmSerializeVersion(db)
	Require(t, err)
	if purged {
		t.Fatal("Case 2: validator must report purged=false on matching version")
	}
	checkKeys(t, db, wavmKeys, true)
	checkKeys(t, db, armKeys, true)
	checkKeys(t, db, x86Keys, true)
	checkKeys(t, db, hostKeys, true)
	checkKeys(t, db, otherKeys, true)

	// Case 3: mismatched version. Wavm entries are purged, the wasmer-managed
	// prefixes survive untouched, and the version key is rewritten to current.
	Require(t, rawdb.WriteWavmSerializeVersion(db, WavmSerializeVersion+1))
	purged, err = reconcileWavmSerializeVersion(db)
	Require(t, err)
	if !purged {
		t.Fatal("Case 3: validator must report purged=true on mismatched version")
	}
	checkKeys(t, db, wavmKeys, false)
	checkKeys(t, db, armKeys, true)
	checkKeys(t, db, x86Keys, true)
	checkKeys(t, db, hostKeys, true)
	checkKeys(t, db, otherKeys, true)
	got, err = rawdb.ReadWavmSerializeVersion(db)
	Require(t, err)
	if got != WavmSerializeVersion {
		t.Fatalf("after mismatched-version purge, expected version %d, got %d", WavmSerializeVersion, got)
	}
}

// Empty-wasmdb startup must write the version key proactively rather than
// running the "missing key = old format" purge branch. Without this, the next
// non-empty startup would mistake the absence of the key for legacy bincode
// data and purge legitimate new-format entries activated during this session.
func TestValidateOrUpgradeWavmOnEmptyDbWritesVersionKey(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	// DB is empty: validator must write the version key and otherwise do nothing.
	purged, err := reconcileWavmSerializeVersion(db)
	Require(t, err)
	if purged {
		t.Fatal("empty wasmdb must report purged=false; nothing was deleted")
	}

	got, err := rawdb.ReadWavmSerializeVersion(db)
	Require(t, err)
	if got != WavmSerializeVersion {
		t.Fatalf("expected version %d on empty-db startup, got %d", WavmSerializeVersion, got)
	}
}

// Wasmer-only wasmdb (arm/x86/host but no wavm) must take the
// no-wavm-entries branch: write version key, no purge, no misleading warn.
func TestValidateOrUpgradeWavmSkipsPurgeOnWasmerOnlyDb(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	// Seed wasmer-managed prefixes but no wavm keys, no version key.
	armKeys := generateKeys([]byte{0x00, 'w', 'r'}, 5)
	x86Keys := generateKeys([]byte{0x00, 'w', 'x'}, 5)
	hostKeys := generateKeys([]byte{0x00, 'w', 'h'}, 5)
	writeKeys(t, db, armKeys)
	writeKeys(t, db, x86Keys)
	writeKeys(t, db, hostKeys)

	purged, err := reconcileWavmSerializeVersion(db)
	Require(t, err)
	if purged {
		t.Fatal("wasmer-only wasmdb must take the no-wavm-entries branch (purged=false)")
	}
	checkKeys(t, db, armKeys, true)
	checkKeys(t, db, x86Keys, true)
	checkKeys(t, db, hostKeys, true)
	got, err := rawdb.ReadWavmSerializeVersion(db)
	Require(t, err)
	if got != WavmSerializeVersion {
		t.Fatalf("expected version %d to be written, got %d", WavmSerializeVersion, got)
	}
}

// iteratorFailingDB injects iterator failures into deleteWasmEntries.
// `failNextAfter` exercises the end-of-loop it.Error() check;
// `errorAfter` exercises the mid-loop (batch-boundary) check by making
// Error() return non-nil while Next() keeps working.
type iteratorFailingDB struct {
	ethdb.Database
	nextCalls     *int // shared across iterators to budget by global progress
	failNextAfter int
	errorAfter    int
	injected      error
}

func (d *iteratorFailingDB) NewIterator(prefix []byte, start []byte) ethdb.Iterator {
	return &erroringIter{
		Iterator:      d.Database.NewIterator(prefix, start),
		nextCalls:     d.nextCalls,
		failNextAfter: d.failNextAfter,
		errorAfter:    d.errorAfter,
		injected:      d.injected,
	}
}

type erroringIter struct {
	ethdb.Iterator
	nextCalls     *int
	failNextAfter int
	errorAfter    int
	injected      error
	tripped       bool
}

func (it *erroringIter) Next() bool {
	if it.tripped {
		return false
	}
	if it.failNextAfter > 0 && *it.nextCalls >= it.failNextAfter {
		it.tripped = true
		return false
	}
	*it.nextCalls++
	return it.Iterator.Next()
}

func (it *erroringIter) Error() error {
	if it.tripped {
		return it.injected
	}
	if it.errorAfter > 0 && *it.nextCalls >= it.errorAfter {
		return it.injected
	}
	return it.Iterator.Error()
}

// End-of-loop it.Error() check: propagated, version stamp NOT advanced.
// FFI mismatch must short-circuit before touching the wasmdb: no purge, no
// version key written.
func TestValidateOrUpgradeWavmRefusesOnFFIMismatch(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	// Seed wavm entries so we'd observe a purge if the guard failed.
	wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, 5)
	writeKeys(t, db, wavmKeys)

	// NOTE: do NOT add t.Parallel() to any test that touches
	// readRustWavmFormatVersion: the package-level override is restored via
	// t.Cleanup at the end of this test, which is only safe under sequential
	// execution within the package.
	original := readRustWavmFormatVersion
	t.Cleanup(func() { readRustWavmFormatVersion = original })
	readRustWavmFormatVersion = func() uint32 { return WavmSerializeVersion + 1 }

	purged, err := reconcileWavmSerializeVersion(db)
	if err == nil {
		t.Fatal("expected mismatch error")
	}
	if !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("error must mention mismatch; got %v", err)
	}
	if purged {
		t.Fatal("purged must be false on mismatch")
	}

	// No side effects: keys still present, version key not written.
	checkKeys(t, db, wavmKeys, true)
	if _, readErr := rawdb.ReadWavmSerializeVersion(db); readErr == nil {
		t.Fatal("version key must not be written on mismatch")
	}
}

// Probe I/O failure must bail, not silently return false (a false return
// would skip the purge and leave stale entries for the decoder to reject
// later as "magic mismatch").
func TestValidateOrUpgradeWavmPropagatesProbeError(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	calls := 0
	injected := errors.New("injected probe I/O error")
	// errorAfter=1 fires Error() on the first Next() the probe issues.
	wrapped := &iteratorFailingDB{
		Database:   db,
		nextCalls:  &calls,
		errorAfter: 1,
		injected:   injected,
	}

	purged, err := reconcileWavmSerializeVersion(wrapped)
	if err == nil {
		t.Fatal("expected probe error to be propagated")
	}
	if !errors.Is(err, injected) {
		t.Fatalf("expected wrapped injected error, got %v", err)
	}
	if purged {
		t.Fatal("purged must be false when the probe errored out")
	}

	// Version key must NOT have been written: a future boot must retry.
	_, readErr := rawdb.ReadWavmSerializeVersion(db)
	if readErr == nil {
		t.Fatal("version key must not be written when the probe fails")
	}
}

func TestValidateOrUpgradeWavmPropagatesIteratorError(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, 20)
	writeKeys(t, db, wavmKeys)

	// 1 Next() for the wavmPrefixHasEntries probe; the next Next() (first
	// from the purge iterator) trips, exercising end-of-loop it.Error().
	calls := 0
	injected := errors.New("injected iterator I/O error")
	wrapped := &iteratorFailingDB{
		Database:      db,
		nextCalls:     &calls,
		failNextAfter: 1,
		injected:      injected,
	}

	purged, err := reconcileWavmSerializeVersion(wrapped)
	if err == nil {
		t.Fatal("expected iterator error to be propagated")
	}
	if !errors.Is(err, injected) {
		t.Fatalf("expected wrapped injected error, got %v", err)
	}
	if purged {
		t.Fatal("purged must be false when the purge errored out")
	}

	// Version key must NOT have been written; next boot must retry.
	_, readErr := rawdb.ReadWavmSerializeVersion(db)
	if readErr == nil {
		t.Fatal("version key must not be written when the purge fails")
	}
}

// Mid-loop it.Error() check at the batch-write boundary. Requires enough
// keys to push batch.ValueSize() over ethdb.IdealBatchSize (100KB) so the
// mid-loop check is the first error surface (vs the end-of-loop one tested
// above).
func TestValidateOrUpgradeWavmPropagatesIteratorErrorAtBatchBoundary(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	// 5000 35-byte-key deletes comfortably exceed IdealBatchSize (100KB).
	const numKeys = 5000
	wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, numKeys)
	writeKeys(t, db, wavmKeys)

	// Iteration runs normally; Error() starts firing after 100 Next() calls,
	// well before exhaustion. First batch fill then bails via mid-loop check.
	calls := 0
	injected := errors.New("injected mid-iteration I/O error")
	wrapped := &iteratorFailingDB{
		Database:   db,
		nextCalls:  &calls,
		errorAfter: 100,
		injected:   injected,
	}

	purged, err := reconcileWavmSerializeVersion(wrapped)
	if err == nil {
		t.Fatal("expected mid-loop iterator error to be propagated")
	}
	if !errors.Is(err, injected) {
		t.Fatalf("expected wrapped injected error, got %v", err)
	}
	if purged {
		t.Fatal("purged must be false when the purge errored out")
	}
	// Distinguishes mid-loop from end-of-loop: end-of-loop bails without
	// running batch.Write (all keys survive); mid-loop runs after at least
	// one batch.Write succeeded (some keys gone).
	survivors := 0
	for _, k := range wavmKeys {
		has, hasErr := db.Has(k)
		if hasErr != nil {
			t.Fatalf("Has(%x): %v", k, hasErr)
		}
		if has {
			survivors++
		}
	}
	if survivors == len(wavmKeys) {
		t.Fatalf("no keys were deleted; mid-loop check did not fire (all %d keys survived)", survivors)
	}
	if survivors == 0 {
		t.Fatalf("all keys were deleted; the error must have surfaced before the trailing batch.Write")
	}

	// Version key must not have been written.
	_, readErr := rawdb.ReadWavmSerializeVersion(db)
	if readErr == nil {
		t.Fatal("version key must not be written when the purge fails")
	}
}

// Pins outer-caller behavior: when reconcileWavmSerializeVersion
// reports purged=true, openDownloadedExecutionDB must skip the
// RebuildingDone stamp so the recovery rebuild runs.
func TestOpenDownloadedExecutionDBSkipsStampOnPurge(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Execution.Caching.StateScheme = rawdb.PathScheme
	nodeConfig.Chain.ID = 42161

	// Stale wavm entries with no version key — simulates a snapshot from
	// the bincode era; the validator must treat this as incompatible.
	{
		seedDB, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{
			MetricsNamespace:   "wasm/",
			Cache:              nodeConfig.Execution.Caching.DatabaseCache,
			Handles:            nodeConfig.Persistent.Handles,
			NoFreezer:          true,
			PebbleExtraOptions: nodeConfig.Persistent.Pebble.ExtraOptions("wasm"),
		})
		Require(t, err)
		wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, 5)
		writeKeys(t, seedDB, wavmKeys)
		Require(t, seedDB.Close())
	}

	executionDB, wasmDB, err := openDownloadedExecutionDB(stack, &nodeConfig, gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching), &nodeConfig.Persistent)
	Require(t, err)
	defer func() { Require(t, executionDB.Close()) }()

	wavmIt := wasmDB.NewIterator([]byte{0x00, 'w', 'w'}, nil)
	if wavmIt.Next() {
		t.Fatal("wavm entries must have been purged")
	}
	wavmIt.Release()

	got, err := rawdb.ReadWavmSerializeVersion(wasmDB)
	Require(t, err)
	if got != WavmSerializeVersion {
		t.Fatalf("expected version %d after purge, got %d", WavmSerializeVersion, got)
	}

	// Centerpiece: RebuildingPositionKey must NOT be set to RebuildingDone.
	has, err := wasmDB.Has(gethexec.RebuildingPositionKey)
	Require(t, err)
	if has {
		stored, err := gethexec.ReadFromKeyValueStore[common.Hash](wasmDB, gethexec.RebuildingPositionKey)
		Require(t, err)
		t.Fatalf("RebuildingPositionKey must not be set after a purge; openDownloadedExecutionDB stamped %x", stored)
	}
}

// Fresh snapshot (no purge): the RebuildingDone stamp still fires.
func TestOpenDownloadedExecutionDBStampsWhenNoPurge(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Execution.Caching.StateScheme = rawdb.PathScheme
	nodeConfig.Chain.ID = 42161

	executionDB, wasmDB, err := openDownloadedExecutionDB(stack, &nodeConfig, gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching), &nodeConfig.Persistent)
	Require(t, err)
	defer func() { Require(t, executionDB.Close()) }()

	stored, err := gethexec.ReadFromKeyValueStore[common.Hash](wasmDB, gethexec.RebuildingPositionKey)
	Require(t, err)
	if stored != gethexec.RebuildingDone {
		t.Fatalf("expected RebuildingDone stamp on fresh open, got %x", stored)
	}
}

// After a wavm purge, RebuildingPositionKey must be cleared so
// rebuildLocalWasm restarts recovery (a leftover "done" would skip it).
func TestValidateOrUpgradeWavmResetsRebuildingPositionAfterPurge(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}

	// Previously-completed rebuild + old-format wavm entries.
	wavmKeys := generateKeys([]byte{0x00, 'w', 'w'}, 5)
	writeKeys(t, db, wavmKeys)
	Require(t, gethexec.WriteToKeyValueStore(db, gethexec.RebuildingPositionKey, gethexec.RebuildingDone))

	purged, err := reconcileWavmSerializeVersion(db)
	Require(t, err)
	if !purged {
		t.Fatal("missing version key + wavm entries must trigger a purge")
	}
	checkKeys(t, db, wavmKeys, false)

	has, err := db.Has(gethexec.RebuildingPositionKey)
	Require(t, err)
	if has {
		t.Fatal("RebuildingPositionKey must be deleted after a wavm purge so rebuild restarts")
	}
}

// CI drift guard: Go and Rust constants must agree. Reads via FFI so the
// check is robust to source-format changes.
func TestWavmSerializeVersionMatchesRustConstant(t *testing.T) {
	rustVersion := programs.RustWavmFormatVersion()
	if rustVersion != WavmSerializeVersion {
		t.Fatalf("WavmSerializeVersion drift: Go=%d, Rust=%d. Bump both together.", WavmSerializeVersion, rustVersion)
	}
}

func TestPurgeVersion0WasmStoreEntries(t *testing.T) {
	stackConf := node.DefaultConfig
	stackConf.DataDir = t.TempDir()
	stack, err := node.New(&stackConf)
	if err != nil {
		t.Fatalf("Failed to create test stack: %v", err)
	}
	defer stack.Close()
	db, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{MetricsNamespace: "wasm/", Cache: config.NodeConfigDefault.Execution.Caching.DatabaseCache, Handles: config.NodeConfigDefault.Persistent.Handles, NoFreezer: true})
	if err != nil {
		t.Fatalf("Failed to open test db: %v", err)
	}
	var version0Keys [][]byte
	for i := 0; i < 20; i++ {
		version0Keys = append(version0Keys,
			append([]byte{0x00, 'w', 'a'}, testhelpers.RandomSlice(32)...))
		version0Keys = append(version0Keys,
			append([]byte{0x00, 'w', 'm'}, testhelpers.RandomSlice(32)...))
	}
	var collidedKeys [][]byte
	for i := 0; i < 5; i++ {
		collidedKeys = append(collidedKeys,
			append([]byte{0x00, 'w', 'a'}, testhelpers.RandomSlice(31)...))
		collidedKeys = append(collidedKeys,
			append([]byte{0x00, 'w', 'm'}, testhelpers.RandomSlice(31)...))
		collidedKeys = append(collidedKeys,
			append([]byte{0x00, 'w', 'a'}, testhelpers.RandomSlice(33)...))
		collidedKeys = append(collidedKeys,
			append([]byte{0x00, 'w', 'm'}, testhelpers.RandomSlice(33)...))
	}
	var otherKeys [][]byte
	for i := 0x00; i <= 0xff; i++ {
		if byte(i) == 'a' || byte(i) == 'm' {
			continue
		}
		otherKeys = append(otherKeys,
			append([]byte{0x00, 'w', byte(i)}, testhelpers.RandomSlice(32)...))
		otherKeys = append(otherKeys,
			append([]byte{0x00, 'w', byte(i)}, testhelpers.RandomSlice(32)...))
	}
	for i := 0; i < 10; i++ {
		var randomSlice []byte
		var j int
		for j = 0; j < 10; j++ {
			randomSlice = testhelpers.RandomSlice(testhelpers.RandomUint64(1, 40))
			if len(randomSlice) >= 3 && !bytes.Equal(randomSlice[:3], []byte{0x00, 'w', 'm'}) && !bytes.Equal(randomSlice[:3], []byte{0x00, 'w', 'a'}) {
				break
			}
		}
		if j == 10 {
			t.Fatal("Internal test error - failed to generate random key")
		}
		otherKeys = append(otherKeys, randomSlice)
	}
	writeKeys(t, db, version0Keys)
	writeKeys(t, db, collidedKeys)
	writeKeys(t, db, otherKeys)
	checkKeys(t, db, version0Keys, true)
	checkKeys(t, db, collidedKeys, true)
	checkKeys(t, db, otherKeys, true)
	prefixes, keyLength := rawdb.DeprecatedPrefixesV0()
	err = deleteWasmEntries(db, prefixes, true, keyLength)
	if err != nil {
		t.Fatal("Failed to purge version 0 keys, err:", err)
	}
	checkKeys(t, db, version0Keys, false)
	checkKeys(t, db, collidedKeys, true)
	checkKeys(t, db, otherKeys, true)
}

func TestOpenInitializeExecutionDbEmptyInit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Execution.Caching.StateScheme = env.GetTestStateScheme()
	nodeConfig.Chain.ID = 42161
	nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
	nodeConfig.Init.Empty = true
	nodeConfig.Init.ValidateGenesisAssertion = false

	l1Client := ethclient.NewClient(stack.Attach())

	executionDB, _, blockchain, _, err := OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)
	blockchain.Stop()
	err = executionDB.Close()
	Require(t, err)
}

// tarDirs writes the given directories under root into a tar archive.
func tarDirs(t *testing.T, root string, archivePath string, dirs ...string) {
	t.Helper()
	archiveFile, err := os.Create(archivePath)
	require.NoError(t, err)
	defer archiveFile.Close()
	tarWriter := tar.NewWriter(archiveFile)
	defer tarWriter.Close()
	for _, dir := range dirs {
		err := filepath.Walk(filepath.Join(root, dir), func(filePath string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			relativePath, err := filepath.Rel(root, filePath)
			if err != nil {
				return err
			}
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			header.Name = filepath.ToSlash(relativePath)
			if err := tarWriter.WriteHeader(header); err != nil || info.IsDir() {
				return err
			}
			file, err := os.Open(filePath) // #nosec G122
			if err != nil {
				return err
			}
			defer file.Close()
			_, err = io.Copy(tarWriter, file)
			return err
		})
		require.NoError(t, err)
	}
}

// A node booting from a downloaded snapshot has no init data reader, so its
// blockchain is opened from the snapshot's database.
func TestOpenInitializeExecutionDBFromSnapshot(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	newNodeConfig := func() config.NodeConfig {
		nodeConfig := config.NodeConfigDefault
		nodeConfig.Execution.Caching.StateScheme = env.GetTestStateScheme()
		nodeConfig.Chain.ID = 42161
		nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
		nodeConfig.Init.ValidateGenesisAssertion = false
		return nodeConfig
	}
	open := func(stack *node.Node, nodeConfig *config.NodeConfig) (ethdb.Database, *core.BlockChain) {
		executionDB, _, blockchain, _, err := OpenInitializeExecutionDB(
			ctx,
			stack,
			nodeConfig,
			new(big.Int).SetUint64(nodeConfig.Chain.ID),
			gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
			nil,
			&nodeConfig.Persistent,
			nil,
			chaininfo.RollupAddresses{},
		)
		require.NoError(t, err)
		require.NotNil(t, blockchain)
		return executionDB, blockchain
	}
	newStack := func() *node.Node {
		stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
		stackConfig.DBEngine = rawdb.DBPebble
		stack, err := node.New(stackConfig)
		require.NoError(t, err)
		return stack
	}

	source := newStack()
	sourceConfig := newNodeConfig()
	sourceConfig.Init.Empty = true
	executionDB, blockchain := open(source, &sourceConfig)
	blockchain.Stop()
	require.NoError(t, executionDB.Close())
	archivePath := path.Join(t.TempDir(), "snapshot.tar")
	tarDirs(t, source.InstanceDir(), archivePath, "l2chaindata", "wasm")
	require.NoError(t, source.Close())

	stack := newStack()
	defer stack.Close()
	nodeConfig := newNodeConfig()
	nodeConfig.Init.Url = "file:" + archivePath
	executionDB, blockchain = open(stack, &nodeConfig)
	blockchain.Stop()
	require.NoError(t, executionDB.Close())
}

func TestExtractSnapshot(t *testing.T) {
	testCases := []struct {
		name         string
		archiveFiles []string
		importWasm   bool
		wantFiles    []string
	}{
		{
			name:       "extractAll",
			importWasm: true,
			archiveFiles: []string{
				"arbitrumdata/000001.ldb",
				"l2chaindata/000001.ldb",
				"l2chaindata/ancients/000001.ldb",
				"nodes/000001.ldb",
				"wasm/000001.ldb",
			},
			wantFiles: []string{
				"arbitrumdata/000001.ldb",
				"l2chaindata/000001.ldb",
				"l2chaindata/ancients/000001.ldb",
				"nodes/000001.ldb",
				"wasm/000001.ldb",
			},
		},
		{
			name:       "extractAllButWasm",
			importWasm: false,
			archiveFiles: []string{
				"arbitrumdata/000001.ldb",
				"l2chaindata/000001.ldb",
				"nodes/000001.ldb",
				"wasm/000001.ldb",
			},
			wantFiles: []string{
				"arbitrumdata/000001.ldb",
				"l2chaindata/000001.ldb",
				"nodes/000001.ldb",
			},
		},
		{
			name:       "extractAllButWasmWithPrefixDot",
			importWasm: false,
			archiveFiles: []string{
				"./arbitrumdata/000001.ldb",
				"./l2chaindata/000001.ldb",
				"./nodes/000001.ldb",
				"./wasm/000001.ldb",
			},
			wantFiles: []string{
				"arbitrumdata/000001.ldb",
				"l2chaindata/000001.ldb",
				"nodes/000001.ldb",
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// Create archive with dummy files
			archiveDir := t.TempDir()
			archivePath := path.Join(archiveDir, "archive.tar")
			{
				// Create context to close the file handlers
				archiveFile, err := os.Create(archivePath)
				Require(t, err)
				defer archiveFile.Close()
				tarWriter := tar.NewWriter(archiveFile)
				defer tarWriter.Close()
				for _, relativePath := range testCase.archiveFiles {
					filePath := path.Join(archiveDir, relativePath)
					dir := filepath.Dir(filePath)
					const dirPerm = 0700
					err := os.MkdirAll(dir, dirPerm)
					Require(t, err)
					const filePerm = 0600
					err = os.WriteFile(filePath, []byte{0xbe, 0xef}, filePerm)
					Require(t, err)
					file, err := os.Open(filePath)
					Require(t, err)
					info, err := file.Stat()
					Require(t, err)
					header, err := tar.FileInfoHeader(info, "")
					Require(t, err)
					header.Name = relativePath
					err = tarWriter.WriteHeader(header)
					Require(t, err)
					_, err = io.Copy(tarWriter, file)
					Require(t, err)
				}
			}

			// Extract archive and compare contents
			targetDir := t.TempDir()
			err := extractSnapshot(archivePath, targetDir, testCase.importWasm)
			Require(t, err, "failed to extract snapshot")
			gotFiles := []string{}
			err = filepath.WalkDir(targetDir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !d.IsDir() {
					gotFiles = append(gotFiles, path)
				}
				return nil
			})
			Require(t, err)
			slices.Sort(gotFiles)
			for i, f := range testCase.wantFiles {
				testCase.wantFiles[i] = path.Join(targetDir, f)
			}
			if diff := cmp.Diff(gotFiles, testCase.wantFiles); diff != "" {
				t.Fatal("extracted files don't match", diff)
			}
		})
	}
}

func TestIsWasmDb(t *testing.T) {
	testCases := []struct {
		path string
		want bool
	}{
		{"wasm", true},
		{"wasm/", true},
		{"wasm/something", true},
		{"/wasm", true},
		{"./wasm", true},
		{"././wasm", true},
		{"/./wasm", true},
		{"WASM", true},
		{"wAsM", true},
		{"nitro/../wasm", true},
		{"/nitro/../wasm", true},
		{".//nitro/.//../wasm", true},
		{"not-wasm", false},
		{"l2chaindata/example@@", false},
		{"somedir/wasm", false},
	}
	for _, testCase := range testCases {
		name := fmt.Sprintf("%q", testCase.path)
		t.Run(name, func(t *testing.T) {
			got := isWasmDB(testCase.path)
			if testCase.want != got {
				t.Fatalf("want %v, but got %v", testCase.want, got)
			}
		})
	}
}

func TestInitConfigMustNotBeEmptyWhenGenesisJsonIsPresent(t *testing.T) {
	initConfig := conf.InitConfigDefault
	initConfig.GenesisJsonFile = "./genesis.json"
	initConfig.Empty = true
	err := initConfig.Validate()
	if err == nil {
		t.Fatal("expected error when both GenesisJsonFile and Empty are set")
	}
	if !strings.Contains(err.Error(), "init config cannot be both empty and have a genesis json file specified") {
		t.Fatal("expected conflict detection")
	}
}

func TestGetGenesisFileNameFromDirectoryWithCorrectFile(t *testing.T) {
	tempDir := t.TempDir()
	chainId := uint64(42161)
	genesisFileName := fmt.Sprintf("%d.json", chainId)
	genesisFilePath := tempDir + "/" + genesisFileName
	chainConfigSerialized, err := json.Marshal(params.ChainConfig{
		ChainID: big.NewInt(int64(chainId)),
	})
	Require(t, err)
	genesis := core.Genesis{
		SerializedChainConfig: string(chainConfigSerialized),
		GasLimit:              0,
		Difficulty:            big.NewInt(0),
		Alloc:                 core.GenesisAlloc{},
	}
	genesisBytes, err := genesis.MarshalJSON()
	Require(t, err)
	err = os.WriteFile(genesisFilePath, genesisBytes, 0600)
	Require(t, err)
	result, err := GetGenesisFileNameFromDirectory(tempDir, chainId)
	Require(t, err)
	if result != genesisFilePath {
		t.Fatalf("expected %s, got %s", genesisFilePath, result)
	}
}

func TestGetGenesisFileNameFromDirectoryWithWrongFileName(t *testing.T) {
	tempDir := t.TempDir()
	chainId := uint64(42161)
	genesisFileName := fmt.Sprintf("%d_wrong.json", chainId)
	genesisFilePath := tempDir + "/" + genesisFileName
	chainConfigSerialized, err := json.Marshal(params.ChainConfig{
		ChainID: big.NewInt(int64(chainId)),
	})
	Require(t, err)
	genesis := core.Genesis{
		SerializedChainConfig: string(chainConfigSerialized),
		GasLimit:              0,
		Difficulty:            big.NewInt(0),
		Alloc:                 core.GenesisAlloc{},
	}
	genesisBytes, err := genesis.MarshalJSON()
	Require(t, err)
	err = os.WriteFile(genesisFilePath, genesisBytes, 0600)
	Require(t, err)
	_, err = GetGenesisFileNameFromDirectory(tempDir, chainId)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestGetGenesisFileNameFromDirectoryWithWrongChainId(t *testing.T) {
	tempDir := t.TempDir()
	chainId := uint64(42161)
	wrongChainId := uint64(42162)
	genesisFileName := fmt.Sprintf("%d.json", chainId)
	genesisFilePath := tempDir + "/" + genesisFileName
	chainConfigSerialized, err := json.Marshal(params.ChainConfig{
		ChainID: big.NewInt(int64(wrongChainId)),
	})
	Require(t, err)
	genesis := core.Genesis{
		SerializedChainConfig: string(chainConfigSerialized),
		GasLimit:              0,
		Difficulty:            big.NewInt(0),
		Alloc:                 core.GenesisAlloc{},
	}
	genesisBytes, err := genesis.MarshalJSON()
	Require(t, err)
	err = os.WriteFile(genesisFilePath, genesisBytes, 0600)
	Require(t, err)
	_, err = GetGenesisFileNameFromDirectory(tempDir, chainId)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestSimpleCheckDBDir(t *testing.T) {
	t.Parallel()

	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig := config.NodeConfigDefault

	err = checkDBDir(stack, &nodeConfig)
	Require(t, err)

}

func TestCheckDBDirReturnsErrorOnl2chaindataWrongDir(t *testing.T) {
	t.Parallel()

	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	rootTargetDir := t.TempDir()
	targetDir := filepath.Join(rootTargetDir, "do_not_exist")

	stackConfig := testhelpers.CreateStackConfigForTest(targetDir)
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	// We create a l2chaindata on the data directory to simulate putting it in the wrong place
	instdir := filepath.Join(targetDir, "l2chaindata")
	err = os.MkdirAll(instdir, 0700)
	Require(t, err)

	nodeConfig := config.NodeConfigDefault

	err = checkDBDir(stack, &nodeConfig)
	require.Error(t, err)
	require.ErrorContains(t, err, "have you placed the database in the wrong directory?")
}

// os.Stat failing for any reason other than the path not existing used to leave info nil
// and panic on info.IsDir().
func TestDirExists(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	dir := filepath.Join(parent, "dir")
	Require(t, os.MkdirAll(dir, 0700))
	regularFile := filepath.Join(parent, "file")
	Require(t, os.WriteFile(regularFile, []byte{1}, 0600))

	require.True(t, dirExists(dir))
	require.False(t, dirExists(filepath.Join(parent, "missing")))
	require.False(t, dirExists(regularFile))
	require.False(t, dirExists(filepath.Join(regularFile, "under-a-file")))
}

func TestCheckDBDirNamesUnexpectedFiles(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	for _, dir := range []string{"l2chaindata", "arbitrumdata", "nodes"} {
		Require(t, os.MkdirAll(filepath.Join(stack.InstanceDir(), dir), 0700))
	}

	nodeConfig := config.NodeConfigDefault

	err = checkDBDir(stack, &nodeConfig)
	require.Error(t, err)
	require.ErrorContains(t, err, "found 2 unexpected files in database directory")
	require.ErrorContains(t, err, stack.InstanceDir())
	require.ErrorContains(t, err, "arbitrumdata, nodes")
}

func TestOpenExistingExecutionDBRefusesDataWithoutChainConfig(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	// A database that holds data but never had its chain config written, as an init that
	// died between extracting a snapshot and writing genesis would leave behind.
	db, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{NoFreezer: true})
	Require(t, err)
	Require(t, db.Put([]byte("key"), []byte("value")))
	Require(t, db.Close())

	nodeConfig := config.NodeConfigDefault
	_, _, _, _, err = OpenExistingExecutionDB(
		stack,
		&nodeConfig,
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "holds data but no stored chain config")
}

// A node that opened its databases and shut down before writing genesis must still be able
// to initialize on the next boot, so the open must leave l2chaindata empty for the
// no-chain-config path to keep telling that apart from a database holding data.
func TestOpenExistingExecutionDBAllowsDatabaseOpenedButNeverInitialized(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)

	nodeConfig := config.NodeConfigDefault
	cacheConfig := gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching)

	opened, err := openExecutionDB(stack, &nodeConfig, cacheConfig, &nodeConfig.Persistent)
	Require(t, err)
	empty, err := databaseIsEmpty(opened.executionDB)
	Require(t, err)
	require.True(t, empty, "opening l2chaindata must not write to it")
	Require(t, opened.executionDB.Close())
	Require(t, opened.wasmDB.Close())
	stack.Close()

	reopenedStack, err := node.New(stackConfig)
	Require(t, err)
	defer reopenedStack.Close()

	executionDB, _, _, chainConfig, err := OpenExistingExecutionDB(
		reopenedStack,
		&nodeConfig,
		cacheConfig,
		nil,
		&nodeConfig.Persistent,
	)
	Require(t, err)
	require.Nil(t, executionDB, "a database opened but never initialized must fall through to initialization")
	require.Nil(t, chainConfig)
}

// An unreadable database must not be mistaken for an empty one, because the caller responds
// to empty by initializing a fresh chain in its place. Pebble treats on-disk corruption found
// while reading as fatal, so the refusal surfaces as a panic rather than as a returned error.
func TestOpenExistingExecutionDBRefusesUnreadableDatabase(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)

	db, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{NoFreezer: true})
	Require(t, err)
	batch := db.NewBatch()
	for i := 0; i < 20000; i++ {
		Require(t, batch.Put([]byte{byte(i >> 8), byte(i)}, make([]byte, 200))) // #nosec G115
	}
	Require(t, batch.Write())
	Require(t, db.Compact(nil, nil))
	Require(t, db.Close())
	dbDir := filepath.Join(stack.InstanceDir(), "l2chaindata")
	stack.Close()

	entries, err := os.ReadDir(dbDir)
	Require(t, err)
	corrupted := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".sst") {
			continue
		}
		path := filepath.Join(dbDir, entry.Name())
		data, err := os.ReadFile(path)
		Require(t, err)
		// Flipping bytes in place keeps the file size, which pebble checks on open, so the
		// failure surfaces from the first read rather than from the open.
		for i := 100; i < len(data)/2; i++ {
			data[i] ^= 0xff
		}
		Require(t, os.WriteFile(path, data, 0600)) // #nosec G703
		corrupted++
	}
	require.NotZero(t, corrupted, "found no sstables to corrupt, the database layout might have changed")

	// The stack is intentionally left open: after pebble aborts a read on corruption, its file
	// cache still holds a reference to the poisoned sstable and Close panics on it.
	reopenedStack, err := node.New(stackConfig)
	Require(t, err)

	nodeConfig := config.NodeConfigDefault
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _, _, _, err = OpenExistingExecutionDB(
			reopenedStack,
			&nodeConfig,
			gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
			nil,
			&nodeConfig.Persistent,
		)
	}()
	require.NotNil(t, recovered, "opening a corrupted database must not succeed, got err=%v", err)
	require.Contains(t, fmt.Sprint(recovered), "on-disk corruption")
}

// An interrupted database conversion leaves the canary next to partial data and no chain
// config, so it must be diagnosed as such rather than as a database missing its config.
func TestOpenExistingExecutionDBReportsUnfinishedConversion(t *testing.T) {
	t.Parallel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	db, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{NoFreezer: true})
	Require(t, err)
	Require(t, db.Put([]byte("key"), []byte("value")))
	Require(t, dbutil.PutUnfinishedConversionCanary(db))
	Require(t, db.Close())

	nodeConfig := config.NodeConfigDefault
	_, _, _, _, err = OpenExistingExecutionDB(
		stack,
		&nodeConfig,
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
	)
	require.Error(t, err)
	require.ErrorContains(t, err, "unfinished database conversion")
	require.NotContains(t, err.Error(), "holds data but no stored chain config")
}

// On a chain whose genesis block number is not 0, such as Arbitrum One, blocks below it are
// classic blocks that live only in the ancient store, and the stored chain config is keyed
// by the hash of block 0. Reading the config therefore needs the ancients attached, which a
// probe cannot do while also tolerating a freezer table the store predates.
func TestOpenExistingExecutionDBReadsChainConfigKeyedByAncientBlockZero(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = 42161
	nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
	nodeConfig.Init.DevInit = true
	nodeConfig.Init.DevInitAddress = "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	nodeConfig.Init.ValidateGenesisAssertion = false
	cacheConfig := gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching)

	l1Client := ethclient.NewClient(stack.Attach())
	executionDB, wasmDB, blockchain, _, err := OpenInitializeExecutionDB(
		ctx, stack, &nodeConfig, new(big.Int).SetUint64(nodeConfig.Chain.ID),
		cacheConfig, nil, &nodeConfig.Persistent, l1Client, chaininfo.RollupAddresses{},
	)
	Require(t, err)
	genesis := blockchain.Genesis()
	blockchain.Stop()

	// Move block 0 into the ancient store and drop its key-value canonical hash, which is
	// the shape Arbitrum One's imported classic segment has on disk.
	emptyReceipts, err := rlp.EncodeToBytes([]*types.Receipt{})
	Require(t, err)
	_, err = rawdb.WriteAncientBlocks(executionDB, []*types.Block{genesis}, []rlp.RawValue{emptyReceipts})
	Require(t, err)
	Require(t, executionDB.SyncAncient())
	rawdb.DeleteCanonicalHash(executionDB, 0)
	Require(t, executionDB.Close())
	Require(t, wasmDB.Close())
	stack.Close()

	reopenedStack, err := node.New(stackConfig)
	Require(t, err)
	defer reopenedStack.Close()

	probe, err := reopenedStack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{ReadOnly: true, NoFreezer: true})
	Require(t, err)
	require.Nil(t, gethexec.TryReadStoredChainConfig(probe),
		"a probe without the freezer cannot reach block 0, so it must not be the handle the chain config is read from")
	Require(t, probe.Close())

	reopenedDB, _, reopenedBlockchain, chainConfig, err := OpenExistingExecutionDB(
		reopenedStack, &nodeConfig, cacheConfig, nil, &nodeConfig.Persistent,
	)
	Require(t, err)
	require.NotNil(t, chainConfig, "a database whose block 0 is in the ancient store was not recognized as initialized")
	require.Equal(t, nodeConfig.Chain.ID, chainConfig.ChainID.Uint64())
	require.NotNil(t, reopenedBlockchain)
	reopenedBlockchain.Stop()
	Require(t, reopenedDB.Close())
}

func TestOpenExistingExecutionDBWithMissingFreezerTable(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = 42161
	nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
	nodeConfig.Init.DevInit = true
	nodeConfig.Init.DevInitAddress = "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	nodeConfig.Init.ValidateGenesisAssertion = false

	l1Client := ethclient.NewClient(stack.Attach())
	executionDB, _, blockchain, _, err := OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)
	blockchain.Stop()
	Require(t, executionDB.Close())
	ancientDir := filepath.Join(stack.InstanceDir(), "l2chaindata", "ancient", "chain")
	stack.Close()

	// A store written before a chain freezer table was added upstream has no files for it.
	entries, err := os.ReadDir(ancientDir)
	Require(t, err)
	removed := 0
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), rawdb.ChainFreezerBALTable+".") {
			Require(t, os.Remove(filepath.Join(ancientDir, entry.Name())))
			removed++
		}
	}
	require.NotZero(t, removed, "expected files for the %q freezer table", rawdb.ChainFreezerBALTable)

	reopenedStack, err := node.New(stackConfig)
	Require(t, err)
	defer reopenedStack.Close()

	reopenedDB, _, reopenedBlockchain, chainConfig, err := OpenExistingExecutionDB(
		reopenedStack,
		&nodeConfig,
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
	)
	Require(t, err)
	require.NotNil(t, chainConfig, "existing database was not recognized as initialized")
	require.Equal(t, nodeConfig.Chain.ID, chainConfig.ChainID.Uint64())
	require.NotNil(t, reopenedDB)
	reopenedBlockchain.Stop()
	Require(t, reopenedDB.Close())
}

func TestCheckAndDownloadDBNoSnapshot(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig := config.NodeConfigDefault

	downloaded, err := checkAndDownloadDB(ctx, stack, &nodeConfig)
	Require(t, err)
	require.False(t, downloaded)
}

func getInitHelper(t *testing.T, ownerAddress string, chainID uint64, emptyState bool, importFile, genesisJsonFile, inlineGenesisJson string, useDevInit, skipInitDataReader bool) (statetransfer.InitDataReader, *params.ChainConfig, *params.ArbOSInit, ethdb.Database, func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	cleanup := func() {
		stack.Close()
	}

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Execution.Caching.StateScheme = rawdb.PathScheme
	nodeConfig.Chain.ID = chainID
	nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
	if emptyState {
		nodeConfig.Init.Empty = emptyState
	}

	if importFile != "" {
		nodeConfig.Init.ImportFile = importFile
	}
	if genesisJsonFile != "" {
		nodeConfig.Init.GenesisJsonFile = genesisJsonFile
	}
	if inlineGenesisJson != "" {
		nodeConfig.Init.GenesisJson = inlineGenesisJson
	}

	if useDevInit {
		nodeConfig.Init.DevInit = true
	}

	nodeConfig.Init.DevInitAddress = ownerAddress
	nodeConfig.Init.ValidateGenesisAssertion = false

	l1Client := ethclient.NewClient(stack.Attach())

	executionDB, _, _, _, err := OpenInitializeExecutionDB(
		ctx,
		stack,
		&nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)

	// This means no init method is supplied to GetInit
	if skipInitDataReader {
		nodeConfig.Init.Empty = false
		nodeConfig.Init.ImportFile = ""
		nodeConfig.Init.GenesisJsonFile = ""
		nodeConfig.Init.GenesisJson = ""
		nodeConfig.Init.DevInit = false
	}

	// We already call getInit once inside openInitializeExecutionDB but calling a
	// second time is okay since we're just loading configs
	initDataReader, chainConfig, arbOsInit, err := GetInit(&nodeConfig, executionDB)
	return initDataReader, chainConfig, arbOsInit, executionDB, cleanup, err

}

func TestSimpleGetInit(t *testing.T) {
	t.Parallel()

	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	expectedChainConfig := chaininfo.ArbitrumDevTestChainConfig()
	initDataReader, chainConfig, arbOsInit, _, cleanup, err := getInitHelper(t, ownerAddress, expectedChainConfig.ChainID.Uint64(), false, "", "", "", true, false)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected chainConfig to be non nil")
	}

	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("Expected nil arbOsInit but got  = %v", arbOsInit)
	}

	if initDataReader == nil {
		t.Fatalf("initDataReader shouldn't be nil")
	}

	chainOwner, err := initDataReader.GetChainOwner()
	Require(t, err)

	expectedOwnerAddress := common.HexToAddress(ownerAddress)
	if chainOwner != expectedOwnerAddress {
		t.Fatalf("chainOwner address %s does not match expected address: %s", chainOwner.Hex(), expectedOwnerAddress.Hex())
	}

	blockNumber, err := initDataReader.GetNextBlockNumber()
	Require(t, err)

	if blockNumber != 0 {
		t.Fatalf("GetNextBlockNumber expected to return 0 but returned: %d", blockNumber)
	}

	err = initDataReader.Close()
	Require(t, err)
}

// Tests GetInit by not setting any init method. In which case GetInit would
// return a nil initDataReader with a chainConfig read using TryReadStoredChainConfig
func TestGetInitSkipInitDataReader(t *testing.T) {
	t.Parallel()

	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	expectedChainConfig := chaininfo.ArbitrumRollupGoerliTestnetChainConfig()
	initDataReader, chainConfig, arbOsInit, _, cleanup, err := getInitHelper(t, ownerAddress, expectedChainConfig.ChainID.Uint64(), false, "", "", "", true, true)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected chainConfig to be non nil")
	}

	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("Expected nil arbOsInit but got  = %v", arbOsInit)
	}

	if initDataReader != nil {
		t.Fatalf("initDataReader expected to be nil")
	}
}

func TestGetInitWithEmpty(t *testing.T) {
	t.Parallel()

	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	expectedChainConfig := chaininfo.ArbitrumOneChainConfig()
	initDataReader, chainConfig, arbOsInit, _, cleanup, err := getInitHelper(t, ownerAddress, expectedChainConfig.ChainID.Uint64(), true, "", "", "", false, false)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected chainConfig to be non nil")
	}

	// needed since ArbOne chain genesis is non zero
	expectedChainConfig.ArbitrumChainParams.GenesisBlockNum = config.NodeConfigDefault.Init.DevInitBlockNum
	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("Expected nil arbOsInit but got  = %v", arbOsInit)
	}

	if initDataReader == nil {
		t.Fatalf("initDataReader shouldn't be nil")
	}

	chainOwner, err := initDataReader.GetChainOwner()
	Require(t, err)

	// initData is mostly empty when Init.Empty is set to true therefore we never set owner
	// address so we should expect it to be the zero address
	emptyAdress := "0x0000000000000000000000000000000000000000"
	expectedOwnerAddress := common.HexToAddress(emptyAdress)
	if chainOwner != expectedOwnerAddress {
		t.Fatalf("chainOwner address %s does not match expected empty address: %s", chainOwner.Hex(), expectedOwnerAddress.Hex())
	}

	blockNumber, err := initDataReader.GetNextBlockNumber()
	Require(t, err)

	if blockNumber != 0 {
		t.Fatalf("GetNextBlockNumber expected to return 0 but returned: %d", blockNumber)
	}

	err = initDataReader.Close()
	Require(t, err)
}

func TestGetInitWithImportFile(t *testing.T) {
	t.Parallel()

	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	importFile := "testdata/initFileContent.json"
	expectedChainConfig := chaininfo.ArbitrumDevTestAnyTrustChainConfig()
	initDataReader, chainConfig, arbOsInit, _, cleanup, err := getInitHelper(t, ownerAddress, expectedChainConfig.ChainID.Uint64(), false, importFile, "", "", false, false)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected chainConfig to be non nil")
	}

	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("Expected nil arbOsInit but got  = %v", chainConfig)
	}

	if initDataReader == nil {
		t.Fatalf("initDataReader shouldn't be nil")
	}

	chainOwner, err := initDataReader.GetChainOwner()
	Require(t, err)

	// JsonInitDataReader always returns empty owner address
	emptyAdress := "0x0000000000000000000000000000000000000000"
	expectedOwnerAddress := common.HexToAddress(emptyAdress)
	if chainOwner != expectedOwnerAddress {
		t.Fatalf("chainOwner address %s does not match expected empty address: %s", chainOwner.Hex(), expectedOwnerAddress.Hex())
	}

	blockNumber, err := initDataReader.GetNextBlockNumber()
	Require(t, err)

	if blockNumber != 0 {
		t.Fatalf("GetNextBlockNumber expected to return 100 but returned: %d", blockNumber)
	}

	err = initDataReader.Close()
	Require(t, err)
}

func TestGetInitWithGenesis(t *testing.T) {
	t.Parallel()

	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	genesisJsonFile := "testdata/testGenesis.json"
	expectedChainIdNum := uint64(3503995874084926)
	initDataReader, chainConfig, arbOsInit, _, cleanup, err := getInitHelper(t, ownerAddress, expectedChainIdNum, false, "", genesisJsonFile, "", false, false)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected non nil chainConfig")
	}

	// First make sure some key fields have the expected value
	expectedChainId := new(big.Int).SetUint64(expectedChainIdNum)
	if chainConfig.ChainID.Uint64() != expectedChainId.Uint64() {
		t.Fatalf("chainConfig chainID %d does not match expected chain ID: %d", chainConfig.ChainID, expectedChainId)
	}
	if *chainConfig.CancunTime != 60 {
		t.Fatalf("expected chainConfig.CancunTime to be 60 but got: %d", *chainConfig.CancunTime)
	}

	if *chainConfig.PragueTime != 120 {
		t.Fatalf("expected chainConfig.PragueTime to be 120 but got: %d", *chainConfig.PragueTime)
	}

	// Make sure getInitHelper read the correct genesis file with all its fields
	genesisJson, err := os.ReadFile(genesisJsonFile)
	Require(t, err)
	var gen core.Genesis
	err = json.Unmarshal(genesisJson, &gen)
	Require(t, err)
	expectedChainConfig, err := gen.GetConfig()
	Require(t, err)

	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("arbOsInit expected to be nil")
	}

	if initDataReader == nil {
		t.Fatalf("initDataReader shouldn't be nil")
	}

	chainOwner, err := initDataReader.GetChainOwner()
	Require(t, err)

	// We never init owner address when GenesisJsonFile != "", therefore we should expect the zero address
	emptyAdress := "0x0000000000000000000000000000000000000000"
	expectedOwnerAddress := common.HexToAddress(emptyAdress)
	if chainOwner != expectedOwnerAddress {
		t.Fatalf("chainOwner address %s does not match expected empty address: %s", chainOwner.Hex(), expectedOwnerAddress.Hex())
	}

	blockNumber, err := initDataReader.GetNextBlockNumber()
	Require(t, err)

	if blockNumber != 0 {
		t.Fatalf("GetNextBlockNumber expected to return 0 but returned: %d", blockNumber)
	}

	err = initDataReader.Close()
	Require(t, err)
}

func makeInlineTestGenesis(t *testing.T, chainId uint64, cancunTime uint64) string {
	t.Helper()
	chainConfigSerialized, err := json.Marshal(params.ChainConfig{
		ChainID:    new(big.Int).SetUint64(chainId),
		CancunTime: &cancunTime,
	})
	Require(t, err)
	gen := core.Genesis{
		SerializedChainConfig: string(chainConfigSerialized),
		GasLimit:              0,
		Difficulty:            big.NewInt(0),
		Alloc:                 core.GenesisAlloc{},
	}
	genesisBytes, err := gen.MarshalJSON()
	Require(t, err)
	return string(genesisBytes)
}

func TestGetInitWithInlineGenesis(t *testing.T) {
	t.Parallel()

	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	genesisJson, err := os.ReadFile("testdata/testGenesis.json")
	Require(t, err)
	var gen core.Genesis
	Require(t, json.Unmarshal(genesisJson, &gen))
	expectedChainIdNum := uint64(3503995874084926)

	initDataReader, chainConfig, arbOsInit, _, cleanup, err := getInitHelper(t, ownerAddress, expectedChainIdNum, false, "", "", string(genesisJson), false, false)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected non nil chainConfig")
	}
	// The inline genesis must produce the same chain config as the same
	// document supplied as a file (see TestGetInitWithGenesis)
	expectedChainConfig, err := gen.GetConfig()
	Require(t, err)
	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("arbOsInit expected to be nil")
	}
	if initDataReader == nil {
		t.Fatalf("initDataReader shouldn't be nil")
	}
	err = initDataReader.Close()
	Require(t, err)
}

func TestGetInitInlineGenesisPrecedence(t *testing.T) {
	t.Parallel()

	chainId := uint64(42161)
	inlineGenJson := makeInlineTestGenesis(t, chainId, 111)
	fileGenJson := makeInlineTestGenesis(t, chainId, 222)
	genesisFile := filepath.Join(t.TempDir(), "genesis.json")
	Require(t, os.WriteFile(genesisFile, []byte(fileGenJson), 0600))

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = chainId
	nodeConfig.Init.GenesisJson = inlineGenJson
	nodeConfig.Init.GenesisJsonFile = genesisFile

	// default mode: the inline genesis wins over the file
	_, chainConfig, _, err := GetInit(&nodeConfig, nil)
	Require(t, err)
	if *chainConfig.CancunTime != 111 {
		t.Fatalf("expected inline genesis to win, got CancunTime %d", *chainConfig.CancunTime)
	}

	// explicit file mode overrides the precedence
	nodeConfig.Init.GenesisMode = conf.GenesisModeFile
	_, chainConfig, _, err = GetInit(&nodeConfig, nil)
	Require(t, err)
	if *chainConfig.CancunTime != 222 {
		t.Fatalf("expected genesis file to win with genesis-mode=file, got CancunTime %d", *chainConfig.CancunTime)
	}

	// explicit inline mode
	nodeConfig.Init.GenesisMode = conf.GenesisModeInline
	_, chainConfig, _, err = GetInit(&nodeConfig, nil)
	Require(t, err)
	if *chainConfig.CancunTime != 111 {
		t.Fatalf("expected inline genesis to win with genesis-mode=inline, got CancunTime %d", *chainConfig.CancunTime)
	}

	// no inline genesis: default mode falls back to the file
	nodeConfig.Init.GenesisMode = conf.GenesisModeDefault
	nodeConfig.Init.GenesisJson = ""
	_, chainConfig, _, err = GetInit(&nodeConfig, nil)
	Require(t, err)
	if *chainConfig.CancunTime != 222 {
		t.Fatalf("expected fallback to genesis file when inline genesis is absent, got CancunTime %d", *chainConfig.CancunTime)
	}
}

func TestGetInitInlineGenesisMalformed(t *testing.T) {
	t.Parallel()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = 42161
	nodeConfig.Init.GenesisJson = `{"gasLimit":"0x0","difficulty":"0x0","alloc":{"0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E":{"balance":"not-a-number"}}}`

	_, _, _, err := GetInit(&nodeConfig, nil)
	if err == nil {
		t.Fatal("expected malformed inline genesis to fail at init")
	}
}

func TestGetInitInlineGenesisWrongChainId(t *testing.T) {
	t.Parallel()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = 42161
	nodeConfig.Init.GenesisJson = makeInlineTestGenesis(t, 42162, 0)

	// GetInit is faithful to the init source; the mismatch against the
	// configured chain id is caught at boot by validateConfiguredChainId
	_, chainConfig, _, err := GetInit(&nodeConfig, nil)
	Require(t, err)
	if chainConfig.ChainID.Uint64() != 42162 {
		t.Fatal("expected genesis chain id 42162, got:", chainConfig.ChainID)
	}

	err = validateConfiguredChainId(chainConfig, new(big.Int).SetUint64(nodeConfig.Chain.ID))
	if err == nil {
		t.Fatal("expected error when genesis chain id does not match configured chain id")
	}
	if !strings.Contains(err.Error(), "but configured chain ID is") {
		t.Fatal("expected chain id mismatch error, got:", err.Error())
	}

	Require(t, validateConfiguredChainId(chainConfig, new(big.Int).SetUint64(42162)))

	if err := validateConfiguredChainId(&params.ChainConfig{}, new(big.Int).SetUint64(42161)); err == nil {
		t.Fatal("expected error for chain config without chain id")
	}
}

func TestGetInitInlineGenesisConflictsWithDevInit(t *testing.T) {
	t.Parallel()

	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = 42161
	nodeConfig.Init.GenesisJson = makeInlineTestGenesis(t, 42161, 0)
	nodeConfig.Init.DevInit = true

	_, _, _, err := GetInit(&nodeConfig, nil)
	if err == nil {
		t.Fatal("expected error when both dev-init and inline genesis are supplied")
	}
	if !strings.Contains(err.Error(), "multiple init methods supplied") {
		t.Fatal("expected multiple init methods error, got:", err.Error())
	}
}

func TestGetInitResolvedGenesisJsonFile(t *testing.T) {
	t.Parallel()

	chainId := uint64(42161)
	genesisFile := filepath.Join(t.TempDir(), "genesis.json")
	Require(t, os.WriteFile(genesisFile, []byte(makeInlineTestGenesis(t, chainId, 333)), 0600))

	// default mode: the directory file resolved at config parse time is used
	nodeConfig := config.NodeConfigDefault
	nodeConfig.Chain.ID = chainId
	nodeConfig.Init.SetResolvedGenesisJsonFile(genesisFile)
	_, chainConfig, _, err := GetInit(&nodeConfig, nil)
	Require(t, err)
	if *chainConfig.CancunTime != 333 {
		t.Fatalf("expected genesis from resolved directory file, got CancunTime %d", *chainConfig.CancunTime)
	}

	// explicit directory mode uses the resolved file without rescanning the directory
	nodeConfig.Init.GenesisMode = conf.GenesisModeDirectory
	nodeConfig.Init.GenesisJsonFileDirectory = "/nonexistent"
	_, chainConfig, _, err = GetInit(&nodeConfig, nil)
	Require(t, err)
	if *chainConfig.CancunTime != 333 {
		t.Fatalf("expected genesis-mode directory to use the resolved file, got CancunTime %d", *chainConfig.CancunTime)
	}
}

func TestInitConfigInlineGenesisValidation(t *testing.T) {
	gen := makeInlineTestGenesis(t, 42161, 0)

	initConfig := conf.InitConfigDefault
	initConfig.GenesisJson = gen
	initConfig.Empty = true
	err := initConfig.Validate()
	if err == nil || !strings.Contains(err.Error(), "cannot be both empty") {
		t.Fatal("expected conflict between empty and inline genesis, got:", err)
	}

	initConfig = conf.InitConfigDefault
	initConfig.Empty = true
	initConfig.SetResolvedGenesisJsonFile("/some/genesis.json")
	err = initConfig.Validate()
	if err == nil || !strings.Contains(err.Error(), "cannot be both empty") {
		t.Fatal("expected conflict between empty and discovered genesis, got:", err)
	}

	for _, mode := range []string{conf.GenesisModeInline, conf.GenesisModeFile, conf.GenesisModeDirectory} {
		initConfig = conf.InitConfigDefault
		initConfig.GenesisMode = mode
		err = initConfig.Validate()
		if err == nil || !strings.Contains(err.Error(), "genesis-mode") {
			t.Fatalf("expected error for genesis-mode %q without its source, got: %v", mode, err)
		}
	}

	initConfig = conf.InitConfigDefault
	initConfig.GenesisMode = "bogus"
	err = initConfig.Validate()
	if err == nil || !strings.Contains(err.Error(), "invalid value of genesis-mode") {
		t.Fatal("expected invalid genesis-mode error, got:", err)
	}

	// mode values are case-insensitive
	initConfig = conf.InitConfigDefault
	initConfig.GenesisMode = "INLINE"
	initConfig.GenesisJson = gen
	Require(t, initConfig.Validate())
}

// TestInlineGenesisEndToEnd joins the two halves the other tests cover
// separately: a single config file with a nested genesis-json object goes
// through config.ParseNode and the result initializes a real database with
// the genesis block built from the inline document.
func TestInlineGenesisEndToEnd(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	devChainConfig := chaininfo.ArbitrumDevTestChainConfig()
	chainConfigSerialized, err := json.Marshal(devChainConfig)
	Require(t, err)
	fundedAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	nodeCfg := map[string]interface{}{
		"persistent":   map[string]interface{}{"chain": t.TempDir()},
		"chain":        map[string]interface{}{"id": devChainConfig.ChainID.Uint64()},
		"parent-chain": map[string]interface{}{"id": 1337},
		"node":         map[string]interface{}{"parent-chain-reader": map[string]interface{}{"enable": false}},
		"execution":    map[string]interface{}{"forwarding-target": "null"},
		"init": map[string]interface{}{
			"genesis-json": map[string]interface{}{
				"gasLimit":              "0x0",
				"difficulty":            "0x0",
				"alloc":                 map[string]interface{}{fundedAddress: map[string]interface{}{"balance": "0x3635c9adc5dea00000"}},
				"serializedChainConfig": string(chainConfigSerialized),
			},
		},
	}
	cfgBytes, err := json.Marshal(nodeCfg)
	Require(t, err)
	configFile := filepath.Join(t.TempDir(), "config.json")
	Require(t, os.WriteFile(configFile, cfgBytes, 0600))

	nodeConfig, _, err := config.ParseNode(ctx, []string{"--conf.file", configFile})
	Require(t, err)

	if nodeConfig.Init.GenesisJson == "" {
		t.Fatal("expected the nested genesis-json object to populate Init.GenesisJson")
	}
	if nodeConfig.Init.Empty {
		t.Fatal("expected inline genesis to disable the empty init default")
	}

	stackConfig := testhelpers.CreateStackConfigForTest(t.TempDir())
	stackConfig.DBEngine = rawdb.DBPebble
	stack, err := node.New(stackConfig)
	Require(t, err)
	defer stack.Close()

	nodeConfig.Execution.Caching.StateScheme = rawdb.PathScheme
	l1Client := ethclient.NewClient(stack.Attach())

	_, _, l2BlockChain, _, err := OpenInitializeExecutionDB(
		ctx,
		stack,
		nodeConfig,
		new(big.Int).SetUint64(nodeConfig.Chain.ID),
		gethexec.DefaultCacheConfigFor(&nodeConfig.Execution.Caching),
		nil,
		&nodeConfig.Persistent,
		l1Client,
		chaininfo.RollupAddresses{},
	)
	Require(t, err)

	genesisBlock := l2BlockChain.Genesis()
	if genesisBlock == nil {
		t.Fatal("expected genesis block to be built from the inline genesis")
	}
	statedb, err := l2BlockChain.State()
	Require(t, err)
	if statedb.GetBalance(common.HexToAddress(fundedAddress)).IsZero() {
		t.Fatal("expected the inline genesis alloc account to be funded in genesis state")
	}
}

func TestGetInitWithChainconfigInDB(t *testing.T) {
	t.Parallel()

	// Force getInitHelper to store chainConfig to DB (similar to TestGetInitSkipInitDataReader)
	ownerAddress := "0x3f1Eae7D46d88F08fc2F8ed27FCb2AB183EB2d0E"
	expectedChainConfig := chaininfo.ArbitrumRollupGoerliTestnetChainConfig()
	initDataReader, chainConfig, arbOsInit, executionDB, cleanup, err := getInitHelper(t, ownerAddress, expectedChainConfig.ChainID.Uint64(), false, "", "", "", true, true)
	Require(t, err)
	defer cleanup()

	if chainConfig == nil {
		t.Fatalf("Expected chainConfig to be non nil")
	}

	require.Equal(t, expectedChainConfig, chainConfig)

	if arbOsInit != nil {
		t.Fatalf("Expected nil arbOsInit but got  = %v", arbOsInit)
	}

	if initDataReader != nil {
		t.Fatalf("initDataReader expected to be nil")
	}

	// Call GetInit with a different chainID and make sure we still read chainConfig from DB
	nodeConfig := config.NodeConfigDefault
	nodeConfig.Execution.Caching.StateScheme = rawdb.PathScheme
	nodeConfig.Chain.ID = 4444
	nodeConfig.Node = *arbnode.ConfigDefaultL2Test()
	_, chainConfig, _, err = GetInit(&nodeConfig, executionDB)
	Require(t, err)

	// Make sure chainConfig that was read from DB still matches expected chainConfig
	require.Equal(t, expectedChainConfig, chainConfig)
}

func TestShouldValidateGenesisAssertion(t *testing.T) {
	genesisHeader := &types.Header{Number: big.NewInt(0)}
	genesisHash := genesisHeader.Hash()
	pastGenesisHeader := &types.Header{Number: big.NewInt(1)}
	mismatchedGenesisHeader := &types.Header{Number: big.NewInt(0), Extra: []byte("different")}

	for _, tc := range []struct {
		name       string
		header     *types.Header
		cfgEnabled bool
		want       bool
		wantErr    bool
	}{
		{"head at genesis with flag enabled", genesisHeader, true, true, false},
		{"head past genesis with flag enabled", pastGenesisHeader, true, false, false},
		{"head at genesis with flag disabled", genesisHeader, false, false, false},
		{"head past genesis with flag disabled", pastGenesisHeader, false, false, false},
		{"head number zero but hash mismatched", mismatchedGenesisHeader, true, false, false},
		{"nil header is fatal", nil, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &conf.InitConfig{ValidateGenesisAssertion: tc.cfgEnabled}
			got, err := ShouldValidateGenesisAssertion(tc.header, genesisHash, cfg)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestValidateGenesisAssertion(t *testing.T) {
	logHandler := testhelpers.InitTestLog(t, slog.LevelInfo)
	validatedPattern := regexp.QuoteMeta("Genesis assertion validated")

	genesisHash := common.HexToHash("0xaa")
	sendRoot := common.HexToHash("0xbb")
	assertionHash := common.HexToHash("0xcc")
	rollupAddrs := &chaininfo.RollupAddresses{
		Rollup: common.HexToAddress("0x042b2e6c5e99d4c521bd49beed5e99651d9b0cf4"),
		Bridge: common.HexToAddress("0x38f918d0e9f1b721edaa41302e399fa1b79333a9"),
	}

	for _, tc := range []struct {
		name          string
		kind          genesisAssertionKind
		hasAccounts   bool
		wantErrSub    string
		wantValidated bool
	}{
		{name: "null assertion without accounts is allowed", kind: genesisNull, hasAccounts: false, wantValidated: true},
		{name: "null assertion with accounts is rejected", kind: genesisNull, hasAccounts: true, wantErrSub: "accounts in the init data"},
		{name: "assertion matching the local genesis is allowed", kind: genesisMatchesLocal, hasAccounts: false, wantValidated: true},
		{name: "assertion matching the local genesis is allowed with accounts", kind: genesisMatchesLocal, hasAccounts: true, wantValidated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logHandler.Clear()
			// None of these kinds reach the parent chain, so a nil userLogic is
			// enough. genesisAnchored does, and the GenesisAssertionMigratedChain
			// scenarios in system_tests/v2/genesis cover it.
			err := validateGenesisAssertion(context.Background(), tc.kind, assertionHash, genesisHash, sendRoot, tc.hasAccounts, nil, rollupAddrs, big.NewInt(412346))
			if tc.wantErrSub == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErrSub)
			}
			require.Equal(t, tc.wantValidated, logHandler.WasLoggedAtLevel(validatedPattern, slog.LevelInfo))
		})
	}
}

func TestAssertionExistsShortCircuitsOnZeroHash(t *testing.T) {
	// getAssertionStorage reverts on the zero hash, so it must never be asked.
	// A nil userLogic proves we didn't.
	exists, err := assertionExists(context.Background(), nil, [32]byte{})
	require.NoError(t, err)
	require.False(t, exists)
}

func Require(t *testing.T, err error, text ...interface{}) {
	t.Helper()
	testhelpers.RequireImpl(t, err, text...)
}

func gracefulShutdown(t *testing.T, ctx context.Context, server *http.Server) {
	if err := server.Shutdown(ctx); err != nil {
		t.Logf("HTTP server shutdown error: %v", err)
	}
}

func TestDeleteDatabaseTrieJournal(t *testing.T) {
	kvdb, err := pebble.New(t.TempDir(), 16, 16, "", false, nil)
	require.NoError(t, err)
	db := rawdb.NewDatabase(kvdb)
	defer db.Close()

	require.NoError(t, DeleteDatabaseTrieJournal(db))

	rawdb.WriteTrieJournal(db, []byte{1, 2, 3})
	require.NoError(t, DeleteDatabaseTrieJournal(db))
	require.Empty(t, rawdb.ReadTrieJournal(db))
}
