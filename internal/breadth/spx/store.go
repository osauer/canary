// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package spx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// Store persists the engine's current snapshot, constituent windows, and
// rolling history in daemon.db.
type Store struct {
	authority *corestore.Store
}

// errStoreNotAttached refuses a read or a write before UseCoreStore.
var errStoreNotAttached = errors.New("breadth authority is not attached")

const (
	breadthAuthorityScope          = "market/breadth/spx"
	breadthSource                  = "ibkr.tws.hmds.constituent_fanout"
	breadthSnapshotStateKind       = "breadth_spx.snapshot.current.v1"
	breadthSnapshotObservationKind = "breadth_spx.snapshot.v1"
	breadthWindowsStateKind        = "breadth_spx.windows.current.v2"
	breadthWindowsObservationKind  = "breadth_spx.windows.v2"
	breadthHistoryStateKind        = "breadth_spx.history.current.v2"
	breadthHistoryObservationKind  = "breadth_spx.history.v2"
)

var (
	_ = corestore.StoredAs[Snapshot](breadthSnapshotStateKind)
	_ = corestore.StoredAs[WindowSet](breadthWindowsStateKind)
	_ = corestore.StoredAs[HistorySet](breadthHistoryStateKind)
)

// LoadSnapshot returns the persisted snapshot or (nil, nil) when no current
// state exists. A methodology-token mismatch is also treated as no state so an
// incompatible payload cannot publish zero-valued measurements as current.
func (s *Store) LoadSnapshot() (*Snapshot, error) {
	data, ok, err := s.load(breadthSnapshotStateKind)
	if err != nil || !ok {
		return nil, err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("decode snapshot: %w", err)
	}
	if snap.Method != methodConstituentFanout {
		// Methodology mismatch: treat as no-cache. The next refresh tick
		// rebuilds from scratch with the current methodology.
		return nil, nil
	}
	return &snap, nil
}

// SaveSnapshot replaces the stored snapshot.
func (s *Store) SaveSnapshot(snap Snapshot) error {
	metadata, err := json.Marshal(struct {
		Version    int       `json:"version"`
		AsOf       time.Time `json:"as_of"`
		SessionKey string    `json:"session_key"`
		Method     string    `json:"method"`
		Coverage   int       `json:"coverage"`
		Members    int       `json:"member_count"`
	}{
		Version: 1, AsOf: snap.AsOf, SessionKey: snap.SessionKey,
		Method: snap.Method, Coverage: snap.Coverage, Members: snap.MemberCount,
	})
	if err != nil {
		return err
	}
	return s.saveAuthority(breadthSnapshotStateKind, breadthSnapshotObservationKind, snap.AsOf, snap, metadata)
}

// LoadWindows returns the persisted constituent windows, or (nil, nil)
// when none are stored or the stored schema version doesn't match. The
// version-mismatch case is intentionally non-fatal: a future format
// bump triggers a cold-rebuild rather than a daemon error.
func (s *Store) LoadWindows() (map[string]ConstituentWindow, error) {
	data, ok, err := s.load(breadthWindowsStateKind)
	if err != nil || !ok {
		return nil, err
	}
	var set WindowSet
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("decode windows: %w", err)
	}
	if set.Version != CurrentWindowSetVersion {
		// A future version is treated as no cache: safer to
		// cold-rebuild than to mis-interpret an unknown schema.
		return nil, nil
	}
	return set.Windows, nil
}

// SaveWindows persists the full window map. Pass nil to wipe.
func (s *Store) SaveWindows(windows map[string]ConstituentWindow, asOf time.Time) error {
	set := WindowSet{
		Version: CurrentWindowSetVersion,
		AsOf:    asOf,
		Windows: windows,
	}
	metadata, err := json.Marshal(struct {
		Version     int       `json:"version"`
		AsOf        time.Time `json:"as_of"`
		WindowCount int       `json:"window_count"`
		Method      string    `json:"method"`
	}{
		Version: CurrentWindowSetVersion, AsOf: asOf,
		WindowCount: len(windows), Method: methodConstituentFanout,
	})
	if err != nil {
		return err
	}
	return s.saveAuthority(breadthWindowsStateKind, breadthWindowsObservationKind, asOf, set, metadata)
}

// checkpointWindows replaces the resumable window projection without
// appending a full-map immutable observation. The finalise path calls
// SaveWindows once per completed pass to retain the canonical observation;
// interim batches are crash-recovery coordination, not separate market
// evidence.
func (s *Store) checkpointWindows(windows map[string]ConstituentWindow, asOf time.Time) error {
	set := WindowSet{
		Version: CurrentWindowSetVersion,
		AsOf:    asOf,
		Windows: windows,
	}
	if s.authority == nil {
		return errStoreNotAttached
	}
	payload, err := json.Marshal(set)
	if err != nil {
		return err
	}
	ctx := context.Background()
	for range 4 {
		revision, _, _, err := s.authority.StateDocumentDigest(ctx, breadthAuthorityScope, breadthWindowsStateKind)
		if err != nil {
			return err
		}
		_, err = s.authority.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
			ScopeKey: breadthAuthorityScope, Kind: breadthWindowsStateKind,
			ExpectedRevision: revision, JSON: payload,
		})
		if !errors.Is(err, corestore.ErrRevisionConflict) {
			return err
		}
	}
	return fmt.Errorf("checkpoint breadth authority %s: %w", breadthWindowsStateKind, corestore.ErrRevisionConflict)
}

// LoadHistory returns the persisted rolling-history series or (nil,
// nil) when none is stored yet. Like the other loaders, an unknown
// schema version triggers a cold rebuild rather than an error so a
// future format bump doesn't poison startup.
func (s *Store) LoadHistory() ([]HistoryPoint, error) {
	data, ok, err := s.load(breadthHistoryStateKind)
	if err != nil || !ok {
		return nil, err
	}
	var set HistorySet
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("decode history: %w", err)
	}
	if set.Version != CurrentHistorySetVersion {
		return nil, nil
	}
	return set.Points, nil
}

// SaveHistory persists the rolling history. Pass an empty slice to
// wipe.
func (s *Store) SaveHistory(points []HistoryPoint) error {
	set := HistorySet{Version: CurrentHistorySetVersion, Points: points}
	now := time.Now().UTC()
	var latest string
	if len(points) > 0 {
		latest = points[len(points)-1].Date
	}
	metadata, err := json.Marshal(struct {
		Version    int       `json:"version"`
		RecordedAt time.Time `json:"recorded_at"`
		LatestDate string    `json:"latest_date,omitempty"`
		PointCount int       `json:"point_count"`
		Method     string    `json:"method"`
	}{
		Version: CurrentHistorySetVersion, RecordedAt: now, LatestDate: latest,
		PointCount: len(points), Method: methodConstituentFanout,
	})
	if err != nil {
		return err
	}
	return s.saveAuthority(breadthHistoryStateKind, breadthHistoryObservationKind, now, set, metadata)
}

func (s *Store) load(stateKind string) ([]byte, bool, error) {
	if s.authority == nil {
		return nil, false, errStoreNotAttached
	}
	doc, ok, err := s.authority.GetStateDocument(context.Background(), breadthAuthorityScope, stateKind)
	if err != nil {
		return nil, false, fmt.Errorf("read breadth authority %s: %w", stateKind, err)
	}
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), doc.JSON...), true, nil
}

func (s *Store) saveAuthority(stateKind, observationKind string, observedAt time.Time, value any, metadata []byte) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.saveAuthorityPayload(context.Background(), stateKind, observationKind, observedAt, payload, metadata)
}

func (s *Store) saveAuthorityPayload(ctx context.Context, stateKind, observationKind string, observedAt time.Time, payload, metadata []byte) error {
	_ = observationKind
	_ = observedAt
	_ = metadata
	if s.authority == nil {
		return errStoreNotAttached
	}
	for range 4 {
		revision, _, _, err := s.authority.StateDocumentDigest(ctx, breadthAuthorityScope, stateKind)
		if err != nil {
			return err
		}
		_, err = s.authority.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
			ScopeKey: breadthAuthorityScope, Kind: stateKind,
			ExpectedRevision: revision, JSON: payload,
		})
		if !errors.Is(err, corestore.ErrRevisionConflict) {
			return err
		}
	}
	return fmt.Errorf("save breadth authority %s: %w", stateKind, corestore.ErrRevisionConflict)
}

// UseCoreStore attaches daemon.db and loads the engine projection from it.
// The daemon calls it once it holds the persistence lock.
func (e *Engine) UseCoreStore(store *corestore.Store) error {
	if e == nil || e.store == nil {
		return errors.New("breadth engine: nil store")
	}
	if store == nil {
		return errors.New("breadth store: nil corestore")
	}
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	e.store.authority = store
	snapshot, err := e.store.LoadSnapshot()
	if err != nil {
		return err
	}
	windows, err := e.store.LoadWindows()
	if err != nil {
		return err
	}
	history, err := e.store.LoadHistory()
	if err != nil {
		return err
	}
	if windows == nil {
		windows = map[string]ConstituentWindow{}
	}
	e.mu.Lock()
	e.snapshot = snapshot
	e.windows = windows
	e.history = history
	e.mu.Unlock()
	return nil
}
