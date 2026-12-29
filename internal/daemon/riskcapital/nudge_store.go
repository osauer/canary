// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	NudgeStateKind = "governance_nudges"
)

var _ = corestore.StoredAs[NudgeStateV1](NudgeStateKind)

const (
	NudgeStateFile    = "governance-nudges-state.json"
	NudgeStateVersion = 1
)

// NudgeStateV1 contains only opaque identities and allowlisted lifecycle
// facts. Broker/account/report/line identities, amounts, symbols, prose,
// paths, and tokens never cross this persistence boundary.
type NudgeStateV1 struct {
	Version           int                          `json:"version"`
	Shadow            nudgeShadowEpisodeState      `json:"shadow"`
	ConfirmedCoverage *nudgeConfirmedCoverageState `json:"confirmed_coverage,omitempty"`
	ConfirmedEvents   []NudgeConfirmedEvent        `json:"confirmed_events,omitempty"`
}

type nudgeShadowEpisodeState struct {
	PolicyIdentity string    `json:"policy_identity,omitempty"`
	LatchEpisode   string    `json:"latch_episode,omitempty"`
	OccurredAt     time.Time `json:"occurred_at,omitzero"`
	Count          int       `json:"count,omitempty"`
}

type nudgeConfirmedCoverageState struct {
	CoverageFrom          time.Time `json:"coverage_from"`
	ReportIdentity        string    `json:"report_identity"`
	CoveredRowCount       int       `json:"covered_row_count"`
	CurrentReportIdentity string    `json:"current_report_identity,omitempty"`
	CurrentRowCount       int       `json:"current_row_count,omitempty"`
	CurrentRowsObserved   bool      `json:"current_rows_observed,omitempty"`
	KnownRows             []string  `json:"known_rows,omitempty"`
	CurrentRows           []string  `json:"current_rows,omitempty"`
}

type NudgeConfirmedEvent struct {
	ContentIdentity string    `json:"content_identity"`
	OccurredAt      time.Time `json:"occurred_at"`
	Superseded      bool      `json:"superseded,omitempty"`
}

type NudgeStore struct {
	mu        sync.Mutex
	core      *corestore.Store // nil until BindCore; every use is refused before
	revision  int64
	now       func() time.Time
	fault     bool
	state     NudgeStateV1
	committed NudgeStateV1
}

// NewNudgeStore is a store that refuses every use until BindCore.
func NewNudgeStore(now func() time.Time) *NudgeStore {
	return &NudgeStore{now: now}
}

func (st *NudgeStore) BindCore(ctx context.Context, core *corestore.Store) error {
	if st == nil || core == nil {
		return fmt.Errorf("governance nudge SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, NudgeStateKind)
	if err != nil {
		return fmt.Errorf("load governance nudge state from SQLite: %w", err)
	}
	state := NudgeStateV1{Version: NudgeStateVersion}
	revision := int64(0)
	if ok {
		if err := json.Unmarshal(doc.JSON, &state); err != nil || state.Version != NudgeStateVersion {
			if err == nil {
				err = fmt.Errorf("unsupported version %d", state.Version)
			}
			return fmt.Errorf("decode governance nudge state from SQLite: %w", err)
		}
		normalizeNudgeState(&state)
		revision = doc.Revision
	} else {
		return fmt.Errorf("governance nudge state is missing from SQLite; initialization was not completed")
	}
	st.mu.Lock()
	st.core, st.revision = core, revision
	st.fault = false
	st.state = cloneNudgeState(state)
	st.committed = cloneNudgeState(state)
	st.mu.Unlock()
	return nil
}

func normalizeNudgeState(persisted *NudgeStateV1) {
	if persisted == nil || persisted.ConfirmedCoverage == nil {
		return
	}
	if persisted.ConfirmedCoverage.CurrentReportIdentity == "" {
		persisted.ConfirmedCoverage.CurrentReportIdentity = persisted.ConfirmedCoverage.ReportIdentity
	}
	if !persisted.ConfirmedCoverage.CurrentRowsObserved {
		if persisted.ConfirmedCoverage.CurrentRowCount == 0 && persisted.ConfirmedCoverage.CoveredRowCount > 0 {
			persisted.ConfirmedCoverage.CurrentRowCount = persisted.ConfirmedCoverage.CoveredRowCount
		}
		if len(persisted.ConfirmedCoverage.CurrentRows) == 0 {
			persisted.ConfirmedCoverage.CurrentRows = normalizeOpaqueIdentities(persisted.ConfirmedCoverage.KnownRows)
		}
		persisted.ConfirmedCoverage.CurrentRowsObserved = true
	}
}

func (st *NudgeStore) persistLocked() error {
	st.state.Version = NudgeStateVersion
	raw, err := json.Marshal(st.state)
	if err != nil {
		st.fault = true
		st.state = cloneNudgeState(st.committed)
		return err
	}
	saved, err := st.core.SaveStateDocument(context.Background(), st.now(), corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: NudgeStateKind,
		ExpectedRevision: st.revision, JSON: raw,
	})
	if err != nil {
		st.fault = true
		st.state = cloneNudgeState(st.committed)
		return err
	}
	st.revision = saved.Revision
	st.committed = cloneNudgeState(st.state)
	st.fault = false
	return nil
}

func (st *NudgeStore) Healthy() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.core != nil && !st.fault && st.core.Health().Ready
}

func (st *NudgeStore) RecordShadow(policyIdentity, latchEpisode string, riskIncreasing, exempt, wouldBlock bool) error {
	if st == nil {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	policyIdentity = strings.TrimSpace(policyIdentity)
	latchEpisode = strings.TrimSpace(latchEpisode)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.core == nil {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	before := cloneNudgeState(st.state)
	occurredAt := st.now().UTC()
	prior := 0
	if st.state.Shadow.PolicyIdentity == policyIdentity && st.state.Shadow.LatchEpisode == latchEpisode {
		prior = st.state.Shadow.Count
	}
	evaluated := risk.EvaluateShadowWouldBlock(risk.ShadowWouldBlockInput{
		PolicyFingerprint: policyIdentity,
		LatchEpisode:      latchEpisode,
		RiskIncreasing:    riskIncreasing,
		Exempt:            exempt,
		WouldBlock:        wouldBlock,
		PriorCount:        prior,
		OccurredAt:        occurredAt,
	})
	if evaluated.Count == prior {
		return nil
	}
	if prior == 0 {
		st.state.Shadow = nudgeShadowEpisodeState{
			PolicyIdentity: policyIdentity,
			LatchEpisode:   latchEpisode,
			OccurredAt:     occurredAt.UTC(),
			Count:          evaluated.Count,
		}
	} else {
		st.state.Shadow.Count = evaluated.Count
	}
	if err := st.persistLocked(); err != nil {
		st.state = before
		return err
	}
	return nil
}

func (st *NudgeStore) ShadowObservation(policyIdentity, latchEpisode string, open bool) (*risk.NudgeCandidate, int) {
	if st == nil || !open {
		return nil, 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	shadow := st.state.Shadow
	if st.core == nil || st.fault || shadow.Count <= 0 || shadow.PolicyIdentity != policyIdentity || shadow.LatchEpisode != latchEpisode {
		return nil, 0
	}
	return risk.EvaluateShadowWouldBlock(risk.ShadowWouldBlockInput{
		PolicyFingerprint: shadow.PolicyIdentity,
		LatchEpisode:      shadow.LatchEpisode,
		RiskIncreasing:    true,
		WouldBlock:        true,
		OccurredAt:        shadow.OccurredAt,
	}).Candidate, shadow.Count
}

// ObserveConfirmedFlows is called only from the successful retained-statement
// incorporation path. The first process-reminder observation creates a coverage watermark
// and baselines existing rows without creating a historical notification
// flood. Later content identities become durable one-shot facts.
func (st *NudgeStore) ObserveConfirmedFlows(snapshot NudgeConfirmedFlowSnapshot) error {
	if st == nil || !snapshot.ProcessReminders || strings.TrimSpace(snapshot.ReportIdentity) == "" {
		return nil
	}
	now := st.now().UTC()
	rows := normalizeOpaqueIdentities(snapshot.ConfirmedRows)
	current := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		current[row] = struct{}{}
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	before := cloneNudgeState(st.state)
	if st.core == nil {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	if st.state.ConfirmedCoverage == nil {
		st.state.ConfirmedCoverage = &nudgeConfirmedCoverageState{
			CoverageFrom:          now,
			ReportIdentity:        snapshot.ReportIdentity,
			CoveredRowCount:       len(rows),
			CurrentReportIdentity: snapshot.ReportIdentity,
			CurrentRowCount:       len(rows),
			CurrentRowsObserved:   true,
			KnownRows:             rows,
			CurrentRows:           rows,
		}
		if err := st.persistLocked(); err != nil {
			st.state = before
			return err
		}
		return nil
	}

	coverage := st.state.ConfirmedCoverage
	coverage.CurrentReportIdentity = snapshot.ReportIdentity
	coverage.CurrentRowCount = len(rows)
	coverage.CurrentRows = rows
	coverage.CurrentRowsObserved = true
	known := make(map[string]struct{}, len(coverage.KnownRows))
	for _, row := range coverage.KnownRows {
		known[row] = struct{}{}
	}
	eventByID := make(map[string]int, len(st.state.ConfirmedEvents))
	for i := range st.state.ConfirmedEvents {
		event := &st.state.ConfirmedEvents[i]
		eventByID[event.ContentIdentity] = i
		_, event.Superseded = current[event.ContentIdentity]
		event.Superseded = !event.Superseded
	}
	for _, row := range rows {
		if idx, exists := eventByID[row]; exists {
			st.state.ConfirmedEvents[idx].Superseded = false
		}
		if _, seen := known[row]; seen {
			continue
		}
		known[row] = struct{}{}
		coverage.KnownRows = append(coverage.KnownRows, row)
		st.state.ConfirmedEvents = append(st.state.ConfirmedEvents, NudgeConfirmedEvent{
			ContentIdentity: row,
			OccurredAt:      now,
		})
	}
	coverage.KnownRows = normalizeOpaqueIdentities(coverage.KnownRows)
	if err := st.persistLocked(); err != nil {
		st.state = before
		return err
	}
	return nil
}

func cloneNudgeState(state NudgeStateV1) NudgeStateV1 {
	cloned := state
	if state.ConfirmedCoverage != nil {
		coverage := *state.ConfirmedCoverage
		coverage.KnownRows = append([]string(nil), state.ConfirmedCoverage.KnownRows...)
		coverage.CurrentRows = append([]string(nil), state.ConfirmedCoverage.CurrentRows...)
		cloned.ConfirmedCoverage = &coverage
	}
	cloned.ConfirmedEvents = append([]NudgeConfirmedEvent(nil), state.ConfirmedEvents...)
	return cloned
}

func (st *NudgeStore) ConfirmedCoverage(ctx context.Context, currentRows []string) (*rpc.NudgeConfirmedFlowCoverage, []NudgeConfirmedEvent, bool, error) {
	if st == nil {
		return nil, nil, false, nil
	}
	current := make(map[string]struct{}, len(currentRows))
	for _, row := range currentRows {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		current[row] = struct{}{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.core == nil || st.fault || st.state.ConfirmedCoverage == nil {
		return nil, nil, false, nil
	}
	coverageState := st.state.ConfirmedCoverage
	coverage := &rpc.NudgeConfirmedFlowCoverage{
		CoverageFrom: coverageState.CoverageFrom,
	}
	events := make([]NudgeConfirmedEvent, 0, len(st.state.ConfirmedEvents))
	for _, event := range st.state.ConfirmedEvents {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		if event.Superseded {
			continue
		}
		if _, stillCurrent := current[event.ContentIdentity]; !stillCurrent {
			continue
		}
		events = append(events, event)
	}
	return coverage, events, true, nil
}

func normalizeOpaqueIdentities(values []string) []string {
	values = append([]string(nil), values...)
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	sort.Strings(values)
	out := values[:0]
	for _, value := range values {
		if value == "" || (len(out) > 0 && out[len(out)-1] == value) {
			continue
		}
		out = append(out, value)
	}
	return out
}

func NudgePolicyIdentity(c *risk.Constitution) string {
	if c == nil {
		return ""
	}
	return stateio.OpaqueIdentity("risk-policy", c.EffectiveFingerprintKey())
}

// MigratePolicyIdentity preserves an existing shadow counter only when the
// accepted document proves its exact old provenance. It changes no receipts or
// permissions. Unmatched historical identities are never treated as aliases.
func (st *NudgeStore) MigratePolicyIdentity(c *risk.Constitution) error {
	if st == nil || c == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.core == nil {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	if st.state.Shadow.PolicyIdentity != stateio.OpaqueIdentity("risk-policy", c.FingerprintKey()) {
		return nil
	}
	st.state.Shadow.PolicyIdentity = NudgePolicyIdentity(c)
	return st.persistLocked()
}
