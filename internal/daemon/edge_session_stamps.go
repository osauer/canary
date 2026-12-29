// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/productidentity"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	edgeSessionStampsStateKind = "edge_session_stamps"
	edgeSessionStampsVersion   = 1
)

var _ = corestore.StoredAs[edgeSessionStampLog](edgeSessionStampsStateKind)

// edgeSessionStampLog keeps what Canary served when each US session ended:
// Regime's stage, and the Rulebook's premium budget act level in force. Two
// forward tests label a decision with them (option_buys_after_regime_warning
// with the stage of the session before the buy, option_buys_below_premium_line
// with the line of the day), and neither can be worked out afterwards: a
// stage recomputed later follows the vote as it is then and would relabel
// past sessions, and the policy file keeps no history of its values.
//
// A session gets one record, written by the daemon's own Regime refresh loop
// from the first complete Regime snapshot it holds that was computed at or
// after the session's official close and before midnight New York, and that
// record is never rewritten. No Regime read is involved. Records are added
// in session order only, so nothing goes back to fill a session that has
// none: a daemon that held no such snapshot (it was not running, or had no
// gateway, between a close and midnight) leaves that session unrecorded, and
// a reader sees it as missing instead of as a later reconstruction. That
// holds for a daemon stopped in the evening and started the next day with
// that evening's snapshot still in its cache: the stage would be genuine,
// but the premium line is read from the policy when the record is written,
// and the next day's policy is not that evening's.
//
// Like the forward-test registry the log is not regenerable. It lives
// outside the Edge publication, which every analytical version bump throws
// away, and it is not among the documents a store repair may drop. Regime
// decides the stage and the Rulebook the line; this log only writes down
// what they said, and nothing reads it back into a verdict, a grade, a
// warning or an order.
type edgeSessionStampLog struct {
	Version  int                `json:"version"`
	Sessions []edgeSessionStamp `json:"sessions"`
}

// edgeSessionStamp is one US session's record. Session is the session's New
// York date. Regime's stage rules carry no version number of their own, so
// the record names the build that computed the stage, which identifies them
// exactly, beside the fingerprint scheme and the snapshot revision.
type edgeSessionStamp struct {
	Session                  string    `json:"session"`
	ClosedAt                 time.Time `json:"closed_at"`
	ServedAt                 time.Time `json:"served_at"`
	RegimeStage              string    `json:"regime_stage"`
	SnapshotRevision         int64     `json:"snapshot_revision,omitempty"`
	RegimeFingerprintVersion string    `json:"regime_fingerprint_version,omitempty"`
	DaemonVersion            string    `json:"daemon_version,omitempty"`
	DaemonRevision           string    `json:"daemon_revision,omitempty"`
	// The Rulebook's premium budget act level at that moment, in percent of
	// net liquidation, in the regime set the Rulebook was applying, with the
	// set's name in the Rulebook's own words and the policy's fingerprint.
	PremiumBudgetActPct       *float64  `json:"premium_budget_act_pct,omitempty"`
	PremiumBudgetSet          string    `json:"premium_budget_set,omitempty"`
	RulebookPolicyFingerprint string    `json:"rulebook_policy_fingerprint,omitempty"`
	RecordedAt                time.Time `json:"recorded_at"`
}

// usSessionEndedBy returns the US session of at's New York date when at is
// at or after that session's official close: the half day after Thanksgiving
// ends at 13:00. A day without a session, a moment before the close, and a
// date outside the embedded calendar have none.
func usSessionEndedBy(at time.Time) (marketcal.Session, bool) {
	session, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, at)
	if err != nil || session.Close.IsZero() || at.Before(session.Close) {
		return marketcal.Session{}, false
	}
	if session.State != marketcal.StateRegular && session.State != marketcal.StateEarlyClose {
		return marketcal.Session{}, false
	}
	return session, true
}

func (s *Server) loadEdgeSessionStamps(ctx context.Context) (edgeSessionStampLog, int64, error) {
	out := edgeSessionStampLog{Version: edgeSessionStampsVersion}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgeSessionStampsStateKind)
	if err != nil || !ok {
		return out, 0, err
	}
	if err := json.Unmarshal(doc.JSON, &out); err != nil {
		return out, 0, fmt.Errorf("decode Edge session stamps: %w", err)
	}
	// A log written by a later build is left alone: rewriting it in this
	// build's shape could drop what that build recorded.
	if out.Version > edgeSessionStampsVersion {
		return out, 0, fmt.Errorf("unsupported future Edge session stamp version %d", out.Version)
	}
	return out, doc.Revision, nil
}

// recordEdgeSessionStamp writes the session's record when view is the first
// snapshot computed after its close. It returns nothing: Regime must never
// fail with or learn of this record. A settled session costs a calendar
// lookup and no store access; the one write per session, and each retry of a
// failed one by the next snapshot of the same evening, is a store read and a
// compare-and-swap. A failure is warned about once per session.
func (s *Server) recordEdgeSessionStamp(ctx context.Context, view regimecore.SnapshotCacheView) {
	if s == nil || s.coreStore == nil || view.Snapshot == nil || view.Snapshot.AsOf.IsZero() || view.Snapshot.Lifecycle.Stage == "" {
		return
	}
	servedAt := view.Snapshot.AsOf.UTC()
	session, ok := usSessionEndedBy(servedAt)
	if !ok {
		return
	}
	// Settled sessions cost no store read.
	if settled := s.edge.edgeSessionStamped.Load(); settled != nil && *settled >= session.Date {
		return
	}
	stamp := edgeSessionStamp{
		Session: session.Date, ClosedAt: session.Close.UTC(), ServedAt: servedAt,
		RegimeStage: view.Snapshot.Lifecycle.Stage, SnapshotRevision: view.Revision,
		RegimeFingerprintVersion: view.Fingerprint.Version,
		DaemonVersion:            s.version, DaemonRevision: productidentity.BuildRevision(),
		RecordedAt: s.nowUTC(),
	}
	policy, status := s.activeRulebookPolicy()
	latched, carried := s.rulebookRegimeStage(policy, servedAt)
	_, act, set := policy.PremiumBudgetInForce(latched.Bucket, carried)
	stamp.PremiumBudgetActPct, stamp.PremiumBudgetSet, stamp.RulebookPolicyFingerprint = &act, set, status.Fingerprint.Key
	if err := s.appendEdgeSessionStamp(ctx, stamp); err != nil {
		if warned := s.edge.edgeSessionStampWarned.Swap(&session.Date); warned == nil || *warned != session.Date {
			s.warnf("Canary Edge: the Regime stage of the %s session is not recorded yet: %v", session.Date, err)
		}
		return
	}
	s.edge.edgeSessionStamped.Store(&session.Date)
}

// edgeSessionStampWriteTimeout bounds the one store write a session costs
// the Regime refresh loop.
const edgeSessionStampWriteTimeout = 5 * time.Second

// recordHeldEdgeSessionStamp is the daemon's own step: on every tick of the
// Regime refresh loop it looks at the snapshot the cache holds, once per
// snapshot, and writes the session's record when that snapshot is the first
// computed after a close. No Regime read is needed for a session to get its
// record. It writes only while its own clock is still on the snapshot's New
// York day, because the premium line is the one in force when it writes. A
// snapshot whose projections are still owed is left for a later tick, as a
// Regime read would not serve it; those are repaired by the next Regime,
// brief or status read or by a restart, not by this loop. A write that fails
// is tried again with the evening's next snapshot.
func (s *Server) recordHeldEdgeSessionStamp(ctx context.Context) {
	if s == nil || s.coreStore == nil || s.regime.regimeSnapshots == nil {
		return
	}
	revision, pending := s.regime.regimeSnapshots.Held()
	if revision <= 0 || pending || revision <= s.edge.edgeSessionStampLooked.Load() {
		return
	}
	view, err := s.regime.regimeSnapshots.Current()
	if err != nil || view.Snapshot == nil || view.Revision != revision {
		// Unreadable, or replaced since the check: the next tick looks again.
		return
	}
	if sameNewYorkDay(s.nowUTC(), view.Snapshot.AsOf) {
		writeCtx, cancel := context.WithTimeout(ctx, edgeSessionStampWriteTimeout)
		defer cancel()
		s.recordEdgeSessionStamp(writeCtx, view)
	}
	s.edge.edgeSessionStampLooked.Store(revision)
}

func sameNewYorkDay(a, b time.Time) bool {
	ay, am, ad := marketcal.NYTime(a).Date()
	by, bm, bd := marketcal.NYTime(b).Date()
	return ay == by && am == bm && ad == bd
}

// appendEdgeSessionStamp adds the record unless its session, or a later one,
// already has one. That is the whole rule that keeps a record from being
// rewritten: nothing here replaces an entry, and a clock set back cannot
// write into the past.
func (s *Server) appendEdgeSessionStamp(ctx context.Context, stamp edgeSessionStamp) error {
	for range 4 {
		log, revision, err := s.loadEdgeSessionStamps(ctx)
		if err != nil {
			return err
		}
		if n := len(log.Sessions); n > 0 && log.Sessions[n-1].Session >= stamp.Session {
			return nil
		}
		log.Version = edgeSessionStampsVersion
		log.Sessions = append(log.Sessions, stamp)
		raw, err := json.Marshal(log)
		if err != nil {
			return err
		}
		_, err = s.coreStore.SaveStateDocument(ctx, stamp.RecordedAt, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: edgeSessionStampsStateKind, ExpectedRevision: revision, JSON: raw})
		if err == nil {
			return nil
		}
		// Another reader recorded meanwhile: read again, so its record is
		// kept and nothing is overwritten.
		if _, conflict := err.(*corestore.RevisionConflictError); !conflict {
			return err
		}
	}
	return fmt.Errorf("edge session stamp conflicted repeatedly")
}

// edgeDecisionSessions names the US session of a decision's trade date
// (empty when that day had none) and the session before that date, from the
// official calendar. The trade date is the New York date, and from the first
// night session (2026-12-06) it rolls at 20:00: a fill at 21:30 on Monday
// belongs to Tuesday's session and Monday's is the one before it. Earlier
// decisions keep the date they had. Outside the calendar's coverage neither
// is named: guessing a weekday would label a holiday as a session.
func edgeDecisionSessions(executedAt time.Time) (prior, own string) {
	cal := marketcal.New()
	day := marketcal.USEquityTradeDate(executedAt)
	noon := time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, day.Location())
	for back := range 11 {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, noon.AddDate(0, 0, -back))
		if err != nil || session.State == marketcal.StateUnknown {
			return "", ""
		}
		if session.State != marketcal.StateRegular && session.State != marketcal.StateEarlyClose {
			continue
		}
		if back == 0 {
			own = session.Date
			continue
		}
		return session.Date, own
	}
	return "", own
}

// edgeChangeSessionStamps serves, for a decision executed at executedAt,
// the record of the US session before its New York date and the record of
// its own session. Each is looked up by exact date: a session without a
// record is served as not recorded, never with a neighbour's stage.
func (s *Server) edgeChangeSessionStamps(ctx context.Context, executedAt time.Time) (prior, own *rpc.EdgeSessionStamp) {
	if s == nil || s.coreStore == nil || executedAt.IsZero() {
		return nil, nil
	}
	priorDate, ownDate := edgeDecisionSessions(executedAt)
	if priorDate == "" && ownDate == "" {
		return nil, nil
	}
	log, _, err := s.loadEdgeSessionStamps(ctx)
	if err != nil {
		return nil, nil
	}
	view := func(date string) *rpc.EdgeSessionStamp {
		if date == "" {
			return nil
		}
		for _, stamp := range log.Sessions {
			if stamp.Session != date {
				continue
			}
			closedAt, servedAt := stamp.ClosedAt, stamp.ServedAt
			return &rpc.EdgeSessionStamp{
				Session: date, ClosedAt: &closedAt, ServedAt: &servedAt, RegimeStage: stamp.RegimeStage,
				SnapshotRevision: stamp.SnapshotRevision, RegimeFingerprintVersion: stamp.RegimeFingerprintVersion,
				DaemonVersion: stamp.DaemonVersion, DaemonRevision: stamp.DaemonRevision,
				PremiumBudgetActPct: cloneFloat64Ptr(stamp.PremiumBudgetActPct), PremiumBudgetSet: stamp.PremiumBudgetSet,
				RulebookPolicyFingerprint: stamp.RulebookPolicyFingerprint,
			}
		}
		return &rpc.EdgeSessionStamp{Session: date, Missing: rpc.EdgeSessionStampNotRecorded}
	}
	return view(priorDate), view(ownDate)
}
