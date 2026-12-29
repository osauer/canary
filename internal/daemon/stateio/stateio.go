// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package stateio holds leaf persistence, scope, strict-JSON, fingerprint,
// random-id and NY-session helpers shared across internal/daemon and its subpackages.
package stateio

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// DaemonStateScope is the global scope key for daemon-wide state documents.
const DaemonStateScope = "daemon"

// EndOfTime is later than any time JSON can hold. A loader that drops entries
// from the future validates the whole document against it first, so an entry
// that is broken as well is still refused.
var EndOfTime = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)

// Shared corestore state kinds and event constants.
const (
	StateKindRiskCapital  = "risk_capital"
	CoreEventCapital      = "capital_event"
	CoreEventRiskPolicy   = "risk_policy_event"
	CoreEventActionRecord = "record"
	CoreEventOriginDaemon = "daemon_internal"
)

// DefaultTradingStatePath resolves a filename inside the user's ibkr XDG state dir.
func DefaultTradingStatePath(filename string) (string, error) {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return filepath.Join(v, "ibkr", filename), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".local", "state", "ibkr", filename), nil
}

// CoreEventKey builds a deterministic, time-ordered idempotency key for a corestore event.
func CoreEventKey(prefix string, at time.Time, payload []byte, ordinal int) string {
	digest := sha256.Sum256(payload)
	return fmt.Sprintf("%s:%020d:%06d:%s", prefix, at.UTC().UnixNano(), ordinal, hex.EncodeToString(digest[:8]))
}

// CoreStoreEventKey builds the next corestore event key using the authority head sequence.
func CoreStoreEventKey(ctx context.Context, core *corestore.Store, prefix string, at time.Time, payload []byte, offset int) (string, error) {
	head, err := core.AuthorityHead(ctx)
	if err != nil {
		return "", err
	}
	return CoreEventKey(prefix, at, payload, int(head.LastEventSeq)+offset+1), nil
}

// RandomTokenID returns 16 random bytes as base64url. It never starts with a
// dash: IDs travel as bare command-line arguments, where a leading dash reads
// as a flag and the record it names could not be cancelled.
func RandomTokenID() (string, error) {
	for {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("generate order preview token id: %w", err)
		}
		if id := base64.RawURLEncoding.EncodeToString(b[:]); id[0] != '-' {
			return id, nil
		}
	}
}

// MarketAuthorityWriteAttempts caps optimistic CAS retries on market state documents.
const MarketAuthorityWriteAttempts = 4

// BrokerScope is the identity scoped state binds to. A zero Kind means IBKR,
// so records written before a second broker keep their exact bytes, and every
// comparison normalises it.
type BrokerScope struct {
	Kind    broker.Kind
	Account string
	Mode    string
}

// BrokerField is what a record body stores in its omitempty broker field:
// empty for IBKR, and the kind string for any other broker.
func (s BrokerScope) BrokerField() string {
	if s.Kind.Normalized() == broker.KindIBKR {
		return ""
	}
	return s.Kind.String()
}

// KeyAccount is the account as a persisted key or fingerprint names it: IBKR's
// bare, and any other broker's prefixed with its kind.
func (s BrokerScope) KeyAccount() string {
	if field := s.BrokerField(); field != "" {
		return field + ":" + s.Account
	}
	return s.Account
}

// Concrete reports whether the scope names one concrete account with a known
// paper/live mode — the only identity scoped trading state may bind to.
func (s BrokerScope) Concrete() bool {
	if !BrokerScopeAccountConcrete(s.Account) {
		return false
	}
	switch s.Mode {
	case rpc.AccountModePaper, rpc.AccountModeLive:
		return true
	default:
		return false
	}
}

// Same reports whether two scopes identify the same broker, account, and mode.
func (s BrokerScope) Same(other BrokerScope) bool {
	return s.Kind.Normalized() == other.Kind.Normalized() &&
		strings.EqualFold(strings.TrimSpace(s.Account), strings.TrimSpace(other.Account)) &&
		strings.EqualFold(strings.TrimSpace(s.Mode), strings.TrimSpace(other.Mode))
}

// IsUnfiltered reports whether neither account nor mode is constrained.
func (s BrokerScope) IsUnfiltered() bool {
	return strings.TrimSpace(s.Account) == "" && strings.TrimSpace(s.Mode) == ""
}

// AccountMatches reports whether rowAccount satisfies the scope's account filter.
func (s BrokerScope) AccountMatches(rowAccount string) bool {
	if s.IsUnfiltered() {
		return true
	}
	if !BrokerScopeAccountConcrete(s.Account) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(rowAccount), s.Account)
}

// RecordScope rebuilds a scope from a record body's broker, account and mode.
func RecordScope(kind, account, mode string) BrokerScope {
	return BrokerScope{Kind: broker.Kind(kind), Account: account, Mode: mode}
}

// ScopeFromKeyAccount rebuilds a scope from a key's account field.
func ScopeFromKeyAccount(field, mode string) BrokerScope {
	if kind, account, found := strings.Cut(field, ":"); found && broker.Kind(kind).Valid() {
		return BrokerScope{Kind: broker.Kind(kind), Account: account, Mode: mode}
	}
	return BrokerScope{Account: field, Mode: mode}
}

// ScopeOfSeam converts a broker.Scope into a BrokerScope, keeping IBKR's zero Kind.
func ScopeOfSeam(scope broker.Scope) BrokerScope {
	out := BrokerScope{Account: scope.Account, Mode: scope.Mode}
	if scope.Kind.Normalized() != broker.KindIBKR {
		out.Kind = scope.Kind
	}
	return out
}

// BrokerScopeAccountConcrete reports whether account names one single concrete account.
func BrokerScopeAccountConcrete(account string) bool {
	account = strings.TrimSpace(account)
	if account == "" || strings.EqualFold(account, "All") {
		return false
	}
	return !strings.ContainsAny(account, ", \t")
}

// BrokerScopedModeMatches reports whether rowMode satisfies scopeMode.
func BrokerScopedModeMatches(rowMode, scopeMode string) bool {
	scopeMode = strings.TrimSpace(scopeMode)
	if scopeMode == "" || scopeMode == rpc.AccountModeUnknown {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(rowMode), scopeMode)
}

// EnsurePrivateStateDir creates path's parent directory with mode 0700.
func EnsurePrivateStateDir(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	return nil
}

// WritePrivateStateAtomic writes data to path atomically with mode 0600.
func WritePrivateStateAtomic(path string, data []byte) error {
	return writePrivateState(path, data, nil)
}

// writeSyncedPrivateStateAtomic writes data to path atomically with mode 0600,
// ordering its bytes on the drive before the rename. The caller must sync the
// directory, which is what makes both durable.
func writeSyncedPrivateStateAtomic(path string, data []byte) error {
	return writePrivateState(path, data, orderBeforeRename)
}

// WriteDurablePrivateFile writes data to path atomically with mode 0600 and
// returns once a power loss can no longer cut the file short or lose its
// name: the file is synced before the rename and its directory after it.
func WriteDurablePrivateFile(path string, data []byte) error {
	if err := writePrivateState(path, data, (*os.File).Sync); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open directory of %s: %w", path, err)
	}
	err = dir.Sync()
	if closeErr := dir.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("sync directory of %s: %w", path, err)
	}
	return nil
}

// writePrivateState writes data beside path and renames it into place, after
// beforeRename, when given, has run on the written file.
func writePrivateState(path string, data []byte, beforeRename func(*os.File) error) error {
	if err := EnsurePrivateStateDir(path); err != nil {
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
	if beforeRename != nil {
		if err := beforeRename(tmp); err != nil {
			return fmt.Errorf("sync temp: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	return nil
}

// ExpandUserPath expands a leading ~ or ~/ to the current user's home directory.
func ExpandUserPath(path string) string {
	if path == "" || path[0] != '~' {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

// DecodeStrictJSON decodes a single JSON value from raw, rejecting unknown fields
// and trailing tokens.
func DecodeStrictJSON(raw []byte, value any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

// OpaqueIdentity returns a domain-separated sha256:<hex> identifier.
func OpaqueIdentity(domain string, values ...string) string {
	h := sha256.New()
	h.Write([]byte(strings.TrimSpace(domain)))
	for _, value := range values {
		h.Write([]byte{0})
		h.Write([]byte(strings.TrimSpace(value)))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// ValidSHA256Fingerprint reports whether value is lowercase "sha256:" + 64 hex chars.
func ValidSHA256Fingerprint(value string) bool {
	if len(value) != len("sha256:")+sha256.Size*2 || !strings.HasPrefix(value, "sha256:") {
		return false
	}
	for _, char := range value[len("sha256:"):] {
		if !(char >= '0' && char <= '9') && !(char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

// NYSessionKey returns the YYYY-MM-DD date string for now in America/New_York.
func NYSessionKey(now time.Time) string {
	return now.In(marketcal.NewYork()).Format("2006-01-02")
}

// LoadMarketState reads a state document's JSON payload from daemon.db.
func LoadMarketState(store *corestore.Store, scopeKey, kind string) ([]byte, bool, error) {
	if store == nil {
		return nil, false, errors.New("market observation authority is not attached")
	}
	doc, ok, err := store.GetStateDocument(context.Background(), scopeKey, kind)
	if err != nil || !ok {
		return nil, ok, err
	}
	return append([]byte(nil), doc.JSON...), true, nil
}

// SaveMarketState publishes an observation's JSON payload via optimistic CAS.
func SaveMarketState(store *corestore.Store, scopeKey, stateKind string, input corestore.ObservationInput) error {
	return SaveMarketStateContext(context.Background(), store, scopeKey, stateKind, input)
}

// SaveMarketStateContext publishes an observation's JSON payload with ctx via optimistic CAS.
// The time of the observation paces a kind that has a pace.
func SaveMarketStateContext(ctx context.Context, store *corestore.Store, scopeKey, stateKind string, input corestore.ObservationInput) error {
	if store == nil {
		return errors.New("market observation authority is not attached")
	}
	return SaveMarketDocumentAt(ctx, store, input.ObservedAt, scopeKey, stateKind, input.Payload)
}

// SaveMarketDocument saves payload over whatever revision is stored, under the
// save rule of a stateKind without a pace.
func SaveMarketDocument(ctx context.Context, store *corestore.Store, scopeKey, stateKind string, payload []byte) error {
	return SaveMarketDocumentAt(ctx, store, time.Time{}, scopeKey, stateKind, payload)
}

// SaveMarketDocumentAt is SaveMarketDocument at the caller's present, which
// paces the saves of a kind that has a pace.
func SaveMarketDocumentAt(ctx context.Context, store *corestore.Store, at time.Time, scopeKey, stateKind string, payload []byte) error {
	if store == nil {
		return errors.New("market observation authority is not attached")
	}
	for range MarketAuthorityWriteAttempts {
		revision, _, _, err := store.StateDocumentDigest(ctx, scopeKey, stateKind)
		if err != nil {
			return err
		}
		_, err = store.SaveStateDocument(ctx, at, corestore.StateDocumentCAS{
			ScopeKey:         scopeKey,
			Kind:             stateKind,
			ExpectedRevision: revision,
			JSON:             payload,
		})
		if !errors.Is(err, corestore.ErrRevisionConflict) {
			return err
		}
	}
	return fmt.Errorf("save market document %s/%s: %w after %d attempts", scopeKey, stateKind, corestore.ErrRevisionConflict, MarketAuthorityWriteAttempts)
}

// AccountMode is the mode an account trades in: paper or live.
//
// A concrete broker account determines mode; port conventions are only a
// display fallback before identity arrives, never trading authorization.
func AccountMode(port int, account string) string {
	account = strings.TrimSpace(account)
	if BrokerScopeAccountConcrete(account) {
		if strings.HasPrefix(strings.ToUpper(account), "DU") {
			return rpc.AccountModePaper
		}
		return rpc.AccountModeLive
	}
	switch port {
	case 4002, 7497:
		return rpc.AccountModePaper
	case 4001, 7496:
		return rpc.AccountModeLive
	default:
		return rpc.AccountModeUnknown
	}
}

// LoadAllEvents reads every daemon event of one type, oldest first.
func LoadAllEvents(ctx context.Context, core *corestore.Store, eventType string) ([]corestore.EventRecord, error) {
	var out []corestore.EventRecord
	if err := EachEventPage(ctx, core, eventType, EventPageSize, func(page []corestore.EventRecord) {
		out = append(out, page...)
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// EventPageSize is the store's largest event page. Each page sorts the
// scope's events again, so smaller pages cost more than they save.
const EventPageSize = 10000

// EachEventPage reads every daemon event of one type, oldest first, and
// hands visit one page at a time.
func EachEventPage(ctx context.Context, core *corestore.Store, eventType string, size int, visit func([]corestore.EventRecord)) error {
	var after int64
	for {
		page, err := core.LoadEvents(ctx, corestore.EventQuery{
			ScopeKey: DaemonStateScope, Type: eventType, AfterEventSeq: after, Limit: size,
		})
		if err != nil {
			return err
		}
		visit(page)
		if len(page) < size {
			return nil
		}
		after = page[len(page)-1].EventSeq
	}
}
