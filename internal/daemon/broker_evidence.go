package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/osauer/canary/v3/internal/broker"
	"github.com/osauer/canary/v3/internal/daemon/corestore"
	"github.com/osauer/canary/v3/internal/dial"
	"github.com/osauer/canary/v3/internal/rpc"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// daemonBrokerEvidenceBinding joins daemon connector publication authority to
// the Connector's exact socket/order/portfolio frontiers. It is process-local
// evidence for one final commit, never a durable identity or broker-write
// authorization.
type daemonBrokerEvidenceBinding struct {
	scope          brokerStateScope
	connector      *ibkrlib.Connector
	connectorEpoch uint64
	broker         ibkrlib.BrokerEvidenceBinding
}

// withStableBrokerEvidence linearizes a derived-state commit against socket
// replacement, order callbacks, and structural portfolio changes. Connector
// publication participates in the same barrier, so s.mu is needed only for a
// short identity check and is never held across SQLite/composer work. False
// with nil error means the captured evidence drifted and commit was not called.
func (s *Server) withStableBrokerEvidence(binding daemonBrokerEvidenceBinding, commit func() error) (bool, error) {
	if s != nil && s.stableBrokerEvidenceForTest != nil {
		return s.stableBrokerEvidenceForTest(binding, commit)
	}
	if s == nil || binding.connector == nil || commit == nil || !brokerScopeConcrete(binding.scope) {
		return false, nil
	}
	var commitErr error
	committed := binding.connector.WithStableBrokerEvidence(binding.broker, func() bool {
		s.mu.Lock()
		if s.connector != binding.connector || s.connectorEpoch != binding.connectorEpoch {
			s.mu.Unlock()
			return false
		}
		ep := s.endpoint
		configuredAccount := ""
		port := ep.Port
		if s.cfg != nil {
			configuredAccount = s.cfg.Gateway.Account
			if port == 0 && s.cfg.Gateway.Port != nil {
				port = *s.cfg.Gateway.Port
			}
		}
		currentScope := brokerStateScopeFromSnapshot(configuredAccount, ep.Account, port, binding.connector.AccountID())
		if !sameBrokerScope(binding.scope, currentScope) {
			s.mu.Unlock()
			return false
		}
		s.mu.Unlock()
		commitErr = commit()
		return commitErr == nil
	})
	return committed, commitErr
}

// withCheckedBrokerEvidence commits derived alert state (an alert-registry
// observation and what publishes with it) judged on binding's evidence
// without holding the broker evidence barrier while the commit runs.
//
// What it guarantees, as withStableBrokerEvidence did for these commits:
//   - commit runs only if, at one instant, the check under the barrier's
//     write side, the session, the order-callback frontier, the portfolio
//     projection and the daemon's connector identity were exactly those the
//     judgment was read from: an alert is never judged on evidence that
//     changed underneath it;
//   - evidence-bound alert commits run one at a time (alertEvidenceMu), each
//     checking after the one before it finished, so they reach the registry
//     in evidence order and a judgment of older evidence never lands after
//     one of newer evidence.
//
// What it no longer does: hold the reader while the commit waits for the
// alert producer and writes the store. On 2026-11-24 that hold reached
// 19.5 s, and every order, error, notice and account frame on the socket
// waited behind it. Worst case now: a frame accepted between the check and
// the durable write is newer than the judgment being written, and the
// registry shows the judgment of the evidence before it until the next
// observation of that source (its 30 s cadence, or the drop-and-retry
// rebuild) replaces it, the same lag a frame arriving just after the write
// always had. Readers of a registry row never treated it as current with
// the broker at the moment it became durable; the rulebook cache keeps the
// binding it was judged on and is served only while that binding is current.
// The reader still shares the store's single writer with the commit: an
// order frame's own journal append can wait for one write in flight.
//
// Lock order: alertEvidenceMu, then briefly the Connector barriers and s.mu
// (withStableBrokerEvidence), then the alert producer and the store inside
// commit. Nothing that holds a barrier or the producer takes alertEvidenceMu.
func (s *Server) withCheckedBrokerEvidence(binding daemonBrokerEvidenceBinding, commit func() error) (bool, error) {
	return s.withCheckedEvidence(binding, nil, -1, commit)
}

// withCheckedBrokerAndOrderEvidence is withCheckedBrokerEvidence that also
// checks the exact local order-event head Protection or Order Integrity was
// derived from, under the journal's evidence lock and only for that check.
// The journal check follows the broker check; both frontiers only advance, so
// a head unchanged at the later check was unchanged at the earlier one, and
// the broker check is the instant both held. False with nil error means
// either frontier drifted and commit was not called.
func (s *Server) withCheckedBrokerAndOrderEvidence(binding daemonBrokerEvidenceBinding, orderJournal *orderJournalStore, expectedOrderHead int64, commit func() error) (bool, error) {
	if s == nil || orderJournal == nil || orderJournal != s.orderJournal || expectedOrderHead < 0 || commit == nil {
		return false, nil
	}
	return s.withCheckedEvidence(binding, orderJournal, expectedOrderHead, commit)
}

func (s *Server) withCheckedEvidence(binding daemonBrokerEvidenceBinding, orderJournal *orderJournalStore, expectedOrderHead int64, commit func() error) (bool, error) {
	if s != nil && s.stableBrokerEvidenceForTest != nil {
		return s.stableBrokerEvidenceForTest(binding, commit)
	}
	if s == nil || commit == nil {
		return false, nil
	}
	s.alertEvidenceMu.Lock()
	defer s.alertEvidenceMu.Unlock()
	current, err := s.withStableBrokerEvidence(binding, func() error { return nil })
	if err != nil || !current {
		return false, err
	}
	if orderJournal != nil {
		if current, err = orderJournal.WithStableAuthorityHead(expectedOrderHead, func() error { return nil }); err != nil || !current {
			return false, err
		}
	}
	return true, commit()
}

// withConnectorEvidencePublication changes the daemon's connector identity
// while both the outgoing and incoming Connector barriers participate. The
// caller supplies the exact expected current pointer; false means another
// lifecycle transition won the race and no mutation ran. mutateLocked runs
// under s.mu and must not call Connector methods.
func (s *Server) withConnectorEvidencePublication(expected, next *ibkrlib.Connector, mutateLocked func()) bool {
	if s == nil || mutateLocked == nil {
		return false
	}
	applied := false
	wrapped := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.connector == expected {
			mutateLocked()
			applied = true
		}
	}
	if expected != nil {
		expected.WithBrokerEvidenceMutation(func() {
			if next != nil && next != expected {
				next.WithBrokerEvidenceMutation(wrapped)
				return
			}
			wrapped()
		})
	} else if next != nil {
		next.WithBrokerEvidenceMutation(wrapped)
	} else {
		wrapped()
	}
	return applied
}

const authorityWatermarkVersion = 1

type authorityWatermarkFile struct {
	Version int                     `json:"version"`
	Head    corestore.AuthorityHead `json:"head"`
}

func loadAuthorityWatermark(path string) (*corestore.AuthorityHead, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("authority watermark path is empty")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect authority watermark: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("authority watermark must be a regular private file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read authority watermark: %w", err)
	}
	var file authorityWatermarkFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("decode authority watermark: %w", err)
	}
	if file.Version != authorityWatermarkVersion || strings.TrimSpace(file.Head.AuthorityEpoch) == "" || file.Head.HeadGeneration < 0 || file.Head.LastEventSeq < 0 || file.Head.SignerGeneration < 1 {
		return nil, fmt.Errorf("authority watermark is invalid")
	}
	return &file.Head, nil
}

func writeAuthorityWatermark(path string, head corestore.AuthorityHead) error {
	if strings.TrimSpace(head.AuthorityEpoch) == "" || head.HeadGeneration < 0 || head.LastEventSeq < 0 || head.SignerGeneration < 1 {
		return fmt.Errorf("refuse invalid authority watermark")
	}
	raw, err := json.Marshal(authorityWatermarkFile{Version: authorityWatermarkVersion, Head: head})
	if err != nil {
		return fmt.Errorf("encode authority watermark: %w", err)
	}
	encoded := append(raw, '\n')
	// A maintenance-only schema upgrade can publish a new physical database
	// without changing the authority head. Preserve the already-durable
	// watermark byte-for-byte in that case rather than physically re-stamping
	// identical authority.
	unchanged := false
	if info, statErr := os.Lstat(path); statErr == nil &&
		info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() &&
		info.Mode().Perm()&0o077 == 0 {
		if existing, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(existing, encoded) {
			unchanged = true
		}
	}
	if !unchanged {
		// The content is synced before the rename publishes it. Synced only
		// after the rename, a crash between the two could leave the name on
		// an empty or partial file, and the next open fails closed on it.
		if err := writeSyncedPrivateStateAtomic(path, encoded); err != nil {
			return fmt.Errorf("write authority watermark: %w", err)
		}
	} else {
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("open authority watermark for sync: %w", err)
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("sync authority watermark: %w", err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("close authority watermark: %w", err)
		}
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open authority watermark directory: %w", err)
	}
	if err := dir.Sync(); err != nil {
		_ = dir.Close()
		return fmt.Errorf("sync authority watermark directory: %w", err)
	}
	if err := dir.Close(); err != nil {
		return fmt.Errorf("close authority watermark directory: %w", err)
	}
	return nil
}

// brokerStateScope is the identity scoped state binds to. A zero Kind means
// IBKR, so a record written before the second broker keeps its meaning, and
// every comparison normalises it.
type brokerStateScope struct {
	Kind    broker.Kind
	Account string
	Mode    string
}

// brokerField is what a record body stores in its omitempty broker field: nothing
// for IBKR, so its bytes never change, and the kind for any other broker.
func (s brokerStateScope) brokerField() string {
	if s.Kind.Normalized() == broker.KindIBKR {
		return ""
	}
	return s.Kind.String()
}

// keyAccount is the account as a persisted key or fingerprint names it: IBKR's
// bare, so its bytes never change, and any other broker's behind its kind, inside
// the account field and never in front of a family prefix, because readers parse
// by prefix first. An IBKR account never contains a colon.
func (s brokerStateScope) keyAccount() string {
	if field := s.brokerField(); field != "" {
		return field + ":" + s.Account
	}
	return s.Account
}

// recordScope rebuilds a scope from a record body's broker, account and mode. An
// IBKR body names no broker, and the zero kind reads as IBKR.
func recordScope(kind, account, mode string) brokerStateScope {
	return brokerStateScope{Kind: broker.Kind(kind), Account: account, Mode: mode}
}

// scopeFromKeyAccount rebuilds a scope from a key's account field: the field is
// cut at its first colon when what precedes it is a broker this build knows.
func scopeFromKeyAccount(field, mode string) brokerStateScope {
	if kind, account, found := strings.Cut(field, ":"); found && broker.Kind(kind).Valid() {
		return brokerStateScope{Kind: broker.Kind(kind), Account: account, Mode: mode}
	}
	return brokerStateScope{Account: field, Mode: mode}
}

// statusMode is the account mode a trading status carries: IBKR's derived from
// its port and account, any other broker's as the session reported it.
func statusMode(status rpc.TradingStatus) string {
	if status.Broker != "" {
		return status.AccountMode
	}
	return accountModeForStatus(status.GatewayPort, status.Account)
}

func (s *Server) currentBrokerStateScope() brokerStateScope {
	if s == nil {
		return brokerStateScope{}
	}
	return scopeOfSeam(s.scopeSource().Scope())
}

// scopeOfSeam reads the seam's scope; IBKR keeps its zero kind.
func scopeOfSeam(scope broker.Scope) brokerStateScope {
	out := brokerStateScope{Account: scope.Account, Mode: scope.Mode}
	if scope.Kind.Normalized() != broker.KindIBKR {
		out.Kind = scope.Kind
	}
	return out
}

// scopeSource is the daemon's one source of its scope: the broker instance's.
func (s *Server) scopeSource() broker.Scoper {
	if s.opend != nil {
		return s.opend
	}
	return ibkrScope{s}
}

// scopeFromSnapshot is the scope a caller's own snapshot of the IBKR identity
// yields, or the broker instance's under any other broker, which has no such
// snapshot to read.
func (s *Server) scopeFromSnapshot(configuredAccount, endpointAccount string, port int, connectedAccount string) brokerStateScope {
	if s != nil && s.opend != nil {
		return scopeOfSeam(s.opend.Scope())
	}
	return brokerStateScopeFromSnapshot(configuredAccount, endpointAccount, port, connectedAccount)
}

// ibkrScope is the IBKR broker's scope: it outlives every connector, because a
// rebuilt connector invalidates a session binding and never the identity.
type ibkrScope struct{ s *Server }

// Scope reads the configured pin, the endpoint and the connected account.
func (i ibkrScope) Scope() broker.Scope {
	s := i.s
	s.mu.Lock()
	ep := s.endpoint
	c := s.connector
	s.mu.Unlock()

	configuredAccount := ""
	if s.cfg != nil {
		configuredAccount = s.cfg.Gateway.Account
	}
	connectedAccount := ""
	if c != nil {
		connectedAccount = c.AccountID()
	}
	port := ep.Port
	if port == 0 && s.cfg != nil && s.cfg.Gateway.Port != nil {
		port = *s.cfg.Gateway.Port
	}
	scope := brokerStateScopeFromSnapshot(configuredAccount, ep.Account, port, connectedAccount)
	return broker.Scope{Kind: broker.KindIBKR, Account: scope.Account, Mode: scope.Mode}
}

func brokerStateScopeFromSnapshot(configuredAccount, endpointAccount string, port int, connectedAccount string) brokerStateScope {
	account := strings.TrimSpace(configuredAccount)
	if account == "" {
		account = strings.TrimSpace(endpointAccount)
	}
	if !brokerScopeAccountConcrete(account) {
		if connected := strings.TrimSpace(connectedAccount); brokerScopeAccountConcrete(connected) {
			account = connected
		}
	}
	return brokerStateScope{
		Account: account,
		Mode:    accountModeForStatus(port, account),
	}
}

func brokerScopeAccountConcrete(account string) bool {
	account = strings.TrimSpace(account)
	if account == "" || strings.EqualFold(account, "All") {
		return false
	}
	// A managedAccounts frame can carry several accounts (comma-separated)
	// for multi-account logins. That is a session aggregate, not a single
	// account identity — anything that does not trim to one token is
	// non-concrete and scoped state fails closed.
	return !strings.ContainsAny(account, ", \t")
}

// brokerScopeConcrete reports whether the scope names one concrete account
// with a known paper/live mode — the only identity scoped trading state may
// bind to.
func brokerScopeConcrete(scope brokerStateScope) bool {
	if !brokerScopeAccountConcrete(scope.Account) {
		return false
	}
	switch scope.Mode {
	case rpc.AccountModePaper, rpc.AccountModeLive:
		return true
	default:
		return false
	}
}

func sameBrokerScope(a, b brokerStateScope) bool {
	return a.Kind.Normalized() == b.Kind.Normalized() && strings.EqualFold(strings.TrimSpace(a.Account), strings.TrimSpace(b.Account)) &&
		strings.EqualFold(strings.TrimSpace(a.Mode), strings.TrimSpace(b.Mode))
}

func brokerScopedModeMatches(rowMode, scopeMode string) bool {
	scopeMode = strings.TrimSpace(scopeMode)
	if scopeMode == "" || scopeMode == rpc.AccountModeUnknown {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(rowMode), scopeMode)
}

func brokerScopeIsUnfiltered(scope brokerStateScope) bool {
	return strings.TrimSpace(scope.Account) == "" && strings.TrimSpace(scope.Mode) == ""
}

func brokerScopedAccountMatches(rowAccount string, scope brokerStateScope) bool {
	if brokerScopeIsUnfiltered(scope) {
		return true
	}
	if !brokerScopeAccountConcrete(scope.Account) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(rowAccount), scope.Account)
}

func orderViewMatchesBrokerScope(view rpc.OrderView, scope brokerStateScope) bool {
	return brokerScopedAccountMatches(view.Account, scope) &&
		brokerScopedModeMatches(view.Mode, scope.Mode)
}

func defaultTradingStatePath(filename string) (string, error) {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "ibkr", filename), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".local", "state", "ibkr", filename), nil
}

// defaultDaemonDatabasePath delegates to dial so the CLI, which sizes this
// file to budget how long it waits for the daemon to publish its socket,
// cannot drift from where the daemon actually opens it.
func defaultDaemonDatabasePath() (string, error) {
	return dial.DefaultAuthorityPath()
}

func ensurePrivateStateDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	return nil
}

func writePrivateStateAtomic(path string, data []byte) error {
	if err := ensurePrivateStateDir(path); err != nil {
		return err
	}
	base := filepath.Base(path)
	tmp, err := os.CreateTemp(filepath.Dir(path), base+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

// writeSyncedPrivateStateAtomic is writePrivateStateAtomic with the temporary
// file synced before the rename, for files a crash must never leave torn. The
// caller syncs the directory.
func writeSyncedPrivateStateAtomic(path string, data []byte) error {
	if err := ensurePrivateStateDir(path); err != nil {
		return err
	}
	base := filepath.Base(path)
	tmp, err := os.CreateTemp(filepath.Dir(path), base+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

// ErrPersistenceInUse means another process owns the daemon state database.
// It is deliberately distinct from ErrAlreadyRunning: two daemons using
// different socket paths must still fail visibly when they resolve to the same
// daemon.db.
var ErrPersistenceInUse = errors.New("another Canary daemon owns the daemon state database")

// persistenceLock serializes every daemon that resolves to one authoritative
// state database. Unlike the socket-specific instance pidfile, this lock file
// is never removed: unlinking a flock file after unlock permits an inode race
// in which two later processes can each lock a different file at the same
// pathname.
type persistenceLock struct {
	path string
	f    *os.File
}

func acquirePersistenceLock(databasePath string) (*persistenceLock, error) {
	if databasePath == "" {
		return nil, errors.New("daemon database path is required")
	}
	path := databasePath + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir persistence lock dir: %w", err)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("persistence lock must not be a symbolic link: %s", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect persistence lock: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open persistence lock: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("secure persistence lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrPersistenceInUse
		}
		return nil, fmt.Errorf("flock persistence lock: %w", err)
	}
	if err := f.Truncate(0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("truncate persistence lock: %w", err)
	}
	if _, err := f.WriteString(strconv.Itoa(os.Getpid()) + "\n"); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("write persistence lock pid: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("sync persistence lock: %w", err)
	}
	return &persistenceLock{path: path, f: f}, nil
}

// Release unlocks and closes the lock. The stable lock pathname remains.
func (l *persistenceLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// ErrTradingDisabled is returned when the local order-entry gate is closed or
// an order-write handler is intentionally unavailable. The dispatcher returns
// this as CodeTradingDisabled rather than unknown_method so clients get a
// clear safety refusal instead of a method-typo guess.
var ErrTradingDisabled = errors.New("trading disabled")

// ErrAlreadyRunning means another Canary daemon holds the instance lock for this
// socket path. Callers (cmd/canaryd) treat this as an expected, non-fatal
// condition: a duplicate start, exit cleanly.
var ErrAlreadyRunning = errors.New("another Canary daemon holds the instance lock")

// instanceLock is a flock-backed pidfile. Lifetime is bound to the daemon
// process; on Stop() we release the flock and remove the pidfile.
type instanceLock struct {
	path string
	f    *os.File
}

// acquireInstanceLock takes a non-blocking exclusive flock on
// <socketDir>/ibkr.lock and writes the current PID. Returns
// ErrAlreadyRunning if the lock is contended.
func acquireInstanceLock(socketPath string) (*instanceLock, error) {
	path := dial.LockPath(socketPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir lock dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("flock: %w", err)
	}
	if err := f.Truncate(0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("truncate lock file: %w", err)
	}
	if _, err := f.WriteString(strconv.Itoa(os.Getpid()) + "\n"); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("write pid: %w", err)
	}
	return &instanceLock{path: path, f: f}, nil
}

// TryInstanceLock takes the daemon's instance lock for a tool that writes
// the policy files out of process (`canary policy ensure --apply-plan`), so
// such a write never races a running daemon's reread of a file or a save
// from Desk (design 2026-10-07 §7.2); release gives it back.
// ErrAlreadyRunning says a daemon holds it.
func TryInstanceLock(socketPath string) (release func(), err error) {
	l, err := acquireInstanceLock(socketPath)
	if err != nil {
		return nil, err
	}
	return l.Release, nil
}

// Release unlocks the flock, closes the file, and removes the pidfile.
// Safe to call multiple times.
func (l *instanceLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	_ = os.Remove(l.path)
	l.f = nil
}
