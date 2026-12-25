// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// regimeDecisionJournal appends one typed SQLite event per decision-relevant
// snapshot. It is the forward-collection corpus for threshold calibration.
// Which snapshots are due is decided by the projection that calls it: a new
// semantic fingerprint, with an hourly heartbeat for time-in-state data.
type regimeDecisionJournal struct {
	mu   sync.Mutex
	core *corestore.Store
}

// attach makes core the journal's authority, in place of any before it.
func (j *regimeDecisionJournal) attach(core *corestore.Store) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.core = core
}

// attachIfDetached gives a journal without an authority this one. A journal
// that has one keeps it.
func (j *regimeDecisionJournal) attachIfDetached(core *corestore.Store) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.core == nil {
		j.core = core
	}
}

const regimeDecisionHeartbeat = time.Hour

// regimeDecisionLineVersion advances whenever the replay payload's rendered
// contract changes. Version 2 predates the complete per-indicator depth scale
// and later label/replay additions. Versions 3 and 4 carried a shadow scoring
// block, which was removed: 4 is the last version that renders one, so lines
// written under it cannot be reproduced by this renderer. Startup binds every
// other version, older or later, by publication identity; only the current
// version is compared byte-for-byte, which is what lets a rendered field be
// added or removed, or a row be measured on another input, without leaving
// this build or the one before it unable to start. A change to what a line
// renders from the same snapshot advances the version. Version 6 measures
// the HYG/SPY row's value and depth on HYG's settled close where the snapshot
// carries one.
const regimeDecisionLineVersion = 6

// regimeDecisionLine is the v1 event payload: enough raw measurement,
// gate evidence, and decision output to measure false-alarm and recall
// rates offline and to replay incidents.
type regimeDecisionLine struct {
	V           int       `json:"v"`
	TS          time.Time `json:"ts"`
	SessionKey  string    `json:"session_key"`
	Fingerprint string    `json:"fingerprint"`
	// CurrencyPolicy names the input-currency policy the decision ran under.
	// v1 events predate the marker; a backtest partitions on it rather than
	// blending pre- and post-cutover behaviour.
	CurrencyPolicy string `json:"currency_policy,omitempty"`
	// SnapshotRevision binds a due journal event to the authoritative Regime
	// publication that produced it, and gives it a stable per-revision event
	// key. Zero on events older than that binding.
	SnapshotRevision int64 `json:"snapshot_revision,omitempty"`
	// Runtime revisions carry the complete authoritative tuple. Fingerprint
	// remains below as the legacy/history-index key, while this typed value
	// preserves both fingerprint version and key.
	SnapshotPublishedAt time.Time       `json:"snapshot_published_at"`
	SnapshotFingerprint rpc.Fingerprint `json:"snapshot_fingerprint"`
	// TapeSession discloses the official-calendar classification the tape
	// terms ran under ("trading_date"/"closed_date"; empty outside embedded
	// coverage), so weekend/holiday journal lines are self-explaining in
	// calibration audits.
	TapeSession string                             `json:"tape_session,omitempty"`
	Stage       string                             `json:"stage"`
	Severity    string                             `json:"severity"`
	Readiness   string                             `json:"readiness"`
	Confidence  string                             `json:"confidence"`
	Verdict     string                             `json:"verdict"`
	ConfirmedBy []string                           `json:"confirmed_by,omitempty"`
	Unconfirmed []string                           `json:"unconfirmed,omitempty"`
	Governors   []rpc.GovernorAction               `json:"governors,omitempty"`
	Composite   rpc.RegimeComposite                `json:"composite"`
	Indicators  map[string]regimeDecisionIndicator `json:"indicators"`
	DataQuality []rpc.DataQualityHealth            `json:"data_quality,omitempty"`
}

type regimeDecisionIndicator struct {
	Status          string   `json:"status,omitempty"`
	Band            string   `json:"band,omitempty"`
	Value           *float64 `json:"value,omitempty"`
	Depth           *float64 `json:"depth,omitempty"`
	StreakSessions  int      `json:"streak_sessions,omitempty"`
	Freshness       string   `json:"freshness,omitempty"`
	Eligible        *bool    `json:"eligible,omitempty"`
	Latched         bool     `json:"latched,omitempty"`
	ThresholdsLabel string   `json:"thresholds_label,omitempty"`
}

func (s *Server) regimeJournalEnabled() bool {
	return settingsdoc.RegimeJournalEnabled(s.policies.platformSettings.snapshot())
}

// appendPublicationContext journals the decision of one authoritative
// publication. Publications reach this writer only after the durable projection
// marker selected the recorded disposition. They use a revision-stable event
// key; equal-fingerprint skips are represented by that marker and never enter
// this append path.
func (j *regimeDecisionJournal) appendPublicationContext(ctx context.Context, res *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) error {
	if j == nil || res == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.core == nil {
		return errors.New("regime decision authority is not attached")
	}
	publication.PublishedAt = publication.PublishedAt.UTC()
	if err := regimecore.ValidateSnapshotPublication(publication); err != nil {
		return err
	}
	if res.Fingerprint != publication.Fingerprint {
		return fmt.Errorf("regime decision snapshot fingerprint does not match publication revision %d", publication.Revision)
	}
	now := publication.PublishedAt
	line := buildRegimeDecisionLine(now, res, publication)
	b, err := json.Marshal(line)
	if err != nil {
		return err
	}
	indicators := make([]corestore.RegimeIndicatorProjection, 0, len(line.Indicators))
	for _, indicator := range regimecore.StreakIndicators {
		key := indicator.Key()
		value, ok := line.Indicators[key]
		if !ok {
			continue
		}
		var streak *int64
		if value.StreakSessions != 0 {
			v := int64(value.StreakSessions)
			streak = &v
		}
		indicators = append(indicators, corestore.RegimeIndicatorProjection{
			Indicator: key, Status: value.Status, Band: value.Band,
			Value: value.Value, Depth: value.Depth, StreakSessions: streak,
			Freshness: value.Freshness, Eligible: value.Eligible,
			Latched: value.Latched, ThresholdsLabel: value.ThresholdsLabel,
		})
	}
	key := fmt.Sprintf("%s:snapshot:%020d", coreEventRegimeDecision, publication.Revision)
	projection := corestore.EventProjection{}
	if line.Stage != "" {
		projection.RegimeDecision = &corestore.RegimeDecisionProjection{
			DecisionKey: key, Stage: line.Stage, Severity: line.Severity,
			Readiness: line.Readiness, Confidence: line.Confidence,
			Verdict: line.Verdict, Fingerprint: line.Fingerprint, Indicators: indicators,
		}
	}
	_, err = j.core.AppendEvents(ctx, []corestore.EventInput{{
		ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: coreEventRegimeDecision,
		Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
		OccurredAt: now, PayloadJSON: b, Projection: projection,
	}})
	return err
}

func buildRegimeDecisionLine(now time.Time, res *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) regimeDecisionLine {
	line := regimeDecisionLine{
		V:                regimeDecisionLineVersion,
		CurrencyPolicy:   rpc.RegimeCurrencyPolicyVersion,
		TS:               now,
		SessionKey:       regimecore.NYTradingSessionKey(marketcal.NYTime(now)),
		Fingerprint:      res.Fingerprint.Key,
		SnapshotRevision: publication.Revision,
		TapeSession:      res.TapeSessionState,
		Stage:            res.Lifecycle.Stage,
		Severity:         res.Lifecycle.Severity,
		Readiness:        res.Lifecycle.Readiness,
		Confidence:       res.Lifecycle.Confidence,
		Verdict:          res.Composite.Verdict,
		ConfirmedBy:      res.Lifecycle.ConfirmedBy,
		Unconfirmed:      res.Lifecycle.Unconfirmed,
		Governors:        res.Lifecycle.Governors,
		Composite:        res.Composite,
		Indicators:       regimeDecisionIndicators(res),
		DataQuality:      res.DataQuality,
	}
	if publication.Revision > 0 {
		line.SnapshotPublishedAt = publication.PublishedAt.UTC()
		line.SnapshotFingerprint = publication.Fingerprint
	}
	return line
}

func regimeDecisionIndicators(res *rpc.RegimeSnapshotResult) map[string]regimeDecisionIndicator {
	out := make(map[string]regimeDecisionIndicator, len(regimecore.StreakIndicators))
	for _, ind := range regimecore.StreakIndicators {
		key := ind.Key()
		_, value := ind.BandAndValue(res)
		status, meta, streak := regimecore.DecisionRowView(res, key)
		entry := regimeDecisionIndicator{
			Status: status,
			Band:   meta.Band,
			Depth:  ind.Depth(res),
		}
		if meta.Band != "" && meta.Band != "unranked" {
			v := value
			entry.Value = &v
		}
		if streak != nil {
			entry.StreakSessions = streak.Sessions
		}
		if meta.Freshness != nil {
			entry.Freshness = meta.Freshness.Class
		}
		if meta.Eligibility != nil {
			e := meta.Eligibility.Eligible
			entry.Eligible = &e
			entry.Latched = meta.Eligibility.Latched
		}
		if meta.Thresholds != nil {
			entry.ThresholdsLabel = meta.Thresholds.Label
		}
		out[key] = entry
	}
	return out
}
