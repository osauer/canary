// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ProjectionPosition reports where a derived projector stands relative to the
// Current authoritative regime snapshot publication.
type ProjectionPosition uint8

const (
	ProjectionInitial ProjectionPosition = iota
	ProjectionPrevious
	ProjectionCurrent
)

// StreakProjectionPlan carries the subset of projection plan fields required
// to reconcile or commit StreakStore against an authoritative snapshot revision.
type StreakProjectionPlan struct {
	Publication  SnapshotPublication
	ValidateOnly bool
	Initial      bool
	Previous     *SnapshotPublication
}

// ExactSnapshotPublication reports whether two identities name the same
// publication.
func ExactSnapshotPublication(left, right SnapshotPublication) bool {
	return left.Revision == right.Revision && left.PublishedAt.Equal(right.PublishedAt) && left.Fingerprint == right.Fingerprint
}

// Publication returns the committed snapshot's publication identity and payload.
func (cache *SnapshotCache) Publication() (SnapshotPublication, *rpc.RegimeSnapshotResult, error) {
	if cache == nil {
		return SnapshotPublication{}, nil, errors.New("regime snapshot cache is unavailable")
	}
	view, err := cache.Current()
	if err != nil {
		return SnapshotPublication{}, nil, err
	}
	if view.Snapshot == nil {
		return SnapshotPublication{}, nil, nil
	}
	if view.Health.LastSuccessAt == nil {
		return SnapshotPublication{}, nil, errors.New("regime snapshot publication timestamp is unavailable")
	}
	return SnapshotPublication{
		Revision: view.Revision, PublishedAt: view.Health.LastSuccessAt.UTC(), Fingerprint: view.Fingerprint,
	}, view.Snapshot, nil
}

// CloneForRegimeEvaluation snapshots the current streak authority into a
// write-isolated in-memory evaluator.
func (s *StreakStore) CloneForRegimeEvaluation() *StreakStore {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	return &StreakStore{
		entries:  cloneStreakEntries(s.entries),
		loaded:   true,
		volatile: true,
		asOf:     s.asOf,
	}
}

// CommitRegimeEvaluation publishes one already-classified evaluator after the
// enclosing regime snapshot has committed as last-good.
func (s *StreakStore) CommitRegimeEvaluation(ctx context.Context, evaluated *StreakStore, plan StreakProjectionPlan) error {
	if s == nil || evaluated == nil {
		return nil
	}
	publication := plan.Publication
	evaluated.mu.Lock()
	entries := cloneStreakEntries(evaluated.entries)
	evaluated.mu.Unlock()

	s.mu.Lock()
	s.loadLocked()
	position, err := s.regimeProjectionPosition(plan)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if position == ProjectionCurrent {
		if !maps.Equal(s.entries, entries) {
			s.mu.Unlock()
			return fmt.Errorf("regime streak projection content mismatch at snapshot revision %d", publication.Revision)
		}
		s.mu.Unlock()
		return nil
	}
	beforeEntries := cloneStreakEntries(s.entries)
	beforeAsOf := s.asOf
	beforePublication := s.publication
	beforeExists := s.stateExists
	s.entries = entries
	s.loaded = true
	err = s.saveLockedContextPublication(ctx, publication)
	if err != nil {
		s.entries = beforeEntries
		s.asOf = beforeAsOf
		s.publication = beforePublication
		s.stateExists = beforeExists
	}
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("commit regime streak projection: %w", err)
	}
	return nil
}

// CommitLegacyRegimeEvaluation persists an evaluated streak store without
// snapshot publication metadata (legacy non-corestore path).
func (s *StreakStore) CommitLegacyRegimeEvaluation(ctx context.Context, evaluated *StreakStore, publishedAt time.Time) error {
	if s == nil || evaluated == nil {
		return nil
	}
	evaluated.mu.Lock()
	entries := cloneStreakEntries(evaluated.entries)
	evaluated.mu.Unlock()
	s.mu.Lock()
	beforeEntries := cloneStreakEntries(s.entries)
	beforeAsOf := s.asOf
	s.entries = entries
	s.loaded = true
	err := s.saveLockedContextAt(ctx, publishedAt)
	if err != nil {
		s.entries = beforeEntries
		s.asOf = beforeAsOf
	}
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("commit legacy regime streak projection: %w", err)
	}
	return nil
}

// ReconcileRegimeProjection repairs or validates StreakStore against an
// authoritative snapshot revision during startup recovery.
func (s *StreakStore) ReconcileRegimeProjection(ctx context.Context, snapshot *rpc.RegimeSnapshotResult, plan StreakProjectionPlan) error {
	if s == nil || snapshot == nil {
		return nil
	}
	publication := plan.Publication
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	position, err := s.regimeProjectionPosition(plan)
	if err != nil {
		return err
	}
	beforeEntries := cloneStreakEntries(s.entries)
	beforeAsOf := s.asOf
	beforePublication := s.publication
	beforeExists := s.stateExists
	next, err := projectedRegimeStreakEntries(s.entries, snapshot, publication)
	if err != nil {
		return err
	}
	if position == ProjectionCurrent {
		if maps.Equal(s.entries, next) {
			return nil
		}
		if !streakEntriesDifferOnlyInLastValue(s.entries, next) {
			return fmt.Errorf("regime streak projection content mismatch at snapshot revision %d", publication.Revision)
		}
	}
	s.entries = next
	s.loaded = true
	if err := s.saveLockedContextPublication(ctx, publication); err != nil {
		s.entries = beforeEntries
		s.asOf = beforeAsOf
		s.publication = beforePublication
		s.stateExists = beforeExists
		return fmt.Errorf("repair regime streak projection: %w", err)
	}
	return nil
}

func (s *StreakStore) regimeProjectionPosition(plan StreakProjectionPlan) (ProjectionPosition, error) {
	if s.loadErr != nil {
		return 0, s.loadErr
	}
	if err := validateRegimeStreakEntries(s.entries); err != nil {
		return 0, err
	}
	publication := plan.Publication
	if s.stateExists && HasAnySnapshotPublicationIdentity(s.publication) {
		switch {
		case ExactSnapshotPublication(s.publication, publication):
			return ProjectionCurrent, nil
		case s.publication.Revision > publication.Revision:
			return 0, fmt.Errorf("regime streak projection revision %d is ahead of snapshot revision %d", s.publication.Revision, publication.Revision)
		case s.publication.Revision == publication.Revision:
			return 0, fmt.Errorf("regime streak projection diverges at snapshot revision %d", publication.Revision)
		case plan.Previous != nil && ExactSnapshotPublication(s.publication, *plan.Previous):
			return ProjectionPrevious, nil
		case plan.Previous != nil && s.publication.Revision == plan.Previous.Revision:
			return 0, fmt.Errorf("regime streak projection diverges from receipted revision %d", plan.Previous.Revision)
		default:
			return 0, fmt.Errorf("regime streak projection revision %d cannot safely advance to snapshot revision %d", s.publication.Revision, publication.Revision)
		}
	}
	if plan.ValidateOnly {
		return 0, fmt.Errorf("regime streak projection metadata is missing at receipted snapshot revision %d", publication.Revision)
	}
	if !plan.Initial || plan.Previous != nil {
		return 0, fmt.Errorf("legacy regime streak projection metadata cannot safely advance to snapshot revision %d", publication.Revision)
	}
	return ProjectionInitial, nil
}

func streakEntriesDifferOnlyInLastValue(stored, derived map[string]StreakEntry) bool {
	if len(stored) != len(derived) {
		return false
	}
	for key, want := range derived {
		got, ok := stored[key]
		if !ok {
			return false
		}
		got.LastValue = want.LastValue
		if got != want {
			return false
		}
	}
	return true
}

func projectedRegimeStreakEntries(current map[string]StreakEntry, snapshot *rpc.RegimeSnapshotResult, publication SnapshotPublication) (map[string]StreakEntry, error) {
	next := cloneStreakEntries(current)
	lastSession := NYTradingSessionKey(marketcal.NYTime(snapshot.AsOf))
	for _, indicator := range StreakIndicators {
		key := indicator.Key()
		_, meta, streak := DecisionRowView(snapshot, key)
		if streak == nil {
			continue
		}
		if streak.Sessions <= 0 || streak.Since == "" || (streak.Band != "green" && streak.Band != "yellow" && streak.Band != "red") {
			return nil, fmt.Errorf("reconcile regime streak %s: invalid served streak", key)
		}
		_, value := indicator.BandAndValue(snapshot)
		prior, existed := next[key]
		sameStreak := prior.LastBand == streak.Band && prior.SinceDate == streak.Since
		lastSessionForTarget := lastSession
		switch {
		case !existed:
			if streak.Sessions != 1 {
				return nil, fmt.Errorf("reconcile regime streak %s: missing prior state for session count %d", key, streak.Sessions)
			}
		case sameStreak && streak.Sessions == prior.Sessions:
			lastSessionForTarget = prior.LastSession
		case sameStreak && streak.Sessions == prior.Sessions+1:
		case sameStreak:
			return nil, fmt.Errorf("reconcile regime streak %s: impossible session transition %d -> %d", key, prior.Sessions, streak.Sessions)
		case streak.Sessions != 1:
			return nil, fmt.Errorf("reconcile regime streak %s: reset state has session count %d", key, streak.Sessions)
		}
		lastValue := value
		if existed && sameStreak && meta.Freshness != nil && meta.Freshness.Class != rpc.RegimeFreshnessFresh {
			lastValue = prior.LastValue
		}
		latched := streak.Band == "red" && sameStreak && prior.EligibleLatched
		if streak.Band == "red" && meta.Eligibility != nil && meta.Eligibility.Eligible {
			latched = true
		}
		next[key] = StreakEntry{
			LastBand: streak.Band, SinceDate: streak.Since, LastSession: lastSessionForTarget,
			Sessions: streak.Sessions, LastValue: lastValue, EligibleLatched: latched,
			LastBandAt: prior.LastBandAt,
		}
	}
	return next, nil
}

func validateRegimeStreakEntries(entries map[string]StreakEntry) error {
	known := make(map[string]struct{}, len(StreakIndicators))
	for _, indicator := range StreakIndicators {
		known[indicator.Key()] = struct{}{}
	}
	for key, entry := range entries {
		if _, ok := known[key]; !ok {
			return fmt.Errorf("regime streak projection contains unknown indicator %q", key)
		}
		if entry.LastBand != "green" && entry.LastBand != "yellow" && entry.LastBand != "red" {
			return fmt.Errorf("regime streak projection %s has invalid band %q", key, entry.LastBand)
		}
		if entry.Sessions <= 0 || entry.SinceDate == "" || entry.LastSession == "" {
			return fmt.Errorf("regime streak projection %s has incomplete streak state", key)
		}
		if _, err := time.Parse("2006-01-02", entry.SinceDate); err != nil {
			return fmt.Errorf("regime streak projection %s has invalid since date", key)
		}
		if _, err := time.Parse("2006-01-02", entry.LastSession); err != nil {
			return fmt.Errorf("regime streak projection %s has invalid last session", key)
		}
		if entry.EligibleLatched && entry.LastBand != "red" {
			return fmt.Errorf("regime streak projection %s has a latch outside a red streak", key)
		}
	}
	return nil
}

func cloneStreakEntries(in map[string]StreakEntry) map[string]StreakEntry {
	out := make(map[string]StreakEntry, len(in))
	maps.Copy(out, in)
	return out
}

// DecisionRowView returns the status, metadata and streak of the row key
// names; zero values for an unknown key.
func DecisionRowView(res *rpc.RegimeSnapshotResult, key string) (string, rpc.RegimeIndicatorMeta, *rpc.StreakInfo) {
	switch key {
	case StreakKeyVIXTerm:
		return res.VIXTermStructure.Status, res.VIXTermStructure.RegimeIndicatorMeta, res.VIXTermStructure.Streak
	case StreakKeyVolOfVol:
		return res.VolOfVol.Status, res.VolOfVol.RegimeIndicatorMeta, res.VolOfVol.Streak
	case StreakKeyHYGSPY:
		return res.HYGSPYDivergence.Status, res.HYGSPYDivergence.RegimeIndicatorMeta, res.HYGSPYDivergence.Streak
	case StreakKeyCredit:
		return res.CreditSpreads.Status, res.CreditSpreads.RegimeIndicatorMeta, res.CreditSpreads.Streak
	case StreakKeyFunding:
		return res.FundingStress.Status, res.FundingStress.RegimeIndicatorMeta, res.FundingStress.Streak
	case StreakKeyUSDJPY:
		return res.USDJPY.Status, res.USDJPY.RegimeIndicatorMeta, res.USDJPY.Streak
	case StreakKeyGammaZero:
		return res.GammaZero.Status, res.GammaZero.RegimeIndicatorMeta, res.GammaZero.Streak
	case StreakKeyBreadth:
		return res.Breadth.Status, res.Breadth.RegimeIndicatorMeta, res.Breadth.Streak
	default:
		return "", rpc.RegimeIndicatorMeta{}, nil
	}
}
