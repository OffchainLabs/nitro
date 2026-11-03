// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package nitroinit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/cavaliergopher/grab/v3"
	"github.com/codeclysm/extract/v3"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/params"

	"github.com/offchainlabs/nitro/arbnode"
	"github.com/offchainlabs/nitro/arbos/arbosState"
	"github.com/offchainlabs/nitro/arbos/arbostypes"
	"github.com/offchainlabs/nitro/arbos/programs"
	"github.com/offchainlabs/nitro/arbutil"
	"github.com/offchainlabs/nitro/bold/protocol"
	"github.com/offchainlabs/nitro/cmd/chaininfo"
	"github.com/offchainlabs/nitro/cmd/conf"
	"github.com/offchainlabs/nitro/cmd/nitro/config"
	"github.com/offchainlabs/nitro/cmd/pruning"
	"github.com/offchainlabs/nitro/cmd/staterecovery"
	cmd_util "github.com/offchainlabs/nitro/cmd/util"
	"github.com/offchainlabs/nitro/execution/gethexec"
	"github.com/offchainlabs/nitro/solgen/go/v3_2_0/rollupgen"
	"github.com/offchainlabs/nitro/statetransfer"
	"github.com/offchainlabs/nitro/util"
	"github.com/offchainlabs/nitro/util/arbmath"
	"github.com/offchainlabs/nitro/util/dbutil"
	"github.com/offchainlabs/nitro/util/headerreader"
)

var errNotFound = errors.New("file not found")

// mirrors wasmer's MetadataHeader::CURRENT_VERSION (lib/types/src/serialize.rs)
const WasmerSerializeVersion = 17
const InitialWasmerSerializeVersion = 8

// Version of the WAVM module wire format used for activated Stylus programs under
// the activatedAsmWavm prefix in wasmdb. Bump together with the on-disk format in
// crates/prover/src/wavm_serialize.rs. Old or missing entries are purged on startup.
const WavmSerializeVersion uint32 = 1

// Seam over the Rust FFI so tests can inject a mismatched version.
var readRustWavmFormatVersion = programs.RustWavmFormatVersion

func initializeAndDownloadInit(ctx context.Context, initConfig *conf.InitConfig, stack *node.Node) (string, func(), error) {
	cleanUpTmp := func() {}
	if initConfig.DownloadPath == "" {
		tmpPath := filepath.Join(stack.InstanceDir(), "tmp")
		_, err := os.Stat(tmpPath)
		if err == nil {
			return "", cleanUpTmp, fmt.Errorf("tmp directory for downloading init file already exists")
		}
		if !os.IsNotExist(err) {
			return "", cleanUpTmp, fmt.Errorf("error checking if tmp directory for downloading init file already exists: %w", err)
		}
		if err := os.MkdirAll(tmpPath, os.ModePerm); err != nil {
			return "", cleanUpTmp, fmt.Errorf("failed to create tmp directory for downloading init file: %w", err)
		}
		initConfig.DownloadPath = tmpPath
		cleanUpTmp = func() {
			if err := os.RemoveAll(tmpPath); err != nil {
				log.Error("Failed to clean up tmp directory after downloading init file", "err", err)
			}
		}
	}
	initFile, err := downloadInit(ctx, initConfig)
	if err != nil {
		return "", cleanUpTmp, err
	}
	return initFile, cleanUpTmp, nil
}

func downloadInit(ctx context.Context, initConfig *conf.InitConfig) (string, error) {
	if initConfig.Url == "" {
		return "", nil
	}
	if strings.HasPrefix(initConfig.Url, "file:") {
		return initConfig.Url[5:], nil
	}
	log.Info("Downloading initial database", "url", initConfig.Url)
	if !initConfig.ValidateChecksum {
		file, err := downloadFile(ctx, initConfig, initConfig.Url, nil)
		if err != nil && errors.Is(err, errNotFound) {
			return downloadInitInParts(ctx, initConfig)
		}
		return file, err
	}
	checksum, err := fetchChecksum(ctx, initConfig.Url+".sha256")
	if err != nil {
		if errors.Is(err, errNotFound) {
			return downloadInitInParts(ctx, initConfig)
		}
		return "", fmt.Errorf("error fetching checksum: %w", err)
	}
	file, err := downloadFile(ctx, initConfig, initConfig.Url, checksum)
	if err != nil && errors.Is(err, errNotFound) {
		return "", fmt.Errorf("file not found but checksum exists")
	}
	return file, err
}

func downloadFile(ctx context.Context, initConfig *conf.InitConfig, url string, checksum []byte) (string, error) {
	grabclient := grab.NewClient()
	printTicker := time.NewTicker(time.Second)
	defer printTicker.Stop()
	attempt := 0
	for {
		attempt++
		req, err := grab.NewRequest(initConfig.DownloadPath, url)
		if err != nil {
			panic(err)
		}
		if checksum != nil {
			const deleteOnError = true
			req.SetChecksum(sha256.New(), checksum, deleteOnError)
		}
		resp := grabclient.Do(req.WithContext(ctx))
		firstPrintTime := time.Now().Add(time.Second * 2)
	updateLoop:
		for {
			select {
			case <-printTicker.C:
				if time.Now().After(firstPrintTime) {
					bps := resp.BytesPerSecond()
					if bps == 0 {
						bps = 1 // avoid division by zero
					}
					done := resp.BytesComplete()
					total := resp.Size()
					timeRemaining := time.Second * (time.Duration(total-done) / time.Duration(bps))
					timeRemaining = timeRemaining.Truncate(time.Millisecond * 10)
					fmt.Printf("\033[2K\r  transferred %v / %v bytes (%.2f%%) [%.2fMbps, %s remaining]",
						done,
						total,
						resp.Progress()*100,
						bps*8/1000000,
						timeRemaining.String())
				}
			case <-resp.Done:
				if err := resp.Err(); err != nil {
					if resp.HTTPResponse != nil && resp.HTTPResponse.StatusCode == http.StatusNotFound {
						return "", errNotFound
					}
					fmt.Printf("\n  attempt %d failed: %v\n", attempt, err)
					break updateLoop
				}
				fmt.Printf("\n")
				log.Info("Download done", "filename", resp.Filename, "duration", resp.Duration())
				fmt.Println()
				return resp.Filename, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(initConfig.DownloadPoll):
		}
	}
}

// httpGet performs a GET request to the specified URL
func httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %w", err)
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("error making GET request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	} else if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code: %v", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading response body: %w", err)
	}
	return body, nil
}

// fetchChecksum performs a GET request to the specified URL and returns the checksum
func fetchChecksum(ctx context.Context, url string) ([]byte, error) {
	body, err := httpGet(ctx, url)
	if err != nil {
		return nil, err
	}
	checksumStr := strings.TrimSpace(string(body))
	checksum, err := hex.DecodeString(checksumStr)
	if err != nil {
		return nil, fmt.Errorf("error decoding checksum: %w", err)
	}
	if len(checksum) != sha256.Size {
		return nil, fmt.Errorf("invalid checksum length")
	}
	return checksum, nil
}

func downloadInitInParts(ctx context.Context, initConfig *conf.InitConfig) (string, error) {
	log.Info("File not found; trying to download database in parts")
	fileInfo, err := os.Stat(initConfig.DownloadPath)
	if err != nil || !fileInfo.IsDir() {
		return "", fmt.Errorf("download path must be a directory: %v", initConfig.DownloadPath)
	}
	archiveUrl, err := url.Parse(initConfig.Url)
	if err != nil {
		return "", fmt.Errorf("failed to parse init url \"%s\": %w", initConfig.Url, err)
	}

	// Get parts from manifest file
	manifest, err := httpGet(ctx, archiveUrl.String()+".manifest.txt")
	if err != nil {
		return "", fmt.Errorf("failed to get manifest file: %w", err)
	}
	partNames := []string{}
	checksums := [][]byte{}
	lines := strings.Split(strings.TrimSpace(string(manifest)), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return "", fmt.Errorf("manifest file in wrong format")
		}
		checksum, err := hex.DecodeString(fields[0])
		if err != nil {
			return "", fmt.Errorf("failed decoding checksum in manifest file: %w", err)
		}
		checksums = append(checksums, checksum)
		partNames = append(partNames, fields[1])
	}

	partFiles := []string{}
	defer func() {
		// remove all temporary files.
		for _, part := range partFiles {
			err := os.Remove(part)
			if err != nil {
				log.Warn("Failed to remove temporary file", "file", part)
			}
		}
	}()

	// Download parts
	for i, partName := range partNames {
		log.Info("Downloading database part", "part", partName)
		partUrl := archiveUrl.JoinPath("..", partName).String()
		var checksum []byte
		if initConfig.ValidateChecksum {
			checksum = checksums[i]
		}
		partFile, err := downloadFile(ctx, initConfig, partUrl, checksum)
		if err != nil {
			return "", fmt.Errorf("error downloading part \"%s\": %w", partName, err)
		}
		partFiles = append(partFiles, partFile)
	}
	archivePath := path.Join(initConfig.DownloadPath, path.Base(archiveUrl.Path))
	return joinArchive(partFiles, archivePath)
}

// joinArchive joins the archive parts into a single file and return its path.
func joinArchive(parts []string, archivePath string) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("no database parts found")
	}
	archive, err := os.Create(archivePath)
	if err != nil {
		return "", fmt.Errorf("failed to create archive: %w", err)
	}
	defer archive.Close()
	for _, part := range parts {
		partFile, err := os.Open(part)
		if err != nil {
			return "", fmt.Errorf("failed to open part file %s: %w", part, err)
		}
		_, err = io.Copy(archive, partFile)
		if err != nil {
			partFile.Close()
			return "", fmt.Errorf("failed to copy part file %s: %w", part, err)
		}
		partFile.Close()
		log.Info("Joined database part into archive", "part", part)
	}
	log.Info("Successfully joined parts into archive", "archive", archivePath)
	return archivePath, nil
}

// setLatestSnapshotUrl sets the Url in initConfig to the latest one available on the mirror.
func setLatestSnapshotUrl(ctx context.Context, initConfig *conf.InitConfig, chain string, stateScheme string) error {
	if initConfig.Latest == "" {
		return nil
	}
	if initConfig.Url != "" {
		return fmt.Errorf("cannot set latest url if url is already set")
	}
	baseUrl, err := url.Parse(initConfig.LatestBase)
	if err != nil {
		return fmt.Errorf("failed to parse latest mirror \"%s\": %w", initConfig.LatestBase, err)
	}
	snapshotKind, err := latestSnapshotKind(initConfig.Latest, stateScheme)
	if err != nil {
		return err
	}
	latestFileUrl := baseUrl.JoinPath(chain, "latest-"+snapshotKind+".txt").String()
	latestFileUrl = strings.ToLower(latestFileUrl)
	latestFileBytes, err := httpGet(ctx, latestFileUrl)
	if err != nil {
		return fmt.Errorf("failed to get latest file at \"%s\": %w", latestFileUrl, err)
	}
	latestFile := strings.TrimSpace(string(latestFileBytes))
	containsScheme := regexp.MustCompile("https?://")
	if containsScheme.MatchString(latestFile) {
		initConfig.Url = latestFile
	} else {
		initConfig.Url = baseUrl.JoinPath(latestFile).String()
	}
	initConfig.Url = strings.ToLower(initConfig.Url)
	log.Info("Set latest snapshot url", "url", initConfig.Url)
	return nil
}

func latestSnapshotKind(snapshotKind string, stateScheme string) (string, error) {
	if stateScheme != rawdb.PathScheme {
		return snapshotKind, nil
	}
	switch snapshotKind {
	case conf.SnapshotKindArchive:
		return conf.SnapshotKindArchivePath, nil
	case conf.SnapshotKindPruned:
		return conf.SnapshotKindFullPath, nil
	case conf.SnapshotKindGenesis:
		return "", errors.New("genesis snapshots are not available for the path state scheme")
	default:
		return "", fmt.Errorf("snapshot kind %q is not supported for the path state scheme", snapshotKind)
	}
}

// validateConfiguredChainId errors when the chain config the database was
// opened or initialized with does not target the configured chain.id.
func validateConfiguredChainId(chainConfig *params.ChainConfig, chainId *big.Int) error {
	if chainConfig.ChainID == nil || !arbmath.BigEquals(chainConfig.ChainID, chainId) {
		return fmt.Errorf("database contains chain ID %v but configured chain ID is %v; if the database was just initialized from a mismatched init source (genesis document or snapshot), delete the data directory and initialize again", chainConfig.ChainID, chainId)
	}
	return nil
}

func ValidateBlockChain(blockChain *core.BlockChain, chainConfig *params.ChainConfig) error {
	statedb, err := blockChain.State()
	if err != nil {
		return err
	}
	currentArbosState, err := arbosState.OpenSystemArbosState(statedb, nil, true)
	if err != nil {
		return err
	}
	chainId, err := currentArbosState.ChainId()
	if err != nil {
		return err
	}
	if chainId.Cmp(chainConfig.ChainID) != 0 {
		return fmt.Errorf("attempted to launch node with chain ID %v on ArbOS state with chain ID %v", chainConfig.ChainID, chainId)
	}
	oldSerializedConfig, err := currentArbosState.ChainConfig()
	if err != nil {
		return fmt.Errorf("failed to get old chain config from ArbOS state: %w", err)
	}
	if len(oldSerializedConfig) != 0 {
		var oldConfig params.ChainConfig
		err = json.Unmarshal(oldSerializedConfig, &oldConfig)
		if err != nil {
			return fmt.Errorf("failed to deserialize old chain config: %w", err)
		}
		currentBlock := blockChain.CurrentBlock()
		if currentBlock == nil {
			return errors.New("failed to get current block")
		}
		if err := oldConfig.CheckCompatible(chainConfig, currentBlock.Number.Uint64(), currentBlock.Time); err != nil {
			return fmt.Errorf("invalid chain config, not compatible with previous: %w", err)
		}
	}
	// Make sure we don't allow accidentally downgrading ArbOS
	if chainConfig.DebugMode() {
		if currentArbosState.ArbOSVersion() > params.MaxDebugArbosVersionSupported {
			return fmt.Errorf("attempted to launch node in debug mode with ArbOS version %v on ArbOS state with version %v", params.MaxDebugArbosVersionSupported, currentArbosState.ArbOSVersion())
		}
	} else {
		if currentArbosState.ArbOSVersion() > params.MaxArbosVersionSupported {
			return fmt.Errorf("attempted to launch node with ArbOS version %v on ArbOS state with version %v", params.MaxArbosVersionSupported, currentArbosState.ArbOSVersion())
		}

	}

	return nil
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

func checkEmptyDatabaseDir(dir string, force bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("failed to open database dir %s: %w", dir, err)
	}
	unexpectedFiles := []string{}
	allowedFiles := map[string]bool{
		"LOCK": true, "classic-msg": true, "l2chaindata": true, "wasm": true,
	}
	for _, entry := range entries {
		if !allowedFiles[entry.Name()] {
			unexpectedFiles = append(unexpectedFiles, entry.Name())
		}
	}
	if len(unexpectedFiles) > 0 {
		if force {
			return fmt.Errorf("trying to overwrite old database directory '%s' (delete the database directory and try again)", dir)
		}
		const maxListed = 10
		listed := strings.Join(unexpectedFiles[:min(len(unexpectedFiles), maxListed)], ", ")
		if len(unexpectedFiles) > maxListed {
			listed += ", ..."
		}
		return fmt.Errorf("found %d unexpected files in database directory %s, including: %s", len(unexpectedFiles), dir, listed)
	}
	return nil
}

// A transient I/O failure must not be misread as "no entries" by a caller about to
// initialize a fresh chain over the database.
func databaseIsEmpty(db ethdb.Database) (bool, error) {
	it := db.NewIterator(nil, nil)
	defer it.Release()
	hasNext := it.Next()
	if err := it.Error(); err != nil {
		return false, err
	}
	return !hasNext, nil
}

// wavmPrefixHasEntries reports whether any WAVM-prefixed key exists.
func wavmPrefixHasEntries(db ethdb.Database) (bool, error) {
	for _, prefix := range rawdb.WavmPrefixes() {
		it := db.NewIterator(prefix, nil)
		hasNext := it.Next()
		err := it.Error()
		it.Release()
		// A transient I/O failure during the probe must not be misread as "no entries",
		// which would skip the purge and leave stale entries in place for the decoder
		if err != nil {
			return false, fmt.Errorf("probe prefix %x: %w", prefix, err)
		}
		if hasNext {
			return true, nil
		}
	}
	return false, nil
}

func isWasmDB(path string) bool {
	path = strings.ToLower(path) // lowers the path to handle case-insensitive file systems
	path = filepath.Clean(path)
	parts := strings.Split(path, string(filepath.Separator))
	if len(parts) >= 1 && parts[0] == "wasm" {
		return true
	}
	if len(parts) >= 2 && parts[0] == "" && parts[1] == "wasm" { // Cover "/wasm" case
		return true
	}
	return false
}

func extractSnapshot(archive string, location string, importWasm bool) error {
	reader, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("couldn't open init '%v' archive: %w", archive, err)
	}
	defer reader.Close()
	stat, err := reader.Stat()
	if err != nil {
		return err
	}
	log.Info("extracting downloaded init archive", "size", fmt.Sprintf("%dMB", stat.Size()/1024/1024))
	var rename extract.Renamer
	if !importWasm {
		rename = func(path string) string {
			if isWasmDB(path) {
				return "" // do not extract wasm files
			}
			return path
		}
	}
	err = extract.Archive(context.Background(), reader, location, rename)
	if err != nil {
		return fmt.Errorf("couldn't extract init archive '%v' err: %w", archive, err)
	}
	return nil
}

func deleteWasmEntries(db ethdb.Database, prefixes [][]byte, checkKeyLength bool, expectedKeyLength int) error {
	batch := db.NewBatch()
	notMatchingLengthKeyLogged := false
	for _, prefix := range prefixes {
		if err := func() error {
			it := db.NewIterator(prefix, nil)
			// Closure-bound: the loop reassigns it after each batch flush;
			// a method-value defer would leak the post-flush iterator.
			defer func() { it.Release() }()
			for it.Next() {
				key := it.Key()
				if checkKeyLength && len(key) != expectedKeyLength {
					if !notMatchingLengthKeyLogged {
						log.Warn("Found key with deprecated prefix but not matching length, skipping removal. (this warning is logged only once)", "key", key)
						notMatchingLengthKeyLogged = true
					}
					continue
				}
				if err := batch.Delete(key); err != nil {
					return fmt.Errorf("failed to remove key %v : %w", key, err)
				}

				// Recreate the iterator after every batch commit in order
				// to allow the underlying compactor to delete the entries.
				if batch.ValueSize() >= ethdb.IdealBatchSize {
					if err := batch.Write(); err != nil {
						return fmt.Errorf("failed to write batch: %w", err)
					}
					batch.Reset()
					// Without this, a transient storage error on the first batch
					// would be silently dropped when the iterator is recreated,
					// leaving the purge half-complete but the version key written.
					if err := it.Error(); err != nil {
						return fmt.Errorf("iterator error while purging prefix %v: %w", prefix, err)
					}
					it.Release()
					it = db.NewIterator(prefix, key)
				}
			}
			// Surface iterator I/O errors so a mid-traversal failure does not
			// leave the DB in a half-purged state with the version key written.
			if err := it.Error(); err != nil {
				return fmt.Errorf("iterator error while purging prefix %v: %w", prefix, err)
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	if batch.ValueSize() > 0 {
		if err := batch.Write(); err != nil {
			return fmt.Errorf("failed to write batch: %w", err)
		}
		batch.Reset()
	}
	return nil
}

func validateOrUpgradeWasmerSerializeVersion(db ethdb.Database) error {
	empty, err := databaseIsEmpty(db)
	if err != nil {
		return fmt.Errorf("failed to check whether wasm database is empty: %w", err)
	}
	if !empty {
		versionInDB, err := rawdb.ReadWasmerSerializeVersion(db)
		if err != nil {
			if rawdb.IsDbErrNotFound(err) {
				versionInDB = InitialWasmerSerializeVersion
			} else {
				return fmt.Errorf("failed to retrieve wasmer serialize version: %w", err)
			}
		}
		if versionInDB != WasmerSerializeVersion {
			log.Warn("Detected wasmer serialize version mismatch - removing old wasm entries", "detected", versionInDB, "expected", WasmerSerializeVersion)
			prefixes := rawdb.WasmPrefixesExceptWavm()
			if err := deleteWasmEntries(db, prefixes, false, 0); err != nil {
				return fmt.Errorf("failed to purge wasm entries: %w", err)
			}
			log.Info("Wasm entries successfully removed.")
			err = rawdb.WriteWasmerSerializeVersion(db, WasmerSerializeVersion)
			if err != nil {
				return fmt.Errorf("failed to write wasmer serialize version: %w", err)
			}
		}
	}
	return nil
}

// reconcileWavmSerializeVersion makes the wasmdb's cached WAVM modules agree
// with the current on-disk format version. It does not migrate data in place:
//   - no wavm entries:       stamp the version key, no purge.
//   - version key matches:   no-op.
//   - key missing/mismatched (entries present): purge them, reset the rebuild
//     marker, then stamp the current version.
//
// A missing key alongside existing entries means legacy bincode bytes, so it
// counts as incompatible. Probing only wavm prefixes avoids a misleading purge
// on nodes that carry only wasmer entries.
//
// purged is true when entries were deleted. A caller that stamps
// RebuildingPositionKey=RebuildingDone after open MUST gate on it, or the
// rebuild that recovers the purged entries is short-circuited on the same boot.
func reconcileWavmSerializeVersion(db ethdb.Database) (purged bool, err error) {
	// Fail fast on a Go/Rust build mismatch before touching the wasmdb: Go would
	// purge on its own version while Rust rejects every new entry at LinkModule.
	if rustVersion := readRustWavmFormatVersion(); rustVersion != WavmSerializeVersion {
		return false, fmt.Errorf(
			"WavmSerializeVersion mismatch between Go (%d) and Rust (%d); "+
				"this is a build inconsistency. Rebuild both sides from the same revision",
			WavmSerializeVersion, rustVersion,
		)
	}
	hasEntries, err := wavmPrefixHasEntries(db)
	if err != nil {
		return false, fmt.Errorf("failed to probe wavm prefixes: %w", err)
	}
	if !hasEntries {
		// Stamp the version so a later non-empty boot doesn't read the absence
		// as legacy bincode and purge valid entries.
		if err := rawdb.WriteWavmSerializeVersion(db, WavmSerializeVersion); err != nil {
			return false, fmt.Errorf("failed to write wavm serialize version on wasmdb with no wavm entries: %w", err)
		}
		return false, nil
	}
	versionInDB, err := rawdb.ReadWavmSerializeVersion(db)
	missing := false
	if err != nil {
		if rawdb.IsDbErrNotFound(err) {
			missing = true
		} else {
			return false, fmt.Errorf("failed to retrieve wavm serialize version: %w", err)
		}
	}
	if !missing && versionInDB == WavmSerializeVersion {
		return false, nil
	}
	if missing {
		log.Warn("No WavmSerializeVersion key found, removing old WAVM stylus module entries", "expected", WavmSerializeVersion)
	} else {
		log.Warn("Detected wavm serialize version mismatch, removing old WAVM stylus module entries", "found", versionInDB, "expected", WavmSerializeVersion)
	}
	prefixes := rawdb.WavmPrefixes()
	if err := deleteWasmEntries(db, prefixes, false, 0); err != nil {
		return false, fmt.Errorf("failed to purge wavm entries: %w", err)
	}
	log.Info("WAVM stylus module entries successfully removed.")
	// Reset the rebuild marker so rebuildLocalWasm doesn't see a prior
	// "done" and skip recovery of the entries we just purged.
	if err := db.Delete(gethexec.RebuildingPositionKey); err != nil {
		return false, fmt.Errorf("failed to reset rebuilding position after wavm purge: %w", err)
	}
	if err := rawdb.WriteWavmSerializeVersion(db, WavmSerializeVersion); err != nil {
		return false, fmt.Errorf("failed to write wavm serialize version: %w", err)
	}
	return true, nil
}

// if db is not empty, validates if wasm database schema version matches current version
// otherwise persists current version
func validateOrUpgradeWasmStoreSchemaVersion(db ethdb.Database) error {
	empty, err := databaseIsEmpty(db)
	if err != nil {
		return fmt.Errorf("failed to check whether wasm database is empty: %w", err)
	}
	if !empty {
		version, err := rawdb.ReadWasmSchemaVersion(db)
		if err != nil {
			if rawdb.IsDbErrNotFound(err) {
				version = []byte{0}
			} else {
				return fmt.Errorf("failed to retrieve wasm schema version: %w", err)
			}
		}
		if len(version) != 1 || version[0] > rawdb.WasmSchemaVersion {
			return fmt.Errorf("unsupported wasm database schema version, current version: %v, read from wasm database: %v", rawdb.WasmSchemaVersion, version)
		}
		// special step for upgrading from version 0 - remove all entries added in version 0
		if version[0] == 0 {
			log.Warn("Detected wasm store schema version 0 - removing all old wasm store entries")
			prefixes, keyLength := rawdb.DeprecatedPrefixesV0()
			if err := deleteWasmEntries(db, prefixes, true, keyLength); err != nil {
				return fmt.Errorf("failed to purge wasm store version 0 entries: %w", err)
			}
			log.Info("Wasm store schema version 0 entries successfully removed.")
		}
	}
	rawdb.WriteWasmSchemaVersion(db)
	return nil
}

func rebuildLocalWasm(ctx context.Context, config *gethexec.Config, l2BlockChain *core.BlockChain, executionDB, wasmDB ethdb.Database, rebuildMode string) error {
	var err error
	latestBlock := l2BlockChain.CurrentBlock()
	if latestBlock == nil || latestBlock.Number.Uint64() <= l2BlockChain.Config().ArbitrumChainParams.GenesisBlockNum ||
		types.DeserializeHeaderExtraInformation(latestBlock).ArbOSFormatVersion < params.ArbosVersion_Stylus {
		// If there is only genesis block or no blocks in the blockchain, set Rebuilding of wasm store to Done
		// If Stylus upgrade hasn't yet happened, skipping rebuilding of wasm store
		log.Info("Setting rebuilding of wasm store to done")
		if err = gethexec.WriteToKeyValueStore(wasmDB, gethexec.RebuildingPositionKey, gethexec.RebuildingDone); err != nil {
			return fmt.Errorf("unable to set rebuilding status of wasm store to done: %w", err)
		}
	} else if rebuildMode != "false" {
		var position common.Hash
		if rebuildMode == "force" {
			log.Info("Commencing force rebuilding of wasm store by setting codehash position in rebuilding to beginning")
			if err := gethexec.WriteToKeyValueStore(wasmDB, gethexec.RebuildingPositionKey, common.Hash{}); err != nil {
				return fmt.Errorf("unable to initialize codehash position in rebuilding of wasm store to beginning: %w", err)
			}
		} else {
			position, err = gethexec.ReadFromKeyValueStore[common.Hash](wasmDB, gethexec.RebuildingPositionKey)
			if err != nil {
				log.Info("Unable to get codehash position in rebuilding of wasm store, its possible it isn't initialized yet, so initializing it and starting rebuilding", "err", err)
				if err := gethexec.WriteToKeyValueStore(wasmDB, gethexec.RebuildingPositionKey, common.Hash{}); err != nil {
					return fmt.Errorf("unable to initialize codehash position in rebuilding of wasm store to beginning: %w", err)
				}
			}
		}
		if position != gethexec.RebuildingDone {
			startBlockHash, err := gethexec.ReadFromKeyValueStore[common.Hash](wasmDB, gethexec.RebuildingStartBlockHashKey)
			if err != nil {
				log.Info("Unable to get start block hash in rebuilding of wasm store, its possible it isn't initialized yet, so initializing it to latest block hash", "err", err)
				if err := gethexec.WriteToKeyValueStore(wasmDB, gethexec.RebuildingStartBlockHashKey, latestBlock.Hash()); err != nil {
					return fmt.Errorf("unable to initialize start block hash in rebuilding of wasm store to latest block hash: %w", err)
				}
				startBlockHash = latestBlock.Hash()
			}
			log.Info("Starting or continuing rebuilding of wasm store", "codeHash", position, "startBlockHash", startBlockHash)
			if err := gethexec.RebuildWasmStore(ctx, wasmDB, executionDB, config.RPC.MaxRecreateStateDepth, &config.StylusTarget, l2BlockChain, position, startBlockHash); err != nil {
				return fmt.Errorf("error rebuilding of wasm store: %w", err)
			}
		}
	}
	return nil
}

// Opens the execution DB, falling back to download+genesis initialization when no existing
// DB is found. The returned bool reports whether the DB was freshly created on this call.
func OpenInitializeExecutionDB(ctx context.Context, stack *node.Node, config *config.NodeConfig, chainId *big.Int, cacheConfig *core.BlockChainConfig, tracer *tracing.Hooks, persistentConfig *conf.PersistentConfig, l1Client *ethclient.Client, rollupAddrs chaininfo.RollupAddresses) (ethdb.Database, statetransfer.InitDataReader, *core.BlockChain, bool, error) {
	executionDB, wasmDB, l2BlockChain, chainConfig, err := OpenExistingExecutionDB(stack, config, cacheConfig, tracer, persistentConfig)
	if err != nil {
		return nil, nil, nil, false, err
	}

	var initDataReader statetransfer.InitDataReader
	dbFreshlyCreated := executionDB == nil

	if dbFreshlyCreated {
		downloaded, err := checkAndDownloadDB(ctx, stack, config)
		if err != nil {
			return nil, nil, nil, false, err
		}
		if downloaded {
			dbFreshlyCreated = false
			// The snapshot may use a scheme the pre-download probe could not see.
			resolved, err := ResolvePersistentConfig(stack, config)
			if err != nil {
				return nil, nil, nil, false, err
			}
			*persistentConfig = *resolved
		}

		executionDB, wasmDB, err = openDownloadedExecutionDB(stack, config, cacheConfig, persistentConfig)
		if err != nil {
			return nil, nil, nil, false, err
		}

		var genesisArbOSInit *params.ArbOSInit

		initDataReader, chainConfig, genesisArbOSInit, err = GetInit(config, executionDB)
		if err != nil {
			return executionDB, nil, nil, false, err
		}

		parsedInitMessage, err := GetConsensusParsedInitMsg(ctx, config.Node.ParentChainReader.Enable, chainId, l1Client, &rollupAddrs, chainConfig)
		if err != nil {
			return executionDB, nil, nil, false, err
		}

		l2BlockChain, err = getNewBlockchain(parsedInitMessage, config, initDataReader, chainConfig, genesisArbOSInit, executionDB, cacheConfig, tracer)
		if err != nil {
			return executionDB, nil, nil, false, err
		}
	}

	if err := validateConfiguredChainId(chainConfig, chainId); err != nil {
		return executionDB, nil, l2BlockChain, false, err
	}

	err = pruneExecutionDB(ctx, executionDB, stack, config, cacheConfig, persistentConfig, l1Client, rollupAddrs)
	if err != nil {
		return executionDB, nil, l2BlockChain, false, fmt.Errorf("error pruning: %w", err)
	}

	err = ValidateBlockChain(l2BlockChain, chainConfig)
	if err != nil {
		return executionDB, nil, l2BlockChain, false, err
	}

	err = recreateMissingStates(ctx, config, executionDB, l2BlockChain, cacheConfig)
	if err != nil {
		return executionDB, nil, l2BlockChain, false, fmt.Errorf("failed to recreate missing states: %w", err)
	}

	err = rebuildLocalWasm(ctx, &config.Execution, l2BlockChain, executionDB, wasmDB, config.Init.RebuildLocalWasm)

	return executionDB, initDataReader, l2BlockChain, dbFreshlyCreated, err
}

var trieJournalKey = []byte("TrieJournal")

// Must run after the blockchain is opened, which loads the journal from the
// database when the journal file does not exist yet.
func DeleteDatabaseTrieJournal(executionDB ethdb.Database) error {
	has, err := executionDB.Has(trieJournalKey)
	if err != nil || !has {
		return err
	}
	if err := executionDB.Delete(trieJournalKey); err != nil {
		return err
	}
	log.Info("Deleted trie journal from database")
	return executionDB.Compact(trieJournalKey, append(bytes.Clone(trieJournalKey), 0))
}

func recreateMissingStates(ctx context.Context, config *config.NodeConfig, executionDB ethdb.Database, l2BlockChain *core.BlockChain, cacheConfig *core.BlockChainConfig) error {
	if config.Init.RecreateMissingStateFrom > 0 {
		err := staterecovery.RecreateMissingStates(ctx, executionDB, l2BlockChain, cacheConfig, config.Init.RecreateMissingStateFrom)
		if err != nil {
			return fmt.Errorf("failed to recreate missing states: %w", err)
		}
	}
	return nil
}

func pruneExecutionDB(ctx context.Context, executionDB ethdb.Database, stack *node.Node, config *config.NodeConfig, cacheConfig *core.BlockChainConfig, persistentConfig *conf.PersistentConfig, l1Client *ethclient.Client, rollupAddrs chaininfo.RollupAddresses) error {
	err := executionDB.SyncAncient()
	if err != nil {
		return err
	}

	return pruning.PruneExecutionDB(ctx, executionDB, stack, &config.Init, cacheConfig, persistentConfig, l1Client, rollupAddrs, config.Node.ValidatorRequired())
}

func GetInit(config *config.NodeConfig, executionDB ethdb.Database) (statetransfer.InitDataReader, *params.ChainConfig, *params.ArbOSInit, error) {
	var (
		initDataReader   statetransfer.InitDataReader
		chainConfig      *params.ChainConfig
		genesisArbOSInit *params.ArbOSInit
		err              error
	)

	if config.Init.ImportFile != "" {
		initDataReader, err = statetransfer.NewJsonInitDataReader(config.Init.ImportFile)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("error reading import file: %w", err)
		}
	}
	if config.Init.Empty {
		if initDataReader != nil {
			return nil, nil, nil, errors.New("multiple init methods supplied")
		}
		initData := statetransfer.ArbosInitializationInfo{
			NextBlockNumber: 0,
		}
		initDataReader = statetransfer.NewMemoryInitDataReader(&initData)
	}
	if config.Init.DevInit {
		if initDataReader != nil {
			return nil, nil, nil, errors.New("multiple init methods supplied")
		}
		initData := statetransfer.ArbosInitializationInfo{
			NextBlockNumber: config.Init.DevInitBlockNum,
			Accounts: []statetransfer.AccountInitializationInfo{
				{
					Addr:       common.HexToAddress(config.Init.DevInitAddress),
					EthBalance: new(big.Int).Mul(big.NewInt(params.Ether), big.NewInt(1000)),
					Nonce:      0,
				},
			},
			ChainOwner: common.HexToAddress(config.Init.DevInitAddress),
		}
		initDataReader = statetransfer.NewMemoryInitDataReader(&initData)
	}

	gen, err := resolveGenesisDocument(&config.Init, config.Chain.ID, initDataReader != nil)
	if err != nil {
		return nil, nil, nil, err
	}

	if gen != nil {
		if initDataReader != nil {
			return nil, nil, nil, errors.New("multiple init methods supplied")
		}
		initDataReader, chainConfig, genesisArbOSInit, err = initDataFromGenesis(gen)
		if err != nil {
			return nil, nil, nil, err
		}
	} else {
		if initDataReader == nil {
			chainConfig = gethexec.TryReadStoredChainConfig(executionDB)
			if chainConfig == nil {
				return nil, nil, nil, errors.New("no --init.* mode supplied and chain data not in expected directory. " +
					"Available modes: --init.latest pruned (recommended for new full nodes), --init.latest archive, --init.url <snapshot-url>. " +
					"See https://docs.arbitrum.io/run-arbitrum-node/nitro/nitro-database-snapshots for more details")
			}
		} else {
			genesisBlockNr, err := initDataReader.GetNextBlockNumber()
			if err != nil {
				return nil, nil, nil, err
			}
			chainConfig, err = chaininfo.GetChainConfig(new(big.Int).SetUint64(config.Chain.ID), config.Chain.Name, genesisBlockNr, config.Chain.InfoFiles, config.Chain.InfoJson)
			if err != nil {
				return nil, nil, nil, err
			}
		}
	}

	if initDataReader != nil && config.Init.DevInit && config.Init.DevMaxCodeSize != 0 {
		chainConfig.ArbitrumChainParams.MaxCodeSize = config.Init.DevMaxCodeSize
	}

	return initDataReader, chainConfig, genesisArbOSInit, nil
}

// resolveGenesisDocument picks the genesis document to init from, honoring
// init.genesis-mode. With the default (empty) mode the first configured
// source wins, in the order: genesis-json (inline), genesis-json-file,
// genesis-json-file-directory. Returns nil when no document is configured.
func resolveGenesisDocument(initConfig *conf.InitConfig, chainId uint64, otherInitMethodSupplied bool) (*core.Genesis, error) {
	parseGenesis := func(genesisJson []byte) (*core.Genesis, error) {
		var gen core.Genesis
		if err := json.Unmarshal(genesisJson, &gen); err != nil {
			return nil, err
		}
		return &gen, nil
	}
	readGenesisFile := func(genesisJsonFile string) (*core.Genesis, error) {
		genesisJson, err := os.ReadFile(genesisJsonFile)
		if err != nil {
			return nil, err
		}
		return parseGenesis(genesisJson)
	}
	switch initConfig.GenesisMode {
	case conf.GenesisModeInline:
		return parseGenesis([]byte(initConfig.GenesisJson))
	case conf.GenesisModeFile:
		return readGenesisFile(initConfig.GenesisJsonFile)
	case conf.GenesisModeDirectory:
		// normally already resolved at config parse time; the lookup below
		// serves callers that build the config directly
		genesisJsonFile := initConfig.ResolvedGenesisJsonFile()
		if genesisJsonFile == "" {
			var err error
			genesisJsonFile, err = GetGenesisFileNameFromDirectory(initConfig.GenesisJsonFileDirectory, chainId)
			if err != nil {
				return nil, err
			}
		}
		return readGenesisFile(genesisJsonFile)
	}
	if initConfig.GenesisJson != "" {
		if initConfig.GenesisJsonFile != "" {
			log.Warn("both init.genesis-json and init.genesis-json-file are configured, using init.genesis-json; set init.genesis-mode to choose explicitly", "ignoredFile", initConfig.GenesisJsonFile)
		}
		return parseGenesis([]byte(initConfig.GenesisJson))
	}
	if initConfig.GenesisJsonFile != "" {
		return readGenesisFile(initConfig.GenesisJsonFile)
	}
	if resolvedGenesisJsonFile := initConfig.ResolvedGenesisJsonFile(); resolvedGenesisJsonFile != "" {
		return readGenesisFile(resolvedGenesisJsonFile)
	}
	if otherInitMethodSupplied && initConfig.GenesisJsonFileDirectory != "" {
		// lookup kept so that a directory match while another init method is
		// supplied is reported as "multiple init methods supplied"
		genesisJsonFile, err := GetGenesisFileNameFromDirectory(initConfig.GenesisJsonFileDirectory, chainId)
		if err != nil {
			log.Error("error getting genesis json file from directory", "err", err)
			return nil, nil
		}
		return readGenesisFile(genesisJsonFile)
	}
	return nil, nil
}

// initDataFromGenesis converts a genesis document into init data and the
// chain config it carries.
func initDataFromGenesis(gen *core.Genesis) (statetransfer.InitDataReader, *params.ChainConfig, *params.ArbOSInit, error) {
	chainConfig, _, err := cmd_util.ReadChainConfig(gen)
	if err != nil {
		return nil, nil, nil, err
	}
	var accounts []statetransfer.AccountInitializationInfo
	for address, account := range gen.Alloc {
		accounts = append(accounts, statetransfer.AccountInitializationInfo{
			Addr:       address,
			EthBalance: account.Balance,
			Nonce:      account.Nonce,
			ContractInfo: &statetransfer.AccountInitContractInfo{
				Code:            account.Code,
				ContractStorage: account.Storage,
			},
		})
	}
	initDataReader := statetransfer.NewMemoryInitDataReader(&statetransfer.ArbosInitializationInfo{
		Accounts: accounts,
	})
	return initDataReader, chainConfig, gen.ArbOSInit, nil
}

func GetGenesisFileNameFromDirectory(genesisFileDirectory string, chainId uint64) (string, error) {
	files, err := os.ReadDir(genesisFileDirectory)
	if err != nil {
		return "", fmt.Errorf("error reading genesis json file directory %s: %w", genesisFileDirectory, err)
	}
	requiredFileName := fmt.Sprintf("%d.json", chainId)
	for _, file := range files {
		if file.IsDir() {
			continue
		}
		if file.Name() != requiredFileName {
			continue
		}

		fullPath := path.Join(genesisFileDirectory, file.Name())
		genesisJson, err := os.ReadFile(fullPath)
		if err != nil {
			log.Error("error reading genesis json file", "file", fullPath, "err", err)
			continue
		}
		var gen core.Genesis
		if err := json.Unmarshal(genesisJson, &gen); err != nil {
			log.Error("error unmarshaling genesis json file", "file", fullPath, "err", err)
			continue
		}

		chainConfig, _, err := cmd_util.ReadChainConfig(&gen)
		if err != nil {
			log.Error("error reading chain config from genesis json file", "file", fullPath, "err", err)
			continue
		}
		if chainConfig == nil || chainConfig.ChainID == nil || chainConfig.ChainID.Uint64() != chainId {
			log.Error("genesis json file chain id does not match configured chain id", "file", fullPath, "genesisChainId", chainConfig.ChainID, "configuredChainId", chainId)
			continue
		}
		log.Info("found genesis json file for chain id from genesis json file directory", "file", fullPath, "chainId", chainId)
		return fullPath, nil
	}
	return "", fmt.Errorf("no genesis json file found for chain id %d in directory %s", chainId, genesisFileDirectory)
}

func getNewBlockchain(parsedInitMessage *arbostypes.ParsedInitMessage, config *config.NodeConfig, initDataReader statetransfer.InitDataReader, chainConfig *params.ChainConfig, genesisArbOSInit *params.ArbOSInit, executionDB ethdb.Database, cacheConfig *core.BlockChainConfig, tracer *tracing.Hooks) (*core.BlockChain, error) {
	var l2BlockChain *core.BlockChain
	txIndexWg := sync.WaitGroup{}

	if initDataReader == nil {
		var err error
		l2BlockChain, err = gethexec.GetBlockChain(executionDB, cacheConfig, chainConfig, tracer, &config.Execution.TxIndexer)
		if err != nil {
			return nil, err
		}
		genesisBlockNr := chainConfig.ArbitrumChainParams.GenesisBlockNum
		genesisBlock := l2BlockChain.GetBlockByNumber(genesisBlockNr)
		if genesisBlock != nil {
			log.Info("loaded genesis block from database", "number", genesisBlockNr, "hash", genesisBlock.Hash())
		} else {
			// The node will probably die later, but might as well not kill it here?
			log.Error("database missing genesis block", "number", genesisBlockNr)
		}
		testUpdateTxIndex(executionDB, chainConfig, &txIndexWg)
	} else {
		genesisBlockNr, err := initDataReader.GetNextBlockNumber()
		if err != nil {
			return nil, err
		}
		testUpdateTxIndex(executionDB, chainConfig, &txIndexWg)
		ancients, err := executionDB.Ancients()
		if err != nil {
			return nil, err
		}
		if ancients < genesisBlockNr {
			return nil, fmt.Errorf("%v pre-init blocks required, but only %v found", genesisBlockNr, ancients)
		}
		if ancients > genesisBlockNr {
			storedGenHash := rawdb.ReadCanonicalHash(executionDB, genesisBlockNr)
			storedGenBlock := rawdb.ReadBlock(executionDB, storedGenHash, genesisBlockNr)
			if storedGenBlock.Header().Root == (common.Hash{}) {
				return nil, fmt.Errorf("attempting to init genesis block %x, but this block is in database with no state root", genesisBlockNr)
			}
			log.Warn("Re-creating genesis though it seems to exist in database", "blockNr", genesisBlockNr)
		}
		log.Info("Initializing", "ancients", ancients, "genesisBlockNr", genesisBlockNr)
		if config.Init.ThenQuit {
			cacheConfig.SnapshotWait = true
		}

		emptyBlockChain := rawdb.ReadHeadHeader(executionDB) == nil
		if !emptyBlockChain && (cacheConfig.StateScheme == rawdb.PathScheme) && config.Init.Force {
			return nil, errors.New("it is not possible to force init with non-empty blockchain when using path scheme")
		}
		l2BlockChain, err = gethexec.WriteOrTestBlockChain(executionDB, cacheConfig, initDataReader, chainConfig, genesisArbOSInit, tracer, parsedInitMessage, &config.Execution.TxIndexer, config.Init.AccountsPerSync)
		if err != nil {
			return nil, err
		}
	}

	txIndexWg.Wait()

	return l2BlockChain, nil
}

func checkAndDownloadDB(ctx context.Context, stack *node.Node, config *config.NodeConfig) (bool, error) {
	if err := checkDBDir(stack, config); err != nil {
		return false, err
	}

	return downloadDB(ctx, stack, config)
}

func checkDBDir(stack *node.Node, config *config.NodeConfig) error {
	if err := checkEmptyDatabaseDir(stack.InstanceDir(), config.Init.Force); err != nil {
		return err
	}

	const errorFmt = "database was not found in %s, but it was found in %s (have you placed the database in the wrong directory?)"
	parentDir := filepath.Dir(stack.InstanceDir())
	if dirExists(path.Join(parentDir, "l2chaindata")) {
		return fmt.Errorf(errorFmt, stack.InstanceDir(), parentDir)
	}
	grandParentDir := filepath.Dir(parentDir)
	if dirExists(path.Join(grandParentDir, "l2chaindata")) {
		return fmt.Errorf(errorFmt, stack.InstanceDir(), grandParentDir)
	}

	return nil
}

func downloadDB(ctx context.Context, stack *node.Node, config *config.NodeConfig) (bool, error) {
	if err := setLatestSnapshotUrl(ctx, &config.Init, config.Chain.Name, config.Execution.Caching.StateScheme); err != nil {
		return false, err
	}

	initFile, cleanUpTmp, err := initializeAndDownloadInit(ctx, &config.Init, stack)
	defer cleanUpTmp()
	if err != nil {
		return false, err
	}

	if initFile == "" {
		return false, nil
	}
	if err := extractSnapshot(initFile, stack.InstanceDir(), config.Init.ImportWasm); err != nil {
		return false, err
	}
	return true, nil
}

func openDownloadedExecutionDB(stack *node.Node, config *config.NodeConfig, cacheConfig *core.BlockChainConfig, persistentConfig *conf.PersistentConfig) (ethdb.Database, ethdb.Database, error) {
	opened, err := openExecutionDB(stack, config, cacheConfig, persistentConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to open executionDB: %w", err)
	}

	if opened.wavmPurged {
		// Leave RebuildingPositionKey unset so rebuildLocalWasm runs the
		// recovery on this boot; stamping done here would short-circuit it.
		log.Info("WAVM entries were purged during open; rebuild will run instead of stamping done")
		return opened.executionDB, opened.wasmDB, nil
	}

	// Rebuilding wasm store is not required when just starting out
	err = gethexec.WriteToKeyValueStore(opened.wasmDB, gethexec.RebuildingPositionKey, gethexec.RebuildingDone)
	log.Info("Setting codehash position in rebuilding of wasm store to done")
	if err != nil {
		return nil, nil, fmt.Errorf("unable to set codehash position in rebuilding of wasm store to done: %w", err)
	}

	return opened.executionDB, opened.wasmDB, nil
}

// ResolvePersistentConfig returns a copy of the persistent config with pebble options fitted to the state scheme on disk.
func ResolvePersistentConfig(stack *node.Node, config *config.NodeConfig) (*conf.PersistentConfig, error) {
	persistentConfig := config.Persistent
	scheme := config.Execution.Caching.StateScheme
	if scheme == "" {
		scheme = rawdb.HashScheme
		// Read-only pebble never compacts; hash keeps the sentinel out of geth.
		probe := persistentConfig.Pebble
		if err := probe.ResolveWithStateScheme(rawdb.HashScheme); err != nil {
			return nil, err
		}
		readOnlyDb, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{MetricsNamespace: "l2chaindata/", ReadOnly: true, NoFreezer: true, PebbleExtraOptions: probe.ExtraOptions("l2chaindata")})
		if err == nil {
			if rawdb.ReadStateScheme(readOnlyDb) == rawdb.PathScheme {
				scheme = rawdb.PathScheme
			}
			readOnlyDb.Close()
		} else if !dbutil.IsNotExistError(err) {
			return nil, fmt.Errorf("failed to open database: %w", err)
		}
	}
	if err := persistentConfig.Pebble.ResolveWithStateScheme(scheme); err != nil {
		return nil, err
	}
	return &persistentConfig, nil
}

func OpenConsensusDB(stack *node.Node, persistentConfig *conf.PersistentConfig) (ethdb.Database, error) {
	consensusDB, err := stack.OpenDatabaseWithOptions("arbitrumdata", node.DatabaseOptions{MetricsNamespace: "arbitrumdata/", PebbleExtraOptions: persistentConfig.Pebble.ExtraOptions("arbitrumdata"), NoFreezer: true})
	if err != nil {
		log.Error("failed to open database", "err", err)
		log.Error("database is corrupt; delete it and try again", "database-directory", stack.InstanceDir())
		return nil, err
	}
	if err := dbutil.UnfinishedConversionCheck(consensusDB); err != nil {
		log.Error("arbitrumdata unfinished conversion check error", "err", err)
		return nil, err
	}

	return consensusDB, nil
}

// openedExecutionDB bundles the outputs of openExecutionDB so callers can't
// mix up the bool with another return value at the call site.
type openedExecutionDB struct {
	executionDB ethdb.Database
	wasmDB      ethdb.Database
	// wavmPurged is true when reconcileWavmSerializeVersion deleted
	// entries on this open. Callers that stamp RebuildingPositionKey must
	// gate on it, or the rebuild that recovers the purged entries is
	// short-circuited on the same boot.
	wavmPurged bool
}

// Opens l2chaindata + wasm DBs and runs schema/version validators.
func openExecutionDB(stack *node.Node, config *config.NodeConfig, cacheConfig *core.BlockChainConfig, persistentConfig *conf.PersistentConfig) (*openedExecutionDB, error) {
	chainData, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{AncientsDirectory: config.Persistent.Ancient, MetricsNamespace: "l2chaindata/", Cache: config.Execution.Caching.DatabaseCache, Handles: config.Persistent.Handles, PebbleExtraOptions: persistentConfig.Pebble.ExtraOptions("l2chaindata")})
	if err != nil {
		return nil, err
	}
	if err := dbutil.UnfinishedConversionCheck(chainData); err != nil {
		return nil, fmt.Errorf("l2chaindata unfinished database conversion check error: %w", err)
	}

	wasmDB, err := stack.OpenDatabaseWithOptions("wasm", node.DatabaseOptions{Cache: config.Execution.Caching.DatabaseCache, Handles: config.Persistent.Handles, MetricsNamespace: "wasm/", PebbleExtraOptions: persistentConfig.Pebble.ExtraOptions("wasm"), NoFreezer: true})
	if err != nil {
		return nil, err
	}
	if err := validateOrUpgradeWasmStoreSchemaVersion(wasmDB); err != nil {
		return nil, err
	}
	if err := validateOrUpgradeWasmerSerializeVersion(wasmDB); err != nil {
		return nil, err
	}
	wavmPurged, err := reconcileWavmSerializeVersion(wasmDB)
	if err != nil {
		return nil, err
	}
	if err := dbutil.UnfinishedConversionCheck(wasmDB); err != nil {
		return nil, fmt.Errorf("wasm unfinished database conversion check error: %w", err)
	}
	executionDB := rawdb.WrapDatabaseWithWasm(chainData, wasmDB)
	if cacheConfig.StateScheme == "" && rawdb.ReadStateScheme(executionDB) == "" {
		cacheConfig.StateScheme = rawdb.HashScheme
	}
	cacheConfig.StateScheme, err = rawdb.ParseStateScheme(cacheConfig.StateScheme, executionDB)
	if err != nil {
		return nil, err
	}
	if config.Node.ValidatorRequired() && cacheConfig.StateScheme == rawdb.PathScheme && config.Execution.RecordingDatabase.Mode != gethexec.BlockRecorderModeChainTip {
		return nil, errors.New("path state scheme, set or found in the database, is not supported when validator is required, unless execution.recording-database.mode is chain-tip")
	}

	return &openedExecutionDB{executionDB: executionDB, wasmDB: wasmDB, wavmPurged: wavmPurged}, nil
}

func OpenExistingExecutionDB(stack *node.Node, config *config.NodeConfig, cacheConfig *core.BlockChainConfig, tracer *tracing.Hooks, persistentConfig *conf.PersistentConfig) (ethdb.Database, ethdb.Database, *core.BlockChain, *params.ChainConfig, error) {
	if !config.Init.Force {
		dbPath := filepath.Join(stack.InstanceDir(), "l2chaindata")
		// A read-only open with the freezer attached fails when any chain freezer table's
		// files are missing, which is how a store written before a table was added upstream
		// looks. This probe only has to answer whether a key-value store is there, so it
		// skips the freezer; the chain config is read further down, from the read-write
		// handle, because ReadCanonicalHash(0) needs the ancients on a chain whose genesis
		// block number is not 0.
		readOnlyDb, err := stack.OpenDatabaseWithOptions("l2chaindata", node.DatabaseOptions{MetricsNamespace: "l2chaindata/", ReadOnly: true, NoFreezer: true, PebbleExtraOptions: persistentConfig.Pebble.ExtraOptions("l2chaindata")})
		if err != nil {
			if !dbutil.IsNotExistError(err) {
				return nil, nil, nil, nil, fmt.Errorf("failed to open database: %w", err)
			}
			log.Info("no existing l2chaindata database found, a new one will be initialized", "path", dbPath, "err", err)
			return nil, nil, nil, nil, nil
		}
		// Decided before the read-write open below, which creates freezer tables, stamps wasm
		// versions and can purge WAVM entries: a database this function goes on to decline
		// must not be mutated on the way to declining it.
		empty, err := databaseIsEmpty(readOnlyDb)
		readOnlyDb.Close()
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("cannot tell whether l2chaindata at %s holds data, refusing to initialize a fresh chain over it: %w", dbPath, err)
		}
		if empty {
			log.Info("existing l2chaindata is empty, a new database will be initialized", "path", dbPath)
			return nil, nil, nil, nil, nil
		}

		// Reopening read-write creates a freezer table the store predates, and attaches the
		// ancients that the chain config read below needs.
		opened, err := openExecutionDB(stack, config, cacheConfig, persistentConfig)
		if err != nil {
			return nil, nil, nil, nil, err
		}

		chainConfig := gethexec.TryReadStoredChainConfig(opened.executionDB)
		if chainConfig == nil {
			opened.executionDB.Close()
			return nil, nil, nil, nil, fmt.Errorf("l2chaindata at %s holds data but no stored chain config, refusing to initialize a fresh chain over it (restore it from a backup or a complete snapshot, or delete the directory to discard it and start over)", dbPath)
		}

		l2BlockChain, err := gethexec.GetBlockChain(opened.executionDB, cacheConfig, chainConfig, tracer, &config.Execution.TxIndexer)
		if err != nil {
			opened.executionDB.Close()
			return nil, nil, nil, chainConfig, err
		}
		return opened.executionDB, opened.wasmDB, l2BlockChain, chainConfig, nil
	}

	return nil, nil, nil, nil, nil
}

func GetConsensusParsedInitMsg(ctx context.Context, parentChainReaderEnabled bool, chainId *big.Int, l1Client *ethclient.Client, rollupAddrs *chaininfo.RollupAddresses, chainConfig *params.ChainConfig) (*arbostypes.ParsedInitMessage, error) {
	var parsedInitMessage *arbostypes.ParsedInitMessage
	if parentChainReaderEnabled {
		delayedBridge, err := arbnode.NewDelayedBridge(l1Client, rollupAddrs.Bridge, rollupAddrs.DeployedAt)
		if err != nil {
			return nil, fmt.Errorf("failed creating delayed bridge while attempting to get serialized chain config from init message: %w", err)
		}
		deployedAt := new(big.Int).SetUint64(rollupAddrs.DeployedAt)
		delayedMessages, err := delayedBridge.LookupMessagesInRange(ctx, deployedAt, deployedAt, nil)
		if err != nil {
			return nil, fmt.Errorf("failed getting delayed messages while attempting to get serialized chain config from init message: %w", err)
		}
		var initMessage *arbostypes.L1IncomingMessage
		for _, msg := range delayedMessages {
			if msg.Message.Header.Kind == arbostypes.L1MessageType_Initialize {
				initMessage = msg.Message
				break
			}
		}
		if initMessage == nil {
			return nil, fmt.Errorf("failed to get init message while attempting to get serialized chain config")
		}
		parsedInitMessage, err = initMessage.ParseInitMessage()
		if err != nil {
			return nil, err
		}
		if parsedInitMessage.ChainId.Cmp(chainId) != 0 {
			return nil, fmt.Errorf("expected L2 chain ID %v but read L2 chain ID %v from init message in L1 inbox", chainId, parsedInitMessage.ChainId)
		}
		if parsedInitMessage.ChainConfig != nil {
			if err := parsedInitMessage.ChainConfig.CheckCompatible(chainConfig, chainConfig.ArbitrumChainParams.GenesisBlockNum, 0); err != nil {
				return nil, fmt.Errorf("incompatible chain config read from init message in L1 inbox: %w", err)
			}
		}
		log.Info("Read serialized chain config from init message", "json", string(parsedInitMessage.SerializedChainConfig))
	} else {
		serializedChainConfig, err := json.Marshal(chainConfig)
		if err != nil {
			return nil, err
		}
		parsedInitMessage = &arbostypes.ParsedInitMessage{
			ChainId:               chainConfig.ChainID,
			InitialL1BaseFee:      arbostypes.DefaultInitialL1BaseFee,
			ChainConfig:           chainConfig,
			SerializedChainConfig: serializedChainConfig,
		}
		log.Warn("Created fake init message as L1Reader is disabled and serialized chain config from init message is not available", "json", string(serializedChainConfig))
	}

	return parsedInitMessage, nil
}

// genesisAssertionKind describes how the rollup's on-chain genesis assertion
// relates to this node's local genesis block.
type genesisAssertionKind int

const (
	// The rollup isn't a BoLD rollup, so there is no genesis assertion to check.
	genesisNotBold genesisAssertionKind = iota
	// The genesis assertion is the null assertion over the empty global state.
	genesisNull
	// The genesis assertion commits to exactly this node's genesis block at Batch 1.
	genesisMatchesLocal
	// The genesis assertion is anchored past this node's genesis block. That's
	// what BOLDUpgradeAction produces when a pre-BoLD chain is migrated: it seeds
	// genesisAssertionState from the legacy rollup's latestConfirmed execution
	// state, so the "genesis" assertion sits at an arbitrary batch.
	genesisAnchored
)

func (k genesisAssertionKind) String() string {
	switch k {
	case genesisNotBold:
		return "not-bold"
	case genesisNull:
		return "null"
	case genesisMatchesLocal:
		return "matches-local-genesis"
	case genesisAnchored:
		return "anchored-past-local-genesis"
	}
	return "unknown"
}

// classifyGenesisAssertion works out which of the kinds above applies, using
// only pure/view calls.
//
// Both candidates are derived locally and then tested for existence on chain.
// computeAssertionHash is the same RollupLib.assertionHash that
// RollupAdminLogic.initialize uses to derive the genesis hash, so a candidate
// existing on chain proves the on-chain genesis assertion state equals ours in
// full -- not just its block hash. And since only initialize creates an
// assertion whose parent is the zero hash, a hash derived with a zero parent
// can't collide with a later assertion.
//
// This deliberately avoids eth_getLogs. Looking the assertion up by its
// creation event needs a parent-chain block number, and rollupDeploymentBlock
// is an L1 block number even when the parent chain is an Arbitrum chain
// indexing its logs by ArbSys block number. Existence checks have no such
// ambiguity and cost one eth_call each.
func classifyGenesisAssertion(ctx context.Context, userLogic *rollupgen.RollupUserLogic, genesisHash common.Hash, sendRoot common.Hash) (genesisAssertionKind, common.Hash, error) {
	if _, err := userLogic.ChallengeGracePeriodBlocks(&bind.CallOpts{Context: ctx}); err != nil {
		if !headerreader.IsExecutionReverted(err) {
			return genesisNotBold, common.Hash{}, err
		}
		return genesisNotBold, common.Hash{}, nil
	}

	nullHash, err := userLogic.GenesisAssertionHash(&bind.CallOpts{Context: ctx})
	if err != nil {
		return genesisNotBold, common.Hash{}, fmt.Errorf("reading genesisAssertionHash: %w", err)
	}
	exists, err := assertionExists(ctx, userLogic, nullHash)
	if err != nil {
		return genesisNotBold, common.Hash{}, err
	}
	if exists {
		return genesisNull, nullHash, nil
	}

	// Not the null assertion, so try the assertion a chain whose genesis block
	// carries state would have been deployed with.
	genesisGlobalState := protocol.GoGlobalState{
		BlockHash:  genesisHash,
		SendRoot:   sendRoot,
		Batch:      1,
		PosInBatch: 0,
	}
	genesisAssertionState := rollupgen.AssertionState{
		GlobalState: rollupgen.GlobalState{
			Bytes32Vals: genesisGlobalState.AsSolidityStruct().Bytes32Vals,
			U64Vals:     genesisGlobalState.AsSolidityStruct().U64Vals,
		},
		MachineStatus:  1, // Finished
		EndHistoryRoot: [32]byte{},
	}
	localHash, err := userLogic.ComputeAssertionHash(&bind.CallOpts{Context: ctx}, common.Hash{}, genesisAssertionState, common.Hash{})
	if err != nil {
		return genesisNotBold, common.Hash{}, fmt.Errorf("computing the assertion hash for the local genesis block: %w", err)
	}
	exists, err = assertionExists(ctx, userLogic, localHash)
	if err != nil {
		return genesisNotBold, common.Hash{}, err
	}
	if exists {
		return genesisMatchesLocal, localHash, nil
	}

	return genesisAnchored, common.Hash{}, nil
}

// assertionExists reports whether the rollup has an assertion stored under the
// given hash. getAssertion never reverts for a non-zero hash; it returns a
// zeroed AssertionNode, whose Status is AssertionStatus.NoAssertion.
func assertionExists(ctx context.Context, userLogic *rollupgen.RollupUserLogic, assertionHash [32]byte) (bool, error) {
	if assertionHash == ([32]byte{}) {
		// getAssertionStorage reverts on the zero hash.
		return false, nil
	}
	assertion, err := userLogic.GetAssertion(&bind.CallOpts{Context: ctx}, assertionHash)
	if err != nil {
		return false, fmt.Errorf("reading assertion %v: %w", common.Hash(assertionHash), err)
	}
	return assertion.Status != uint8(assertionStatusNoAssertion), nil
}

// Mirrors AssertionStatus.NoAssertion in contracts/src/rollup/Assertion.sol.
const assertionStatusNoAssertion = 0

// Only meaningful while head is at genesis.
func ShouldValidateGenesisAssertion(currentBlock *types.Header, genesisHash common.Hash, cfg *conf.InitConfig) (bool, error) {
	if currentBlock == nil {
		return false, errors.New("failed to get current block when checking whether to validate genesis assertion")
	}
	return currentBlock.Hash() == genesisHash && cfg.ValidateGenesisAssertion, nil
}

func GetAndValidateGenesisAssertion(ctx context.Context, l2BlockChain *core.BlockChain, initDataReader statetransfer.InitDataReader, rollupAddrs *chaininfo.RollupAddresses, l1Client *ethclient.Client, dbFreshlyCreated bool) error {
	if l1Client == nil {
		return errors.New("no l1 client")
	}
	userLogic, err := rollupgen.NewRollupUserLogic(rollupAddrs.Rollup, l1Client)
	if err != nil {
		return err
	}

	genesisBlock := l2BlockChain.Genesis()
	genesisHash := genesisBlock.Hash()
	sendRoot := types.DeserializeHeaderExtraInformation(genesisBlock.Header()).SendRoot
	kind, genesisAssertionHash, err := classifyGenesisAssertion(ctx, userLogic, genesisHash, sendRoot)
	if err != nil {
		return err
	}
	if kind == genesisNotBold {
		log.Warn("Genesis Assertion is not tested") // not a bold chain
		return nil
	}

	hasAccounts := false
	if initDataReader != nil {
		accountsReader, err := initDataReader.GetAccountDataReader()
		if err != nil {
			return err
		}
		hasAccounts = accountsReader.More()
	} else if !dbFreshlyCreated && kind == genesisNull {
		// Warm restart of an existing DB whose original init data is no
		// longer in memory. The init-time check ran when the DB was first
		// created; without the original initDataReader we can't re-verify
		// the null-assertion / has-accounts consistency.
		log.Warn("genesis assertion is null and init data unavailable on this restart; cannot verify init-time account consistency",
			"genesisAssertionHash", genesisAssertionHash, "genesisBlockHash", genesisHash)
	}
	return validateGenesisAssertion(ctx, kind, genesisAssertionHash, genesisHash, sendRoot, hasAccounts, userLogic, rollupAddrs, l2BlockChain.Config().ChainID)
}

func validateGenesisAssertion(ctx context.Context, kind genesisAssertionKind, genesisAssertionHash common.Hash, genesisHash common.Hash, sendRoot common.Hash, initDataReaderHasAccounts bool, userLogic *rollupgen.RollupUserLogic, rollupAddrs *chaininfo.RollupAddresses, localChainID *big.Int) error {
	switch kind {
	case genesisNull:
		if initDataReaderHasAccounts {
			return errors.New("genesis assertion is null but there are accounts in the init data")
		}
	case genesisMatchesLocal:
		// The assertion hash covers the whole genesis assertion state, so
		// finding it on chain already proved the block hash, the send root and
		// the batch position all agree with ours.
	case genesisAnchored:
		return checkAnchoredGenesisAssertion(ctx, userLogic, rollupAddrs, localChainID, genesisHash, sendRoot)
	default:
		return fmt.Errorf("unexpected genesis assertion kind %v", kind)
	}
	log.Info("Genesis assertion validated", "genesisAssertionKind", kind, "genesisAssertionHash", genesisAssertionHash, "genesisBlockHash", genesisHash, "genesisSendRoot", sendRoot)
	return nil
}

// checkAnchoredGenesisAssertion handles a rollup whose genesis assertion sits
// past our genesis block. That's expected of a chain migrated to BoLD by
// BOLDUpgradeAction, and there is nothing left to compare against: the anchor
// commits to a block we won't have until we've synced up to it.
//
// It's also what a misconfigured node looks like, so before waving it through
// we confirm the rollup really is the one this chain config describes. Without
// this the genesis check would silently pass for any wrong rollup address on a
// chain that has been running long enough.
func checkAnchoredGenesisAssertion(ctx context.Context, userLogic *rollupgen.RollupUserLogic, rollupAddrs *chaininfo.RollupAddresses, localChainID *big.Int, genesisHash common.Hash, sendRoot common.Hash) error {
	const optOut = "set --init.validate-genesis-assertion=false to skip this check"

	rollupChainID, err := userLogic.ChainId(&bind.CallOpts{Context: ctx})
	if err != nil {
		return fmt.Errorf("reading chainId of rollup %v: %w", rollupAddrs.Rollup, err)
	}
	if localChainID == nil || rollupChainID.Cmp(localChainID) != 0 {
		return fmt.Errorf("rollup %v reports chainId %v but the local chain config has %v; wrong rollup address or wrong chain (%s)",
			rollupAddrs.Rollup, rollupChainID, localChainID, optOut)
	}

	rollupBridge, err := userLogic.Bridge(&bind.CallOpts{Context: ctx})
	if err != nil {
		return fmt.Errorf("reading bridge of rollup %v: %w", rollupAddrs.Rollup, err)
	}
	if rollupAddrs.Bridge == (common.Address{}) {
		log.Warn("chain info has no bridge address; skipping the rollup/bridge cross-check",
			"rollup", rollupAddrs.Rollup, "rollupBridge", rollupBridge)
	} else if rollupBridge != rollupAddrs.Bridge {
		return fmt.Errorf("rollup %v reports bridge %v but chain info has %v; wrong rollup address (%s)",
			rollupAddrs.Rollup, rollupBridge, rollupAddrs.Bridge, optOut)
	}

	log.Warn("Genesis assertion is anchored past the local genesis block, which is what a pre-BoLD chain migrated to BoLD looks like; skipping the genesis comparison",
		"rollup", rollupAddrs.Rollup, "chainId", rollupChainID, "localGenesisHash", genesisHash, "localSendRoot", sendRoot)
	return nil
}

func testTxIndexUpdated(executionDB ethdb.Database, lastBlock uint64) bool {
	var transactions types.Transactions
	blockHash := rawdb.ReadCanonicalHash(executionDB, lastBlock)
	_, reReadNumberFound := rawdb.ReadHeaderNumber(executionDB, blockHash)
	if !reReadNumberFound {
		return false
	}
	for ; ; lastBlock-- {
		blockHash := rawdb.ReadCanonicalHash(executionDB, lastBlock)
		block := rawdb.ReadBlock(executionDB, blockHash, lastBlock)
		transactions = block.Transactions()
		if len(transactions) == 0 {
			if lastBlock == 0 {
				return true
			}
			continue
		}
		entry := rawdb.ReadTxLookupEntry(executionDB, transactions[len(transactions)-1].Hash())
		return entry != nil
	}
}

func testUpdateTxIndex(executionDB ethdb.Database, chainConfig *params.ChainConfig, globalWg *sync.WaitGroup) {
	lastBlock := chainConfig.ArbitrumChainParams.GenesisBlockNum
	if lastBlock == 0 {
		// no Tx, no need to update index
		return
	}

	lastBlock -= 1
	if testTxIndexUpdated(executionDB, lastBlock) {
		return
	}

	var localWg sync.WaitGroup
	threads := util.GoMaxProcs()
	var failedTxIndiciesMutex sync.Mutex
	failedTxIndicies := make(map[common.Hash]uint64)
	for thread := 0; thread < threads; thread++ {
		thread := thread
		localWg.Add(1)
		go func() {
			batch := executionDB.NewBatch()
			// #nosec G115
			for blockNum := uint64(thread); blockNum <= lastBlock; blockNum += uint64(threads) {
				blockHash := rawdb.ReadCanonicalHash(executionDB, blockNum)
				block := rawdb.ReadBlock(executionDB, blockHash, blockNum)
				receipts := rawdb.ReadRawReceipts(executionDB, blockHash, blockNum)
				for i, receipt := range receipts {
					// receipt.TxHash isn't populated as we used ReadRawReceipts
					txHash := block.Transactions()[i].Hash()
					if receipt.Status != 0 || receipt.GasUsed != 0 {
						rawdb.WriteTxLookupEntries(batch, blockNum, []common.Hash{txHash})
					} else {
						failedTxIndiciesMutex.Lock()
						prev, exists := failedTxIndicies[txHash]
						if !exists || prev < blockNum {
							failedTxIndicies[txHash] = blockNum
						}
						failedTxIndiciesMutex.Unlock()
					}
				}
				rawdb.WriteHeaderNumber(batch, block.Header().Hash(), blockNum)
				if blockNum%1_000_000 == 0 {
					log.Info("writing tx lookup entries", "block", blockNum)
				}
				if batch.ValueSize() >= ethdb.IdealBatchSize {
					err := batch.Write()
					if err != nil {
						panic(err)
					}
					batch.Reset()
				}
			}
			err := batch.Write()
			if err != nil {
				panic(err)
			}
			localWg.Done()
		}()
	}

	globalWg.Add(1)
	go func() {
		localWg.Wait()
		batch := executionDB.NewBatch()
		for txHash, blockNum := range failedTxIndicies {
			if rawdb.ReadTxLookupEntry(executionDB, txHash) == nil {
				rawdb.WriteTxLookupEntries(batch, blockNum, []common.Hash{txHash})
			}
			if batch.ValueSize() >= ethdb.IdealBatchSize {
				err := batch.Write()
				if err != nil {
					panic(err)
				}
				batch.Reset()
			}
		}
		err := batch.Write()
		if err != nil {
			panic(err)
		}
		log.Info("Tx lookup entries written")
		globalWg.Done()
	}()
}

// InitReorg rewinds the node to the batch requested by --init.reorg-to-*.
func InitReorg(initConfig conf.InitConfig, chainConfig *params.ChainConfig, inboxTracker *arbnode.InboxTracker) error {
	if inboxTracker == nil {
		return errors.New("init reorg requested, but node has no inbox tracker")
	}
	var batchCount uint64
	if initConfig.ReorgToBatch >= 0 {
		// #nosec G115
		batchCount = uint64(initConfig.ReorgToBatch) + 1
	} else {
		var messageIndex arbutil.MessageIndex
		if initConfig.ReorgToMessageBatch >= 0 {
			// #nosec G115
			messageIndex = arbutil.MessageIndex(initConfig.ReorgToMessageBatch)
		} else if initConfig.ReorgToBlockBatch > 0 {
			genesis := chainConfig.ArbitrumChainParams.GenesisBlockNum
			// #nosec G115
			blockNum := uint64(initConfig.ReorgToBlockBatch)
			if blockNum < genesis {
				return fmt.Errorf("ReorgToBlockBatch %d before genesis %d", blockNum, genesis)
			}
			messageIndex = arbutil.MessageIndex(blockNum - genesis)
		} else {
			log.Warn("Tried to do init reorg, but no init reorg options specified")
			return nil
		}
		// Reorg out the batch containing the next message
		var found bool
		var err error
		batchCount, found, err = inboxTracker.FindInboxBatchContainingMessage(messageIndex + 1)
		if err != nil {
			return err
		}
		if !found {
			log.Warn("init-reorg: no need to reorg, because message ahead of chain", "messageIndex", messageIndex)
			return nil
		}
	}
	return inboxTracker.ReorgBatchesTo(batchCount)
}
