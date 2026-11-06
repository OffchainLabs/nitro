// Copyright 2022-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

package anytrust

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/pflag"
	"golang.org/x/sys/unix"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"

	"github.com/offchainlabs/nitro/daprovider/anytrust/tree"
	anytrustutil "github.com/offchainlabs/nitro/daprovider/anytrust/util"
	"github.com/offchainlabs/nitro/util/pretty"
	"github.com/offchainlabs/nitro/util/stopwaiter"
)

type LocalFileStorageConfig struct {
	Enable       bool          `koanf:"enable"`
	DataDir      string        `koanf:"data-dir"`
	EnableExpiry bool          `koanf:"enable-expiry"`
	MaxRetention time.Duration `koanf:"max-retention"`
}

var DefaultLocalFileStorageConfig = LocalFileStorageConfig{
	DataDir:      "",
	MaxRetention: defaultStorageRetention,
}

func LocalFileStorageConfigAddOptions(prefix string, f *pflag.FlagSet) {
	f.Bool(prefix+".enable", DefaultLocalFileStorageConfig.Enable, "enable storage/retrieval of sequencer batch data from a directory of files, one per batch")
	f.String(prefix+".data-dir", DefaultLocalFileStorageConfig.DataDir, "local data directory")
	f.Bool(prefix+".enable-expiry", DefaultLocalFileStorageConfig.EnableExpiry, "enable expiry of batches")
	f.Duration(prefix+".max-retention", DefaultLocalFileStorageConfig.MaxRetention, "store requests with expiry times farther in the future than max-retention will be rejected")
}

type LocalFileStorageService struct {
	config LocalFileStorageConfig

	legacyLayout flatLayout
	layout       trieLayout

	// for testing only
	enableLegacyLayout bool

	stopWaiter stopwaiter.StopWaiterSafe
}

func NewLocalFileStorageService(config LocalFileStorageConfig) (*LocalFileStorageService, error) {
	if unix.Access(config.DataDir, unix.W_OK|unix.R_OK) != nil {
		return nil, fmt.Errorf("couldn't start LocalFileStorageService, directory '%s' must be readable and writeable", config.DataDir)
	}
	s := &LocalFileStorageService{
		config:       config,
		legacyLayout: flatLayout{root: config.DataDir, retention: config.MaxRetention},
		layout:       trieLayout{root: config.DataDir, expiryEnabled: config.EnableExpiry},
	}
	return s, nil
}

// Separate start function
// Tests want to be able to avoid triggering the auto migration
func (s *LocalFileStorageService) start(ctx context.Context) error {
	migrated, err := s.layout.migrated()
	if err != nil {
		return err
	}

	if !migrated && !s.enableLegacyLayout {
		if err = migrate(&s.legacyLayout, &s.layout); err != nil {
			return err
		}
	}

	if err := s.stopWaiter.Start(ctx, s); err != nil {
		return err
	}
	if s.config.EnableExpiry && !s.enableLegacyLayout {
		err = s.stopWaiter.CallIterativelySafe(func(ctx context.Context) time.Duration {
			pruneErr := s.layout.prune(time.Now())
			if pruneErr != nil {
				log.Error("error pruning expired batches", "error", pruneErr)
			}
			return time.Minute * 5
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *LocalFileStorageService) Close(ctx context.Context) error {
	return s.stopWaiter.StopAndWait()
}

func (s *LocalFileStorageService) GetByHash(ctx context.Context, key common.Hash) ([]byte, error) {
	log.Trace("anytrust.LocalFileStorageService.GetByHash", "key", pretty.PrettyHash(key), "this", s)

	legacyBatchPath := s.legacyLayout.batchPath(key)
	batchPath := s.layout.batchPath(key)

	data, err := os.ReadFile(batchPath) // #nosec G703 -- the storage layout builds this path from a batch hash
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			data, err = os.ReadFile(legacyBatchPath) // #nosec G703 -- the storage layout builds this path from a batch hash
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil, ErrNotFound
				}
				return nil, err
			}
			return data, nil
		}
		return nil, err
	}
	return data, nil
}

func (s *LocalFileStorageService) Put(ctx context.Context, data []byte, expiry uint64) error {
	logPut("anytrust.LocalFileStorageService.Store", data, expiry, s)
	if expiry > math.MaxInt64 {
		return fmt.Errorf("request expiry time (%v) exceeds max int64", expiry)
	}
	// #nosec G115
	expiryTime := time.Unix(int64(expiry), 0)
	currentTimePlusRetention := time.Now().Add(s.config.MaxRetention)
	if expiryTime.After(currentTimePlusRetention) {
		return fmt.Errorf("requested expiry time (%v) exceeds current time plus maximum allowed retention period(%v)", expiryTime, currentTimePlusRetention)
	}

	key := tree.Hash(data)
	var batchPath string
	if !s.enableLegacyLayout {
		s.layout.writeMutex.Lock()
		defer s.layout.writeMutex.Unlock()
		batchPath = s.layout.batchPath(key)
	} else {
		batchPath = s.legacyLayout.batchPath(key)
	}

	err := os.MkdirAll(path.Dir(batchPath), 0o700) // #nosec G703 -- the storage layout builds this path from a batch hash
	if err != nil {
		return fmt.Errorf("failed to create directory %s: %w", path.Dir(batchPath), err)
	}

	// Use a temp file and rename to achieve atomic writes.
	f, err := os.CreateTemp(path.Dir(batchPath), path.Base(batchPath))
	if err != nil {
		return err
	}
	renamed := false
	defer func() {
		_ = f.Close()
		if !renamed {
			if err := os.Remove(f.Name()); err != nil { // #nosec G703 -- os.CreateTemp made this file in the batch's directory
				log.Error("Couldn't clean up temporary file", "file", f.Name())
			}
		}
	}()
	err = f.Chmod(0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}

	// For testing only. When migrating we treat the expiry time of existing flat layout
	// files to be the modification time + the max allowed retention. So when creating
	// new flat layout files, set their modification time accordingly.
	if s.enableLegacyLayout {
		tv := syscall.Timeval{
			// #nosec G115
			Sec:  int64(expiry - uint64(s.legacyLayout.retention.Seconds())),
			Usec: 0,
		}
		times := []syscall.Timeval{tv, tv}
		if err = syscall.Utimes(f.Name(), times); err != nil {
			return err
		}
	}

	_, err = os.Stat(batchPath) // #nosec G703 -- the storage layout builds this path from a batch hash
	if err != nil {
		if os.IsNotExist(err) {
			if err = os.Rename(f.Name(), batchPath); err != nil { // #nosec G703 -- both paths are in the batch's layout directory
				return err
			}
			renamed = true
			if err = syncDir(path.Dir(batchPath), s.config.DataDir); err != nil {
				return err
			}
		} else {
			return err
		}
	}

	if !s.enableLegacyLayout {
		expiryPath := s.layout.expiryPath(key, expiry)
		if err := createHardLink(batchPath, expiryPath); err != nil {
			return fmt.Errorf("couldn't create by-expiry-path index entry: %w", err)
		}
		if err := syncDir(path.Dir(expiryPath), s.config.DataDir); err != nil {
			return err
		}
	}

	return nil
}

func (s *LocalFileStorageService) Sync(ctx context.Context) error {
	return nil
}

func (s *LocalFileStorageService) ExpirationPolicy(ctx context.Context) (anytrustutil.ExpirationPolicy, error) {
	if s.config.EnableExpiry {
		return anytrustutil.DiscardAfterDataTimeout, nil
	}
	return anytrustutil.KeepForever, nil
}

func (s *LocalFileStorageService) String() string {
	return "LocalFileStorageService(" + s.config.DataDir + ")"
}

func (s *LocalFileStorageService) HealthCheck(ctx context.Context) error {
	testData := []byte("Test Data")
	// Store some data with an expiry time at the start of the epoch.
	// If expiry is disabled it will only create an index entry for the
	// same timestamp each time the health check happens.
	// If expiry is enabled, it will be cleaned up each time the pruning
	// runs. There is a slight chance of a race between pruning and the
	// Put and Get calls, but systems using the HealthCheck will just retry
	// and succeed the next time.
	err := s.Put(ctx, testData, 0 /* start of epoch */)
	if err != nil {
		return err
	}
	res, err := s.GetByHash(ctx, tree.Hash(testData))
	if err != nil {
		return err
	}
	if !bytes.Equal(res, testData) {
		return errors.New("invalid GetByHash result")
	}
	return nil
}

func listDir(dir string) ([]string, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()

	// Read all the directory entries
	files, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}

	return files, nil
}

// readDirNamesFiltered reads directory entries at p and returns only names matching the expected type.
// If p is not a directory or does not exist (e.g., a stray file in place of a directory), it returns
// an empty slice and nil to skip it gracefully.
func readDirNamesFiltered(p string, wantDirs bool) ([]string, error) {
	entries, err := os.ReadDir(p)
	if err != nil {
		// If path does not exist, treat it as empty to allow iteration to proceed.
		if errors.Is(err, os.ErrNotExist) {
			log.Warn("path does not exist during traversal, skipping", "path", p)
			return nil, nil
		}
		// If path exists but is not a directory, also treat it as empty.
		if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
			log.Warn("expected directory but found non-directory, skipping", "path", p)
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if wantDirs {
			if e.IsDir() {
				names = append(names, e.Name())
			}
			if !e.IsDir() {
				log.Warn("skipping non-directory entry", "parent", p, "name", e.Name())
			}
			continue
		}
		if !e.IsDir() {
			names = append(names, e.Name())
		}
		if e.IsDir() {
			log.Warn("skipping directory entry where file expected", "parent", p, "name", e.Name())
		}
	}
	return names, nil
}

var hex64Regex = regexp.MustCompile(fmt.Sprintf("^[a-fA-F0-9]{%d}$", common.HashLength*2))

func isStorageServiceKey(key string) bool {
	return hex64Regex.MatchString(key)
}

// syncDir fsyncs all directories from dirPath up to and including rootDir
// to ensure all directory entries along the path are durable on disk.
func syncDir(dirPath, rootDir string) error {
	dirPath = filepath.Clean(dirPath)
	rootDir = filepath.Clean(rootDir)
	for {
		d, err := os.Open(dirPath) // #nosec G703 -- callers pass layout directories under the data directory
		if err != nil {
			return err
		}
		err = d.Sync()
		d.Close()
		if err != nil {
			return err
		}
		if dirPath == rootDir {
			break
		}
		parent := filepath.Dir(dirPath)
		if parent == dirPath {
			// Reached filesystem root without finding rootDir
			break
		}
		dirPath = parent
	}
	return nil
}

// Copies a file by its contents to a new file, making any directories needed
// in the new file's path.
func copyFile(new, orig string) error {
	err := os.MkdirAll(path.Dir(new), 0o700)
	if err != nil {
		return fmt.Errorf("failed to create directory %s: %w", path.Dir(new), err)
	}

	origFile, err := os.Open(orig)
	if err != nil {
		return fmt.Errorf("failed to open source file: %w", err)
	}
	defer origFile.Close()

	newFile, err := os.Create(new)
	if err != nil {
		return fmt.Errorf("failed to create destination file: %w", err)
	}
	defer newFile.Close()

	_, err = io.Copy(newFile, origFile)
	if err != nil {
		return fmt.Errorf("failed to copy contents: %w", err)
	}

	return nil
}

// Creates a hard link at new, to orig, making any directories needed in the new link's path.
func createHardLink(orig, new string) error {
	err := os.MkdirAll(path.Dir(new), 0o700) // #nosec G703 -- the storage layout builds this path from a batch hash
	if err != nil {
		return err
	}

	info, err := os.Stat(new) // #nosec G703 -- the storage layout builds this path from a batch hash
	if err != nil {
		if os.IsNotExist(err) {
			err = os.Link(orig, new)
			if err != nil {
				return err
			}
			return nil
		} else {
			return err
		}
	}

	// Hard link already exists
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok && stat.Nlink > 1 {
		return nil
	}

	return fmt.Errorf("file exists but is not a hard link: %s", new)
}

// migrate converts a file store from flatLayout to trieLayout.
// It is not thread safe and must be run before Put requests are served.
// The expiry index is only created if expiry is enabled.
func migrate(fl *flatLayout, tl *trieLayout) error {
	flIt, err := fl.iterateBatches()
	if err != nil {
		return err
	}

	batch, err := flIt.next()
	if errors.Is(err, io.EOF) {
		log.Info("No batches in legacy layout detected, skipping migration.")
		return nil
	}
	if err != nil {
		return err
	}

	if startErr := tl.startMigration(); startErr != nil {
		return startErr
	}

	migrationStart := time.Now()
	var migrated, skipped, removed int
	err = func() error {
		for ; !errors.Is(err, io.EOF); batch, err = flIt.next() {
			if err != nil {
				return err
			}

			if tl.expiryEnabled && batch.expiry.Before(migrationStart) {
				skipped++
				log.Debug("skipping expired batch during migration", "expiry", batch.expiry, "start", migrationStart)
				continue // don't migrate expired batches
			}

			origPath := fl.batchPath(batch.key)
			newPath := tl.batchPath(batch.key)
			if err = copyFile(newPath, origPath); err != nil {
				return err
			}

			// #nosec G115
			expiryPath := tl.expiryPath(batch.key, uint64(batch.expiry.Unix()))
			if err = createHardLink(newPath, expiryPath); err != nil {
				return err
			}
			migrated++
		}

		return tl.commitMigration()
	}()
	if err != nil {
		return fmt.Errorf("error migrating local file store layout, retaining old layout: %w", err)
	}

	flIt, err = fl.iterateBatches()
	if err != nil {
		return err
	}
	for batch, err := flIt.next(); !errors.Is(err, io.EOF); batch, err = flIt.next() {
		if err != nil {
			log.Warn("local file store migration completed, but error cleaning up old layout, files from that layout are now orphaned", "error", err)
			break
		}
		toRemove := fl.batchPath(batch.key)
		err = os.Remove(toRemove)
		if err != nil {
			log.Warn("local file store migration completed, but error cleaning up file from old layout, file is now orphaned", "file", toRemove, "error", err)
		}
		removed++
	}

	log.Info("Local file store legacy layout migration complete", "migratedFiles", migrated, "skippedExpiredFiles", skipped, "removedFiles", removed, "duration", time.Since(migrationStart))

	return nil
}

func (tl *trieLayout) prune(pruneTil time.Time) error {
	tl.writeMutex.Lock()
	defer tl.writeMutex.Unlock()
	it, err := tl.iterateBatchesByTimestamp(pruneTil)
	if err != nil {
		return err
	}
	pruned := 0
	pruningStart := time.Now()
	for pathByTimestamp, err := it.next(); !errors.Is(err, io.EOF); pathByTimestamp, err = it.next() {
		if err != nil {
			return err
		}
		key, err := DecodeStorageServiceKey(path.Base(pathByTimestamp))
		if err != nil {
			return err
		}
		err = recursivelyDeleteUntil(pathByTimestamp, byExpiryTimestamp)
		if err != nil {
			log.Error("Couldn't prune expired batch expiry index entry, continuing trying to prune others", "path", pathByTimestamp, "err", err)
		}

		pathByHash := tl.batchPath(key)
		info, err := os.Stat(pathByHash)
		if err != nil {
			if os.IsNotExist(err) {
				log.Warn("Couldn't find batch to expire, it may have been previously deleted but its by-expiry-timestamp index entry still existed, deleting its index entry and continuing", "path", pathByHash, "indexPath", pathByTimestamp, "err", err)
			} else {
				log.Error("Couldn't prune expired batch, continuing trying to prune others", "path", pathByHash, "err", err)
			}
			continue
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			log.Error("Couldn't convert file stats to Stat_t struct, possible OS or filesystem incompatibility, skipping pruning this batch", "file", pathByHash)
			continue
		}
		if stat.Nlink == 1 {
			err = recursivelyDeleteUntil(pathByHash, byDataHash)
			if err != nil {
				return err
			}
		}

		pruned++
	}
	if pruned > 0 {
		log.Info("Local file store pruned expired batches", "count", pruned, "pruneTil", pruneTil, "duration", time.Since(pruningStart))
	}
	return nil
}

func recursivelyDeleteUntil(filePath, until string) error {
	err := os.Remove(filePath)
	if err != nil {
		return err
	}

	for filePath = path.Dir(filePath); path.Base(filePath) != until; filePath = path.Dir(filePath) {
		err = os.Remove(filePath)
		if err != nil {
			if !strings.Contains(err.Error(), "directory not empty") {
				log.Warn("error cleaning up empty directory when pruning expired batches", "path", filePath, "err", err)
			}
			break
		}
	}
	return nil
}

type batchIdentifier struct {
	key    common.Hash
	expiry time.Time
}

type flatLayout struct {
	root string

	retention time.Duration
}

type flatLayoutIterator struct {
	files []string

	layout *flatLayout
}

func (l *flatLayout) batchPath(key common.Hash) string {
	return filepath.Join(l.root, EncodeStorageServiceKey(key))
}

type layerFilter func(*[][]string, int) bool

func noopFilter(*[][]string, int) bool { return true }

func (l *flatLayout) iterateBatches() (*flatLayoutIterator, error) {
	files, err := listDir(l.root)
	if err != nil {
		return nil, err
	}
	return &flatLayoutIterator{
		files:  files,
		layout: l,
	}, nil
}

func (i *flatLayoutIterator) next() (batchIdentifier, error) {
	for len(i.files) > 0 {
		var f string
		f, i.files = i.files[0], i.files[1:]
		if !isStorageServiceKey(f) {
			continue
		}
		key, err := DecodeStorageServiceKey(f)
		if err != nil {
			return batchIdentifier{}, err
		}

		fullPath := i.layout.batchPath(key)
		stat, err := os.Stat(fullPath)
		if err != nil {
			return batchIdentifier{}, err
		}

		return batchIdentifier{
			key:    key,
			expiry: stat.ModTime().Add(i.layout.retention),
		}, nil
	}
	return batchIdentifier{}, io.EOF
}

const (
	byDataHash        = "by-data-hash"
	byExpiryTimestamp = "by-expiry-timestamp"
	migratingSuffix   = "-migrating"
	expiryDivisor     = 10_000
)

var expirySecondPartWidth = len(strconv.Itoa(expiryDivisor)) - 1

type trieLayout struct {
	root          string
	expiryEnabled bool

	// Is the trieLayout currently being migrated to?
	// Controls whether paths include the migratingSuffix.
	migrating bool

	// Anything changing the layout (pruning, adding files) must go through
	// this mutex.
	// Pruning the entire history at statup of Arb Nova as of 2024-06-12 takes
	// 5s on my laptop, so the overhead of pruning after startup should be neglibile.
	writeMutex sync.Mutex
}

type trieLayoutIterator struct {
	levels  [][]string
	filters []layerFilter
	topDir  string
	layout  *trieLayout
}

func (l *trieLayout) batchPath(key common.Hash) string {
	encodedKey := EncodeStorageServiceKey(key)
	firstDir := encodedKey[:2]
	secondDir := encodedKey[2:4]

	topDir := byDataHash
	if l.migrating {
		topDir = topDir + migratingSuffix
	}

	return filepath.Join(l.root, topDir, firstDir, secondDir, encodedKey)
}

func (l *trieLayout) expiryPath(key common.Hash, expiry uint64) string {
	encodedKey := EncodeStorageServiceKey(key)
	firstDir := fmt.Sprintf("%d", expiry/expiryDivisor)
	secondDir := fmt.Sprintf("%0*d", expirySecondPartWidth, expiry%expiryDivisor)

	topDir := byExpiryTimestamp
	if l.migrating {
		topDir = topDir + migratingSuffix
	}

	return filepath.Join(l.root, topDir, firstDir, secondDir, encodedKey)
}

func (l *trieLayout) iterateBatches() (*trieLayoutIterator, error) {
	var firstLevel, secondLevel, files []string
	var err error

	firstLevel, err = readDirNamesFiltered(filepath.Join(l.root, byDataHash), true)
	if err != nil {
		return nil, err
	}

	if len(firstLevel) > 0 {
		secondLevel, err = readDirNamesFiltered(filepath.Join(l.root, byDataHash, firstLevel[0]), true)
		if err != nil {
			return nil, err
		}
	}

	if len(secondLevel) > 0 {
		files, err = readDirNamesFiltered(filepath.Join(l.root, byDataHash, firstLevel[0], secondLevel[0]), false)
		if err != nil {
			return nil, err
		}
	}

	storageKeyFilter := func(layers *[][]string, idx int) bool {
		name := (*layers)[idx][0]
		if !isStorageServiceKey(name) {
			log.Warn("skipping stray file with invalid storage key name", "name", name)
			return false
		}
		return true
	}

	return &trieLayoutIterator{
		levels:  [][]string{firstLevel, secondLevel, files},
		filters: []layerFilter{noopFilter, noopFilter, storageKeyFilter},
		topDir:  byDataHash,
		layout:  l,
	}, nil
}

func (l *trieLayout) iterateBatchesByTimestamp(maxTimestamp time.Time) (*trieLayoutIterator, error) {
	var firstLevel, secondLevel, files []string
	var err error

	firstLevel, err = readDirNamesFiltered(filepath.Join(l.root, byExpiryTimestamp), true)
	if err != nil {
		return nil, err
	}

	if len(firstLevel) > 0 {
		secondLevel, err = readDirNamesFiltered(filepath.Join(l.root, byExpiryTimestamp, firstLevel[0]), true)
		if err != nil {
			return nil, err
		}
	}

	if len(secondLevel) > 0 {
		files, err = readDirNamesFiltered(filepath.Join(l.root, byExpiryTimestamp, firstLevel[0], secondLevel[0]), false)
		if err != nil {
			return nil, err
		}
	}

	beforeUpper := func(layers *[][]string, idx int) bool {
		num, err := strconv.Atoi((*layers)[idx][0])
		if err != nil {
			return false
		}
		return int64(num) <= maxTimestamp.Unix()/expiryDivisor
	}
	beforeLower := func(layers *[][]string, idx int) bool {
		num, err := strconv.Atoi((*layers)[idx-1][0] + (*layers)[idx][0])
		if err != nil {
			return false
		}
		return int64(num) < maxTimestamp.Unix()
	}
	storageKeyFilter := func(layers *[][]string, idx int) bool {
		name := (*layers)[idx][0]
		if !isStorageServiceKey(name) {
			log.Warn("skipping stray file with invalid storage key name in expiry index", "name", name)
			return false
		}
		return true
	}

	return &trieLayoutIterator{
		levels:  [][]string{firstLevel, secondLevel, files},
		filters: []layerFilter{beforeUpper, beforeLower, storageKeyFilter},
		topDir:  byExpiryTimestamp,
		layout:  l,
	}, nil
}

func (l *trieLayout) migrated() (bool, error) {
	info, err := os.Stat(filepath.Join(l.root, byDataHash))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

func (l *trieLayout) startMigration() error {
	migrated, err := l.migrated()
	if err != nil {
		return err
	}
	if migrated {
		return errors.New("local file storage already migrated to trieLayout")
	}

	l.migrating = true

	if err := os.MkdirAll(filepath.Join(l.root, byDataHash+migratingSuffix), 0o700); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Join(l.root, byExpiryTimestamp+migratingSuffix), 0o700); err != nil {
		return err
	}
	return nil

}

func (l *trieLayout) commitMigration() error {
	if !l.migrating {
		return errors.New("already finished migration")
	}

	removeSuffix := func(prefix string) error {
		oldDir := filepath.Join(l.root, prefix+migratingSuffix)
		newDir := filepath.Join(l.root, prefix)

		if err := os.Rename(oldDir, newDir); err != nil {
			return err // rename error already includes src and dst, no need to wrap
		}
		return nil
	}

	if err := removeSuffix(byDataHash); err != nil {
		return err
	}

	if err := removeSuffix(byExpiryTimestamp); err != nil {
		return err
	}

	// in OSX - syscall.Sync() returns an error, but in linux it does not.
	// nolint:errcheck
	syscall.Sync()

	// Done migrating
	l.migrating = false

	return nil
}

func (it *trieLayoutIterator) next() (string, error) {
	isLeaf := func(idx int) bool {
		return idx == len(it.levels)-1
	}

	makePathAtLevel := func(idx int) string {
		pathComponents := make([]string, idx+3)
		pathComponents[0] = it.layout.root
		pathComponents[1] = it.topDir
		for i := 0; i <= idx; i++ {
			pathComponents[i+2] = it.levels[i][0]
		}
		return filepath.Join(pathComponents...)
	}

	var populateNextLevel func(idx int) error
	populateNextLevel = func(idx int) error {
		if isLeaf(idx) || len(it.levels[idx]) == 0 {
			return nil
		}
		// Next level expects directories unless it is the leaf level
		wantDirs := (idx + 1) < (len(it.levels) - 1)
		nextLevelEntries, err := readDirNamesFiltered(makePathAtLevel(idx), wantDirs)
		if err != nil {
			return err
		}
		it.levels[idx+1] = nextLevelEntries
		if len(nextLevelEntries) > 0 {
			return populateNextLevel(idx + 1)
		}
		return nil
	}

	advanceWithinLevel := func(idx int) error {
		if len(it.levels[idx]) > 1 {
			it.levels[idx] = it.levels[idx][1:]
		} else {
			it.levels[idx] = nil
		}

		return populateNextLevel(idx)
	}

	for idx := 0; idx >= 0; {
		if len(it.levels[idx]) == 0 {
			idx--
			continue
		}

		if !it.filters[idx](&it.levels, idx) {
			if err := advanceWithinLevel(idx); err != nil {
				return "", err
			}
			continue
		}

		if isLeaf(idx) {
			path := makePathAtLevel(idx)
			if err := advanceWithinLevel(idx); err != nil {
				return "", err
			}
			return path, nil
		}

		if len(it.levels[idx+1]) > 0 {
			idx++
			continue
		}

		if err := advanceWithinLevel(idx); err != nil {
			return "", err
		}
	}
	return "", io.EOF
}
