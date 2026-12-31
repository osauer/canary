// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"modernc.org/sqlite"
)

var (
	testFastSyncOverride atomic.Bool
	testFastSyncValue    atomic.Bool
)

func testFastSyncActive() bool {
	if testFastSyncOverride.Load() {
		return testFastSyncValue.Load()
	}
	return testing.Testing()
}

// SetTestFastSync relaxes SQLite fsync/fullfsync barriers on throwaway temp
// databases in Go test binaries (*.test). Production executables always return
// false from testing.Testing() and ignore enabled=true; durability pragma tests
// call SetTestFastSync(false) explicitly so production fullfsync checks stay covered.
func SetTestFastSync(enabled bool) {
	if enabled && !testing.Testing() && (len(os.Args) == 0 || !strings.HasSuffix(filepath.Base(os.Args[0]), ".test")) {
		return
	}
	testFastSyncValue.Store(enabled)
	testFastSyncOverride.Store(true)
}

// TestFastSyncEnabled reports whether test-only fast sync is active in this
// Go test binary. Always false in production binaries.
func TestFastSyncEnabled() bool {
	return testFastSyncActive()
}

const defaultBusyTimeout = 5 * time.Second

// walSizeLimit caps the WAL file left behind once a checkpoint resets it.
// SQLite's default (-1) rewinds the WAL but keeps the file at its largest
// size, so one large transaction pinned a 140 MB WAL until restart. 64 MiB
// keeps routine state-document churn from shrinking and regrowing the file on
// every reset; it bounds disk only, never content.
const walSizeLimit = 64 << 20

// walCheckpointPages is how many pages the WAL holds before a commit copies
// them back into the database. The copy writes each changed page once however
// often it changed since the last one, so a longer log saves the repeated
// copies of large documents that are saved again and again; SQLite's default
// is 1,000. At 4 KiB a page the log grows to 33 MB between copies, half of
// walSizeLimit, so an ordinary reset does not cut the file and grow it again.
// The commit that reaches the limit waits for the copy, and a start after a
// crash reads the log.
const walCheckpointPages = 8000

// Store is the daemon-owned authoritative handle. Its database handle is
// intentionally private so all writes pass through typed transactions.
type Store struct {
	db             *sql.DB
	path           string
	commitObserver func(AuthorityHead) error
	healthObserver func(Health, error)
	readHead       func(context.Context) (AuthorityHead, error)
	checkIntegrity func(context.Context) (IntegrityReport, error)

	// statementChanges counts attempts to replace a statement projection.
	statementChanges atomic.Uint64

	writeMu          sync.Mutex
	lastObservedHead AuthorityHead
	// logMu guards the log as last seen through the store's connection, for
	// LogChanged.
	logMu               sync.Mutex
	logConn             any
	logFile             os.FileInfo
	recoveryMinimumHead AuthorityHead
	healthMu            sync.RWMutex
	health              Health
	closeOnce           sync.Once
	closeErr            error

	// savesMu guards the paced saves and is held over the write that ends a
	// hold, so a document cannot be held behind one just written. The health
	// observer runs under it when that write blocks the store, so an observer
	// that saved a document would wait for itself.
	savesMu sync.Mutex
	// +checklocks:savesMu
	paced map[documentKey]*pacedDocument
	// stopping ends all holding: nothing would write the document any more.
	// +checklocks:savesMu
	stopping bool
}

// Open validates or creates the authority at opts.Path and returns a
// single-connection store. Existing older schemas return UpgradeRequiredError;
// future, corrupt, rolled-back, or otherwise invalid authorities are never
// repaired or recreated.
func Open(ctx context.Context, opts Options) (*Store, error) {
	return openWithPlan(ctx, opts, currentMigrationPlan())
}

func openWithPlan(ctx context.Context, opts Options, plan []migration) (*Store, error) {
	if err := validateMigrationPlan(plan); err != nil {
		return nil, err
	}
	targetVersion := len(plan)
	if strings.TrimSpace(opts.Path) == "" {
		return nil, errorsf("database path is required")
	}
	path, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := ensurePrivateParent(filepath.Dir(path)); err != nil {
		return nil, err
	}
	timeout := opts.BusyTimeout
	if timeout <= 0 {
		timeout = defaultBusyTimeout
	}
	existing := false
	if info, err := os.Lstat(path); err == nil {
		existing = true
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errorsf("database path must not be a symbolic link")
		}
		if !info.Mode().IsRegular() {
			return nil, errorsf("database path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect database path: %w", err)
	}
	if existing {
		version, err := readSchemaVersionOnly(ctx, path, timeout)
		if err != nil {
			return nil, fmt.Errorf("read existing authority schema version: %w", err)
		}
		if version > targetVersion {
			return nil, fmt.Errorf("future schema version %d exceeds supported %d", version, targetVersion)
		}
		if version > 0 && version < targetVersion {
			inspection, inspectErr := inspectWithPlan(ctx, InspectOptions{Path: path, MinimumHead: opts.MinimumHead}, plan)
			if inspectErr != nil {
				return nil, inspectErr
			}
			return nil, &UpgradeRequiredError{CurrentVersion: inspection.SchemaVersion, TargetVersion: inspection.TargetVersion}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open authority file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("secure authority file: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close authority file: %w", err)
	}

	db, err := openAuthorityDB(ctx, path, timeout)
	if err != nil {
		return nil, fmt.Errorf("connect sqlite authority: %w", err)
	}
	fail := func(err error) (*Store, error) {
		_ = db.Close()
		return nil, err
	}
	if err := verifyPragmas(ctx, db, timeout); err != nil {
		return fail(err)
	}
	if report, err := checkIntegrityDB(ctx, db); err != nil {
		if code, _ := criticalSQLiteCode(err); code == "corrupt" || errors.Is(err, errContentHashMismatch) {
			err = fmt.Errorf("%w: %w", ErrDamaged, err)
		}
		return fail(fmt.Errorf("startup integrity check: %w", err))
	} else if !report.OK() {
		return fail(fmt.Errorf("%w: %w", ErrDamaged, integrityFailure(report)))
	}
	if err := requireIndexInMemory(path); err != nil {
		return fail(err)
	}
	var preMigrationVersion int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&preMigrationVersion); err != nil {
		return fail(fmt.Errorf("read pre-migration version: %w", err))
	}
	if preMigrationVersion > targetVersion {
		return fail(fmt.Errorf("future schema version %d exceeds supported %d", preMigrationVersion, targetVersion))
	}
	if preMigrationVersion > 0 && preMigrationVersion < targetVersion {
		if err := validateSchemaLedgerWithPlan(ctx, db, preMigrationVersion, plan); err != nil {
			return fail(fmt.Errorf("validate pre-upgrade authority schema: %w", err))
		}
		head, err := readAuthorityHead(ctx, db)
		if err != nil {
			return fail(fmt.Errorf("read pre-upgrade authority head: %w", err))
		}
		if opts.MinimumHead != nil {
			if err := requireMinimumHead(head, *opts.MinimumHead); err != nil {
				return fail(err)
			}
		}
		return fail(&UpgradeRequiredError{CurrentVersion: preMigrationVersion, TargetVersion: targetVersion})
	}
	applied, err := migrate(ctx, db, plan, time.Now().UTC())
	if err != nil {
		return fail(fmt.Errorf("open authority database: %w", err))
	}
	if err := validateSchemaLedgerWithPlan(ctx, db, targetVersion, plan); err != nil {
		return fail(fmt.Errorf("validate authority schema: %w", err))
	}
	// Only re-verify what a migration could have changed. The startup check
	// above already proved this file, and on an ordinary open no migration
	// runs, so a second pass would re-read and re-hash bytes nothing touched —
	// half the pre-socket wait on a large authority, buying no coverage.
	if applied > 0 {
		if report, err := checkIntegrityDB(ctx, db); err != nil {
			return fail(fmt.Errorf("post-migration integrity check: %w", err))
		} else if !report.OK() {
			return fail(integrityFailure(report))
		}
	}
	head, err := readAuthorityHead(ctx, db)
	if err != nil {
		return fail(fmt.Errorf("read authority head: %w", err))
	}
	if opts.MinimumHead != nil {
		if err := requireMinimumHead(head, *opts.MinimumHead); err != nil {
			return fail(err)
		}
	}
	if err := enforcePrivateModes(path); err != nil {
		return fail(err)
	}
	store := &Store{
		db: db, path: path,
		commitObserver:   opts.CommitObserver,
		healthObserver:   opts.HealthObserver,
		lastObservedHead: head,
		health:           Health{Ready: true},
	}
	store.readHead = func(ctx context.Context) (AuthorityHead, error) {
		return readAuthorityHead(ctx, store.db)
	}
	store.checkIntegrity = func(ctx context.Context) (IntegrityReport, error) {
		return checkIntegrityDB(ctx, store.db)
	}
	// Learn the log under Open's own context. Nothing else holds the store's
	// connection yet, so the periodic check's wait bound would only fail an
	// open on a loaded machine, as it did in another session's gate run.
	if _, err := store.logChanged(ctx); err != nil {
		return fail(fmt.Errorf("learn the authority's log: %w", err))
	}
	return store, nil
}

// logCheckWait bounds how long LogChanged waits for the store's connection,
// which a long transaction may hold.
const logCheckWait = 200 * time.Millisecond

// LogChanged reports how daemon.db-wal stopped being the log this store's
// connection writes: "removed" or "replaced", or "" when it is that log.
//
// The pool holds one connection and closes it when the driver reports it
// unusable, as after an interrupted statement; the next call opens another.
// The last close of an exclusive connection folds and deletes the log, so the
// new connection starts a new one, and a changed log alone does not prove an
// outside opener. LogChanged holds the pool's connection while it looks, so
// no reopen can happen during the check, and compares it with the connection
// it last saw: a new connection is the store's own reopen, and its log is
// learned again. A changed log under the same connection is not the store's
// doing. An error means the check could not run this time (the connection
// was busy past logCheckWait, or the store is closed); it proves nothing.
//
// A reopen and an outside change between two checks read as the reopen.
func (s *Store) LogChanged(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, logCheckWait)
	defer cancel()
	return s.logChanged(ctx)
}

func (s *Store) logChanged(ctx context.Context) (string, error) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var driverConn any
	if err := conn.Raw(func(dc any) error { driverConn = dc; return nil }); err != nil {
		return "", err
	}
	if driverConn != s.logConn {
		// A new connection opens its log on its first read.
		var objects int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM main.sqlite_schema`).Scan(&objects); err != nil {
			return "", err
		}
		log, err := os.Stat(s.path + "-wal")
		if err != nil {
			return "", fmt.Errorf("inspect the authority's log: %w", err)
		}
		s.logConn, s.logFile = driverConn, log
		return "", nil
	}
	log, err := os.Stat(s.path + "-wal")
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "removed", nil
	case err != nil:
		return "", fmt.Errorf("inspect the authority's log: %w", err)
	case !os.SameFile(s.logFile, log):
		return "replaced", nil
	}
	return "", nil
}

func ensurePrivateParent(parent string) error {
	info, err := os.Lstat(parent)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return fmt.Errorf("create authority directory: %w", err)
		}
		info, err = os.Lstat(parent)
	}
	if err != nil {
		return fmt.Errorf("inspect authority directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errorsf("authority directory must be a real directory")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return errorsf("authority directory must not be group or world accessible")
	}
	return nil
}

// openAuthorityDB opens path read-write on one connection with the store's
// pragmas and enters WAL with the log's index in this process's memory.
//
// SQLite keeps the index in the heap only when the connection is in exclusive
// locking mode before it first uses the log. It then holds an exclusive lock on
// the database file for the life of the connection, creates no -shm file, and
// any other opener, read-only or not, is refused as locked. With the index in a
// shared -shm instead, any process that opened or rebuilt that file could hand
// this connection an older snapshot than it had committed, which the store saw
// as lost writes although every commit was intact in the log.
//
// The driver applies _pragma values with busy_timeout first and the rest in
// alphabetical order, so journal_mode would run before locking_mode. The DSN
// therefore carries locking_mode and every other setting, none of which reads
// the file, and WAL is entered here once the connection exists. WAL is recorded
// in the file header, so a connection the pool opens again is in WAL too.
//
// An index file left by an earlier build is removed first, unless another
// process holds it. After WAL is entered no -shm may exist; that, not the
// locking_mode pragma, proves the index is private.
func openAuthorityDB(ctx context.Context, path string, busy time.Duration) (*sql.DB, error) {
	if err := removeIdleSharedIndex(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, busy, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	var journal string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&journal); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enter WAL: %w", err)
	}
	if strings.ToLower(journal) != "wal" {
		_ = db.Close()
		return nil, fmt.Errorf("enter WAL: got %q", journal)
	}
	// Entering WAL on a new file does not yet open the log; a read does, and
	// takes the exclusive lock with it.
	var objects int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM main.sqlite_schema`).Scan(&objects); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open the WAL: %w", err)
	}
	if err := requireIndexInMemory(path); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// requireIndexInMemory fails when path has a -shm file while this process
// holds the authority open: the log's index is then shared, not private.
func requireIndexInMemory(path string) error {
	_, err := os.Lstat(path + "-shm")
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err == nil:
		return fmt.Errorf("the log's index is in a shared file, not in this process's memory: %s-shm exists", filepath.Base(path))
	default:
		return fmt.Errorf("inspect %s-shm to prove the log's index is in this process's memory: %w", filepath.Base(path), err)
	}
}

// shmDMSByte is SQLite's dead-man-switch byte in a -shm file,
// (22+SQLITE_SHM_NLOCK)*4+SQLITE_SHM_NLOCK. Every connection that uses the
// file holds it shared.
const shmDMSByte = 128

// removeIdleSharedIndex removes path's -shm when no other process uses it. A
// build that kept the index in that file leaves it behind; nothing reads it
// once the index lives in memory, and leaving it would look like an outside
// opener. A file another process holds is refused instead: that process has
// the authority open, and the exclusive open would fail as locked anyway.
// F_GETLK never reports this process's own locks, so the caller must have no
// other connection open on path.
func removeIdleSharedIndex(path string) error {
	shm := path + "-shm"
	info, err := os.Lstat(shm)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect authority index file: %w", err)
	}
	if info.Mode().IsRegular() {
		f, err := os.Open(shm)
		if err != nil {
			return fmt.Errorf("inspect authority index file: %w", err)
		}
		lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: shmDMSByte, Len: 1}
		lockErr := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lock)
		_ = f.Close()
		if lockErr != nil {
			return fmt.Errorf("inspect authority index file lock: %w", lockErr)
		}
		if lock.Type != syscall.F_UNLCK {
			return fmt.Errorf("corestore: another process (pid %d) has the authority open", lock.Pid)
		}
	}
	if err := os.Remove(shm); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the earlier index file: %w", err)
	}
	return syncDir(filepath.Dir(path))
}

func sqliteDSN(path string, busy time.Duration, readOnly bool) string {
	u := &url.URL{Scheme: "file", Path: path}
	q := u.Query()
	if readOnly {
		q.Set("mode", "ro")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "busy_timeout("+strconv.FormatInt(busy.Milliseconds(), 10)+")")
		q.Set("_dqs", "0")
	} else {
		// journal_mode(WAL) is set by openAuthorityDB, after locking_mode.
		q.Add("_pragma", "locking_mode(EXCLUSIVE)")
		if testFastSyncActive() {
			q.Add("_pragma", "synchronous(OFF)")
			q.Add("_pragma", "fullfsync(OFF)")
			q.Add("_pragma", "checkpoint_fullfsync(OFF)")
		} else {
			q.Add("_pragma", "synchronous(FULL)")
			q.Add("_pragma", "fullfsync(ON)")
			q.Add("_pragma", "checkpoint_fullfsync(ON)")
		}
		q.Add("_pragma", "journal_size_limit("+strconv.Itoa(walSizeLimit)+")")
		q.Add("_pragma", "wal_autocheckpoint("+strconv.Itoa(walCheckpointPages)+")")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Add("_pragma", "busy_timeout("+strconv.FormatInt(busy.Milliseconds(), 10)+")")
		q.Set("_txlock", "immediate")
		q.Set("_dqs", "0")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func verifyPragmas(ctx context.Context, db *sql.DB, busy time.Duration) error {
	var journal string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journal); err != nil {
		return fmt.Errorf("verify journal mode: %w", err)
	}
	if strings.ToLower(journal) != "wal" {
		return fmt.Errorf("verify journal mode: got %q, want wal", journal)
	}
	var locking string
	if err := db.QueryRowContext(ctx, `PRAGMA main.locking_mode`).Scan(&locking); err != nil {
		return fmt.Errorf("verify locking mode: %w", err)
	}
	if strings.ToLower(locking) != "exclusive" {
		return fmt.Errorf("verify locking mode: got %q, want exclusive", locking)
	}
	var synchronous, foreignKeys, busyMS, fullfsync, checkpointFullfsync, journalLimit, checkpointPages int64
	wantSync, wantFullFsync := int64(2), int64(1)
	if testFastSyncActive() {
		wantSync, wantFullFsync = 0, 0
	}
	if err := db.QueryRowContext(ctx, `PRAGMA synchronous`).Scan(&synchronous); err != nil || synchronous != wantSync {
		return fmt.Errorf("verify synchronous: value=%d want=%d error=%w", synchronous, wantSync, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		return fmt.Errorf("verify foreign keys: value=%d error=%w", foreignKeys, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyMS); err != nil || busyMS != busy.Milliseconds() {
		return fmt.Errorf("verify busy timeout: value=%d error=%w", busyMS, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA fullfsync`).Scan(&fullfsync); err != nil || fullfsync != wantFullFsync {
		return fmt.Errorf("verify fullfsync: value=%d want=%d error=%w", fullfsync, wantFullFsync, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA checkpoint_fullfsync`).Scan(&checkpointFullfsync); err != nil || checkpointFullfsync != wantFullFsync {
		return fmt.Errorf("verify checkpoint fullfsync: value=%d want=%d error=%w", checkpointFullfsync, wantFullFsync, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA journal_size_limit`).Scan(&journalLimit); err != nil || journalLimit != walSizeLimit {
		return fmt.Errorf("verify journal size limit: value=%d error=%w", journalLimit, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA wal_autocheckpoint`).Scan(&checkpointPages); err != nil || checkpointPages != walCheckpointPages {
		return fmt.Errorf("verify checkpoint interval: value=%d want=%d error=%w", checkpointPages, walCheckpointPages, err)
	}
	return nil
}

func enforcePrivateModes(path string) error {
	for _, candidate := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(candidate, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("secure sqlite file: %w", err)
		}
	}
	return nil
}

// Close releases the database handle and reapplies private modes to the
// authority and any SQLite sidecars. It is idempotent.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
		if err := enforcePrivateModes(s.path); s.closeErr == nil {
			s.closeErr = err
		}
	})
	return s.closeErr
}

// Health returns mutation health. A false Ready value blocks critical
// mutations. Only the head-watermark latch (a CommitObserver that could not
// persist a committed head) can be proof-recovered in process; every other
// latch requires an explicit reopen.
func (s *Store) Health() Health {
	s.healthMu.RLock()
	defer s.healthMu.RUnlock()
	return s.health
}

// AuthorityHead reads the current rollback identity and monotonic write head.
func (s *Store) AuthorityHead(ctx context.Context) (AuthorityHead, error) {
	head, err := readAuthorityHead(ctx, s.db)
	return head, s.latchCorruptRead(err)
}

func readAuthorityHead(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (AuthorityHead, error) {
	var h AuthorityHead
	err := q.QueryRowContext(ctx, `SELECT authority_epoch, head_generation, last_event_seq, signer_generation FROM store_meta WHERE singleton=1`).Scan(
		&h.AuthorityEpoch, &h.HeadGeneration, &h.LastEventSeq, &h.SignerGeneration,
	)
	return h, err
}

func requireMinimumHead(got, minimum AuthorityHead) error {
	if minimum.AuthorityEpoch != "" && got.AuthorityEpoch != minimum.AuthorityEpoch {
		return fmt.Errorf("%w: authority epoch differs", ErrRollback)
	}
	if got.HeadGeneration < minimum.HeadGeneration || got.LastEventSeq < minimum.LastEventSeq || got.SignerGeneration < minimum.SignerGeneration {
		return fmt.Errorf("%w: write head is older than required", ErrRollback)
	}
	return nil
}

// latchNotice is one Ready-to-blocked transition captured under the store
// locks and delivered to the health observer only after they are released.
type latchNotice struct {
	health Health
	cause  error
}

func (s *Store) latchNoticeFor(latched bool, cause error) *latchNotice {
	if !latched {
		return nil
	}
	return &latchNotice{health: s.Health(), cause: cause}
}

// notifyHealth reports one health transition to the configured observer. It
// runs after writeMu and healthMu are released so the observer may read
// Health or log without deadlocking the store.
func (s *Store) notifyHealth(health Health, cause error) {
	if s.healthObserver != nil {
		s.healthObserver(health, cause)
	}
}

func (s *Store) notifyLatch(notice *latchNotice) {
	if notice != nil {
		s.notifyHealth(notice.health, notice.cause)
	}
}

func (s *Store) criticalMutation(ctx context.Context, fn func(*sql.Tx) error) error {
	notice, err := s.criticalMutationLocked(ctx, fn)
	s.notifyLatch(notice)
	return err
}

// criticalMutationLocked runs one mutation under writeMu. A non-nil notice
// means this mutation latched the store; the caller delivers it once the lock
// is released.
func (s *Store) criticalMutationLocked(ctx context.Context, fn func(*sql.Tx) error) (*latchNotice, error) {
	// A latched store refuses before queueing for writeMu, which the recovery
	// proof holds while it runs: a writer queued behind it waited out the
	// proof, and a broker-evidence commit kept IBKR's order frames waiting
	// with it. The check under the lock below stays authoritative
	// for a latch that lands while this writer waits.
	if !s.Health().Ready {
		return nil, ErrBlocked
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.Health().Ready {
		return nil, ErrBlocked
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err == nil && s.commitObserver != nil {
		err = s.headNotBackTx(ctx, tx)
	}
	if err == nil {
		err = fn(tx)
	}
	// The head this commit writes is read inside its own transaction, on the
	// connection the transaction already holds. It used to be read after the
	// commit through the pool, whose one connection the commit had just handed
	// to a waiting reader; under machine load that wait passed its deadline and
	// latched writes for a commit that was durable.
	//
	// The in-transaction read is the committed head: the connection holds the
	// file's exclusive lock and writeMu, so nothing else can write between this
	// read and the commit, and a commit that returns nil makes exactly this
	// state durable (synchronous FULL). A read after the commit could not see
	// more: it went through the same connection's in-memory log index, so a
	// lost commit is caught where it always was, by headNotBackTx at the next
	// mutation and by the watermark at the next open. The head is published to
	// the observer only after Commit returns nil. A failed or ambiguous commit
	// publishes nothing: the watermark is a floor the database must reach, so
	// it may lag a commit that did land but must never lead one that did not.
	var head AuthorityHead
	if err == nil && s.commitObserver != nil {
		head, err = readAuthorityHead(ctx, tx)
	}
	if err == nil {
		err = tx.Commit()
	} else if tx != nil {
		_ = tx.Rollback()
	}
	latched := false
	if err == nil && s.commitObserver != nil {
		if observerErr := s.commitObserver(head); observerErr != nil {
			// The mutation is durable and its head was read; only the external
			// watermark is unproven, so the committed head is the recovery floor.
			latched = s.latchRecoverableObserverFailure(head)
			err = fmt.Errorf("persist committed authority head: %w", observerErr)
		} else {
			s.lastObservedHead = head
		}
	}
	if err != nil {
		latched = s.latchCritical(err) || latched
		if conflict, ok := errors.AsType[*RevisionConflictError](err); ok && conflict.LostWrite() {
			latched = s.latchHealth("lost_write") || latched
		}
		if errors.Is(err, errHeadWentBack) {
			latched = s.latchHealth("lost_write") || latched
		}
	}
	return s.latchNoticeFor(latched, err), err
}

// headNotBackTx refuses a mutation when the commit counter reads older than a
// commit this store saw land. Without it the next commit reuses the lost number
// and the watermark agrees again, so a lost tail leaves no trace. A store whose
// head stayed put while a revision went back is then a different loss, one row
// or the caller's belief, and the log says which it was. The caller holds
// writeMu.
func (s *Store) headNotBackTx(ctx context.Context, tx *sql.Tx) error {
	head, err := readAuthorityHead(ctx, tx)
	if err != nil {
		return err
	}
	last := s.lastObservedHead
	if head.AuthorityEpoch == last.AuthorityEpoch && head.HeadGeneration < last.HeadGeneration {
		return fmt.Errorf("%w: the last commit seen was generation %d, the database reads %d", errHeadWentBack, last.HeadGeneration, head.HeadGeneration)
	}
	return nil
}

func (s *Store) readCommittedHead(ctx context.Context) (AuthorityHead, error) {
	if s.readHead != nil {
		return s.readHead(ctx)
	}
	return readAuthorityHead(ctx, s.db)
}

// latchCritical latches a permanent SQLite failure class. It reports whether
// this call moved the store from Ready to blocked.
func (s *Store) latchCritical(err error) bool {
	code, critical := criticalSQLiteCode(err)
	if !critical {
		return false
	}
	return s.latchHealth(code)
}

// LatchDamaged blocks critical mutations because the owning process saw the
// authority's files changed outside SQLite's own errors, such as another
// process opening the file after this one lost its lock. Only a reopen clears
// it.
func (s *Store) LatchDamaged(code string, cause error) {
	s.notifyLatch(s.latchNoticeFor(s.latchHealth(code), cause))
}

// latchCorruptRead latches the store when a read finds the authority damaged
// and returns err unchanged. A mutation latches on its own failure; a read that
// meets a damaged page is the same evidence. Left Ready, the store kept taking
// writes into a damaged table while the reader only marked its own feature
// unavailable (once: three calendar rows on cross-linked pages, a lost
// proposal write, then a daemon that refused to start). Callers must not hold
// writeMu, since the observer runs here.
func (s *Store) latchCorruptRead(err error) error {
	if code, _ := criticalSQLiteCode(err); code == "corrupt" {
		s.notifyLatch(s.latchNoticeFor(s.latchHealth(code), err))
	}
	return err
}

// latchHealth records a permanent latch that only an explicit reopen clears.
// It reports whether this call changed the store's health: Ready to blocked,
// or a recoverable latch made permanent. A permanent cause that arrives while
// the head-watermark latch waits for its proof replaces it; dropped, the proof
// reopened writes over it (once, an outside opener seen during that latch
// was forgotten five seconds later).
func (s *Store) latchHealth(code string) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if !s.health.Ready {
		if !s.health.RecoveryEligible {
			return false
		}
		s.health.Code, s.health.RecoveryEligible = code, false
		s.recoveryMinimumHead = AuthorityHead{}
		return true
	}
	s.health = Health{Ready: false, Code: code, BlockedAt: time.Now().UTC()}
	s.recoveryMinimumHead = AuthorityHead{}
	return true
}

// latchRecoverableObserverFailure records the one recovery-eligible latch
// class: a CommitObserver that could not persist a committed head. The
// mutation is durable but its external head watermark is unproven. That head
// is the floor: the proof must read a head at least that new and persist it
// through the same observer before writes reopen.
func (s *Store) latchRecoverableObserverFailure(minimum AuthorityHead) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if !s.health.Ready {
		return false
	}
	s.recoveryMinimumHead = minimum
	s.health = Health{
		Ready: false, Code: "head_watermark", BlockedAt: time.Now().UTC(), RecoveryEligible: true,
	}
	return true
}

// RecoverTransientHeadWatermark attempts the only supported in-process
// authority recovery. The write lock keeps every mutation blocked throughout
// the proof. Success requires intact content, the exact authority epoch, a
// head no older than the latch's recovery floor, and a successful synchronous
// persistence of the current head through CommitObserver. A successful proof
// reports a Ready health to the configured HealthObserver.
func (s *Store) RecoverTransientHeadWatermark(ctx context.Context) (bool, error) {
	if s == nil {
		return false, ErrRecoveryNotEligible
	}
	recovered, err := s.recoverTransientHeadWatermarkLocked(ctx)
	if recovered {
		s.notifyHealth(Health{Ready: true}, nil)
	}
	return recovered, err
}

func (s *Store) recoverTransientHeadWatermarkLocked(ctx context.Context) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	health := s.Health()
	if health.Ready {
		return false, nil
	}
	if health.Code != "head_watermark" || !health.RecoveryEligible || s.commitObserver == nil {
		return false, ErrRecoveryNotEligible
	}

	check := s.checkIntegrity
	if check == nil {
		check = func(ctx context.Context) (IntegrityReport, error) { return checkIntegrityDB(ctx, s.db) }
	}
	report, err := check(ctx)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			if _, critical := criticalSQLiteCode(err); critical {
				s.disableTransientRecoveryForCritical(err)
			} else {
				s.disableTransientRecovery("integrity")
			}
		}
		return false, fmt.Errorf("verify authority integrity for recovery: %w", err)
	}
	if !report.OK() {
		s.disableTransientRecovery("corrupt")
		return false, integrityFailure(report)
	}

	head, err := s.readCommittedHead(ctx)
	if err != nil {
		s.disableTransientRecoveryForCritical(err)
		return false, fmt.Errorf("read authority head for recovery: %w", err)
	}
	s.healthMu.RLock()
	minHead := s.recoveryMinimumHead
	s.healthMu.RUnlock()
	if err := requireMinimumHead(head, minHead); err != nil {
		s.disableTransientRecovery("rollback")
		return false, err
	}
	if err := s.commitObserver(head); err != nil {
		// Persistence is still uncertain. Keep the narrow latch eligible so a
		// later background proof can retry, but never reopen mutations now.
		return false, fmt.Errorf("persist recovered authority head: %w", err)
	}

	s.healthMu.Lock()
	if !s.health.Ready && s.health.Code == "head_watermark" && s.health.RecoveryEligible {
		s.health = Health{Ready: true}
		s.recoveryMinimumHead = AuthorityHead{}
		s.lastObservedHead = head
		s.healthMu.Unlock()
		return true, nil
	}
	s.healthMu.Unlock()
	return false, ErrRecoveryNotEligible
}

func (s *Store) disableTransientRecoveryForCritical(err error) {
	if code, critical := criticalSQLiteCode(err); critical {
		s.disableTransientRecovery(code)
	}
}

func (s *Store) disableTransientRecovery(code string) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.health.Ready {
		return
	}
	if strings.TrimSpace(code) != "" {
		s.health.Code = code
	}
	s.health.RecoveryEligible = false
	s.recoveryMinimumHead = AuthorityHead{}
}

func criticalSQLiteCode(err error) (string, bool) {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return "", false
	}
	switch sqliteErr.Code() & 0xff {
	case 5:
		return "busy", true
	case 8:
		return "readonly", true
	case 10:
		return "ioerr", true
	case 11, 26:
		return "corrupt", true
	case 13:
		return "full", true
	default:
		return "", false
	}
}

// IsDiskFull reports whether err comes from a file system without room, as the
// operating system reports it or as SQLite does, whose error wraps no errno.
func IsDiskFull(err error) bool {
	code, _ := criticalSQLiteCode(err)
	return code == "full" || errors.Is(err, syscall.ENOSPC)
}

func advanceHeadTx(ctx context.Context, tx *sql.Tx, lastEventSeq int64, now time.Time) (AuthorityHead, error) {
	var h AuthorityHead
	err := tx.QueryRowContext(ctx, `UPDATE store_meta
SET head_generation=head_generation+1,
    last_event_seq=CASE WHEN last_event_seq < ? THEN ? ELSE last_event_seq END,
    updated_at=?
WHERE singleton=1
RETURNING authority_epoch, head_generation, last_event_seq, signer_generation`,
		lastEventSeq, lastEventSeq, formatTime(now)).Scan(&h.AuthorityEpoch, &h.HeadGeneration, &h.LastEventSeq, &h.SignerGeneration)
	return h, err
}

// AdvanceSignerGeneration atomically advances the preview-token signer
// generation from expected to a larger next value and advances the authority
// head. A concurrent or stale expected value returns errAuthorityMismatch.
func (s *Store) AdvanceSignerGeneration(ctx context.Context, expected, next int64) (AuthorityHead, error) {
	if expected < 1 || next <= expected {
		return AuthorityHead{}, errorsf("signer generation must increase")
	}
	var head AuthorityHead
	err := s.criticalMutation(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		result, err := tx.ExecContext(ctx, `UPDATE store_meta
SET signer_generation=?, head_generation=head_generation+1, updated_at=?
WHERE singleton=1 AND signer_generation=?`, next, formatTime(now), expected)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return errAuthorityMismatch
		}
		head, err = readAuthorityHead(ctx, tx)
		return err
	})
	return head, err
}

// Checkpoint quiesces in-process writers and fully checkpoints/truncates the
// WAL. A busy result is explicit; callers must not publish a cutover snapshot.
func (s *Store) Checkpoint(ctx context.Context) (CheckpointResult, error) {
	result, notice, err := s.checkpointLocked(ctx)
	s.notifyLatch(notice)
	return result, err
}

func (s *Store) checkpointLocked(ctx context.Context) (CheckpointResult, *latchNotice, error) {
	// Refuse before queueing behind a recovery proof; see criticalMutationLocked.
	if !s.Health().Ready {
		return CheckpointResult{}, nil, ErrBlocked
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.Health().Ready {
		return CheckpointResult{}, nil, ErrBlocked
	}
	var result CheckpointResult
	err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&result.Busy, &result.LogFrames, &result.CheckpointedFrames)
	if err != nil {
		err = fmt.Errorf("checkpoint authority WAL: %w", err)
		return CheckpointResult{}, s.latchNoticeFor(s.latchCritical(err), err), err
	}
	if result.Busy != 0 {
		return result, nil, errCheckpointBusy
	}
	if err := enforcePrivateModes(s.path); err != nil {
		return result, nil, err
	}
	return result, nil, nil
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) }
