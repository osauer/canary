// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package coreupgrade

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

const coreSchemaUpgradeMinimumMarginBytes = uint64(1 << 30)

type coreSchemaUpgradeStatfsInteger interface {
	~int | ~int32 | ~int64 | ~uint | ~uint32 | ~uint64
}

// coreSchemaUpgradeSpaceError says that a directory's file system is too small
// for the upgrade: before it starts, or with a Cause when the disk filled up
// while it ran. Either way the published database is the one it was.
type coreSchemaUpgradeSpaceError struct {
	Dir            string
	Phase          string
	SourceBytes    uint64
	RequiredBytes  uint64
	AvailableBytes uint64
	Cause          error
}

func (e *coreSchemaUpgradeSpaceError) Error() string {
	if e == nil {
		return "daemon schema upgrade storage is unavailable"
	}
	message := fmt.Sprintf(
		"daemon schema upgrade needs %s free in %s for %s (source footprint %s, available %s); published authority is unchanged",
		FormatStorageBytes(e.RequiredBytes),
		e.Dir,
		e.Phase,
		FormatStorageBytes(e.SourceBytes),
		FormatStorageBytes(e.AvailableBytes),
	)
	if e.Cause != nil {
		message = "the disk filled up: " + message + ": " + e.Cause.Error()
	}
	return message
}

func (e *coreSchemaUpgradeSpaceError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// FormatStorageBytes formats a byte count for operator-facing storage diagnostics.
func FormatStorageBytes(value uint64) string {
	const (
		mib = uint64(1 << 20)
		gib = uint64(1 << 30)
	)
	if value >= gib {
		return fmt.Sprintf("%.1f GiB", float64(value)/float64(gib))
	}
	return fmt.Sprintf("%.1f MiB", float64(value)/float64(mib))
}

// SourceFootprint returns the on-disk byte footprint of the source authority database.
func SourceFootprint(path string) (uint64, error) {
	var total uint64
	for _, candidate := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		info, err := os.Lstat(candidate)
		if errors.Is(err, fs.ErrNotExist) {
			if candidate == path {
				return 0, fmt.Errorf("inspect schema upgrade source: %w", err)
			}
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("inspect schema upgrade source artifact: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return 0, fmt.Errorf("schema upgrade source artifact must be a regular file")
		}
		size := info.Size()
		if size < 0 || uint64(size) > math.MaxUint64-total {
			return 0, fmt.Errorf("schema upgrade source footprint overflow")
		}
		total += uint64(size)
	}
	return total, nil
}

func coreSchemaUpgradeRequiredFreeBytes(sourceBytes uint64) (uint64, error) {
	margin := max(sourceBytes/20, coreSchemaUpgradeMinimumMarginBytes)
	if sourceBytes > (math.MaxUint64-margin)/2 {
		return 0, fmt.Errorf("schema upgrade storage requirement overflow")
	}
	return sourceBytes*2 + margin, nil
}

// coreSchemaUpgradeDisk is the file system a directory lies on: its device and
// the bytes free for this user.
type coreSchemaUpgradeDisk struct {
	device    uint64
	available uint64
}

func coreSchemaUpgradeDiskOf(dir string) (coreSchemaUpgradeDisk, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return coreSchemaUpgradeDisk{}, fmt.Errorf("inspect schema upgrade filesystem: %w", err)
	}
	var file unix.Stat_t
	if err := unix.Stat(dir, &file); err != nil {
		return coreSchemaUpgradeDisk{}, fmt.Errorf("inspect schema upgrade filesystem: %w", err)
	}
	availableBlocks, availableOK := coreSchemaUpgradeNonNegativeStatfsValue(stat.Bavail)
	blockSize, blockSizeOK := coreSchemaUpgradeNonNegativeStatfsValue(stat.Bsize)
	if !availableOK || !blockSizeOK {
		return coreSchemaUpgradeDisk{}, fmt.Errorf("schema upgrade filesystem returned invalid available space")
	}
	if blockSize != 0 && availableBlocks > math.MaxUint64/blockSize {
		return coreSchemaUpgradeDisk{}, fmt.Errorf("schema upgrade available-space overflow")
	}
	return coreSchemaUpgradeDisk{device: uint64(file.Dev), available: availableBlocks * blockSize}, nil
}

func coreSchemaUpgradeNonNegativeStatfsValue[T coreSchemaUpgradeStatfsInteger](value T) (uint64, bool) {
	if value < 0 {
		return 0, false
	}
	return uint64(value), true
}

// sqliteTemporaryDir is where SQLite keeps its temporary files: the first of
// these that is a directory this process may write to, as its unixTempFileDir
// decides it. They are unlinked while in use, so nothing shows them there.
func sqliteTemporaryDir() string {
	for _, dir := range []string{os.Getenv("SQLITE_TMPDIR"), os.Getenv("TMPDIR"), "/var/tmp", "/usr/tmp", "/tmp"} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() && unix.Access(dir, unix.W_OK|unix.X_OK) == nil {
			return dir
		}
	}
	return "."
}

// coreSchemaUpgradeSpaceNeeds returns one entry for each file system the
// upgrade of path writes to, with what it needs there and what is free: the
// copies beside the database, and SQLite's temporary files wherever those go.
func coreSchemaUpgradeSpaceNeeds(ctx context.Context, path, phase string, ops coreSchemaUpgradeOps) ([]coreSchemaUpgradeSpaceError, error) {
	sourceBytes, err := SourceFootprint(path)
	if err != nil {
		return nil, err
	}
	copies, err := coreSchemaUpgradeRequiredFreeBytes(sourceBytes)
	if err != nil {
		return nil, err
	}
	temporary, err := ops.temporaryBytes(ctx, path)
	if err != nil {
		return nil, err
	}
	databaseDir, temporaryDir := filepath.Dir(path), sqliteTemporaryDir()
	database, err := ops.disk(databaseDir)
	if err != nil {
		return nil, err
	}
	beside := coreSchemaUpgradeSpaceError{Dir: databaseDir, Phase: phase, SourceBytes: sourceBytes, RequiredBytes: copies, AvailableBytes: database.available}
	if temporary == 0 {
		return []coreSchemaUpgradeSpaceError{beside}, nil
	}
	other, err := ops.disk(temporaryDir)
	if err != nil {
		return nil, err
	}
	if other.device == database.device {
		if temporary > math.MaxUint64-copies {
			return nil, fmt.Errorf("schema upgrade storage requirement overflow")
		}
		beside.RequiredBytes += temporary
		return []coreSchemaUpgradeSpaceError{beside}, nil
	}
	return []coreSchemaUpgradeSpaceError{beside, {
		Dir: temporaryDir, Phase: "the temporary files of " + phase, SourceBytes: sourceBytes,
		RequiredBytes: temporary, AvailableBytes: other.available,
	}}, nil
}

func ensureCoreSchemaUpgradeSpace(ctx context.Context, path, phase string, ops coreSchemaUpgradeOps) error {
	needs, err := coreSchemaUpgradeSpaceNeeds(ctx, path, phase, ops)
	if err != nil {
		return err
	}
	for _, need := range needs {
		if need.AvailableBytes < need.RequiredBytes {
			return &need
		}
	}
	return nil
}

// coreSchemaUpgradeNoSpaceError turns a disk that filled up while the upgrade
// ran into the space error, naming the file system with the least room for what
// it had to hold. Any other cause it returns as it is. The failed attempt's
// files are gone by then, so what is free can read as enough.
func coreSchemaUpgradeNoSpaceError(ctx context.Context, path, phase string, ops coreSchemaUpgradeOps, cause error) error {
	if !corestore.IsDiskFull(cause) {
		return cause
	}
	needs, err := coreSchemaUpgradeSpaceNeeds(ctx, path, phase, ops)
	if err != nil {
		return errors.Join(cause, err)
	}
	short := needs[0]
	for _, need := range needs[1:] {
		if float64(need.AvailableBytes)/float64(need.RequiredBytes) < float64(short.AvailableBytes)/float64(short.RequiredBytes) {
			short = need
		}
	}
	short.Cause = cause
	return &short
}
