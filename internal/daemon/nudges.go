// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

const (
	governanceNudgeStateFile    = "governance-nudges-state.json"
	governanceNudgeStateVersion = 1
)

// nudgeStateFileV1 contains only opaque identities and allowlisted lifecycle
// facts. Broker/account/report/line identities, amounts, symbols, prose,
// paths, and tokens never cross this persistence boundary.
type nudgeStateFileV1 struct {
	Version           int                          `json:"version"`
	Shadow            nudgeShadowEpisodeState      `json:"shadow"`
	ConfirmedCoverage *nudgeConfirmedCoverageState `json:"confirmed_coverage,omitempty"`
	ConfirmedEvents   []nudgeConfirmedEventState   `json:"confirmed_events,omitempty"`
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

type nudgeConfirmedEventState struct {
	ContentIdentity string    `json:"content_identity"`
	OccurredAt      time.Time `json:"occurred_at"`
	Superseded      bool      `json:"superseded,omitempty"`
}

type nudgeStateStore struct {
	mu       sync.Mutex
	path     string // legacy importer/test helper only
	core     *corestore.Store
	revision int64
	now      func() time.Time
	// writeState is a test seam for atomic-write/rename failures. Production
	// uses stateio.WritePrivateStateAtomic.
	writeState func(string, []byte) error
	loaded     bool
	loadErr    bool
	fault      bool
	state      nudgeStateFileV1
	committed  nudgeStateFileV1
}

func (s *Server) installNudgeStateStore() {
	if s == nil {
		return
	}
	path, err := stateio.DefaultTradingStatePath(governanceNudgeStateFile)
	if err != nil {
		s.warnf("governance nudges: resolve state path: %v (durable one-shot facts unavailable)", err)
	}
	s.policies.nudges = &nudgeStateStore{path: path, now: s.now}
	if s.policies.riskCapital != nil {
		s.policies.riskCapital.SetObserveConfirmedFlows(s.observeConfirmedFlows)
	}
}

func (st *nudgeStateStore) bindCore(ctx context.Context, core *corestore.Store) error {
	if st == nil || core == nil {
		return fmt.Errorf("governance nudge SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKindNudges)
	if err != nil {
		return fmt.Errorf("load governance nudge state from SQLite: %w", err)
	}
	state := nudgeStateFileV1{Version: governanceNudgeStateVersion}
	revision := int64(0)
	if ok {
		if err := json.Unmarshal(doc.JSON, &state); err != nil || state.Version != governanceNudgeStateVersion {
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
	st.core, st.revision, st.loaded = core, revision, true
	st.loadErr, st.fault = false, false
	st.state = cloneNudgeState(state)
	st.committed = cloneNudgeState(state)
	st.mu.Unlock()
	return nil
}

func normalizeNudgeState(persisted *nudgeStateFileV1) {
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

func (st *nudgeStateStore) loadLocked() {
	if st.loaded {
		return
	}
	st.loaded = true
	st.state = nudgeStateFileV1{Version: governanceNudgeStateVersion}
	st.committed = cloneNudgeState(st.state)
	if strings.TrimSpace(st.path) == "" {
		st.loadErr = true
		return
	}
	raw, err := os.ReadFile(st.path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		st.loadErr = true
		return
	}
	var persisted nudgeStateFileV1
	if json.Unmarshal(raw, &persisted) != nil || persisted.Version != governanceNudgeStateVersion {
		st.loadErr = true
		return
	}
	normalizeNudgeState(&persisted)
	st.state = persisted
	st.committed = cloneNudgeState(persisted)
}

func (st *nudgeStateStore) persistLocked() error {
	if st.loadErr || (st.core == nil && strings.TrimSpace(st.path) == "") {
		st.fault = true
		st.state = cloneNudgeState(st.committed)
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	st.state.Version = governanceNudgeStateVersion
	raw, err := json.Marshal(st.state)
	if err != nil {
		st.fault = true
		st.state = cloneNudgeState(st.committed)
		return err
	}
	if st.core != nil {
		saved, err := st.core.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: stateKindNudges,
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
	writeState := st.writeState
	if writeState == nil {
		writeState = stateio.WritePrivateStateAtomic
	}
	if err := writeState(st.path, raw); err != nil {
		st.fault = true
		st.state = cloneNudgeState(st.committed)
		return err
	}
	st.committed = cloneNudgeState(st.state)
	st.fault = false
	return nil
}

func (st *nudgeStateStore) healthOK() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	return !st.loadErr && !st.fault && (st.core == nil || st.core.Health().Ready)
}

func (st *nudgeStateStore) recordShadow(policyIdentity, latchEpisode string, riskIncreasing, exempt, wouldBlock bool) error {
	if st == nil {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	policyIdentity = strings.TrimSpace(policyIdentity)
	latchEpisode = strings.TrimSpace(latchEpisode)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.loadErr {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	before := cloneNudgeState(st.state)
	occurredAt := time.Now().UTC()
	if st.now != nil {
		occurredAt = st.now().UTC()
	}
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

func (st *nudgeStateStore) shadowObservation(policyIdentity, latchEpisode string, open bool) (*risk.NudgeCandidate, int) {
	if st == nil || !open {
		return nil, 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	shadow := st.state.Shadow
	if st.loadErr || st.fault || shadow.Count <= 0 || shadow.PolicyIdentity != policyIdentity || shadow.LatchEpisode != latchEpisode {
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

// observeConfirmedFlows is called only from the successful retained-statement
// incorporation path. The first process-reminder observation creates a coverage watermark
// and baselines existing rows without creating a historical notification
// flood. Later content identities become durable one-shot facts.
func (st *nudgeStateStore) observeConfirmedFlows(snapshot riskcapital.NudgeConfirmedFlowSnapshot) error {
	if st == nil || !snapshot.ProcessReminders || strings.TrimSpace(snapshot.ReportIdentity) == "" {
		return nil
	}
	now := time.Now().UTC()
	if st.now != nil {
		now = st.now().UTC()
	}
	rows := normalizeOpaqueIdentities(snapshot.ConfirmedRows)
	current := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		current[row] = struct{}{}
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	before := cloneNudgeState(st.state)
	if st.loadErr {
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
		st.state.ConfirmedEvents = append(st.state.ConfirmedEvents, nudgeConfirmedEventState{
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

func cloneNudgeState(state nudgeStateFileV1) nudgeStateFileV1 {
	cloned := state
	if state.ConfirmedCoverage != nil {
		coverage := *state.ConfirmedCoverage
		coverage.KnownRows = append([]string(nil), state.ConfirmedCoverage.KnownRows...)
		coverage.CurrentRows = append([]string(nil), state.ConfirmedCoverage.CurrentRows...)
		cloned.ConfirmedCoverage = &coverage
	}
	cloned.ConfirmedEvents = append([]nudgeConfirmedEventState(nil), state.ConfirmedEvents...)
	return cloned
}

func (st *nudgeStateStore) confirmedSnapshotContext(ctx context.Context, currentRows []string) (*rpc.NudgeConfirmedFlowCoverage, []nudgeConfirmedEventState, bool, error) {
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
	st.loadLocked()
	if st.loadErr || st.fault || st.state.ConfirmedCoverage == nil {
		return nil, nil, false, nil
	}
	coverageState := st.state.ConfirmedCoverage
	coverage := &rpc.NudgeConfirmedFlowCoverage{
		CoverageFrom: coverageState.CoverageFrom,
	}
	events := make([]nudgeConfirmedEventState, 0, len(st.state.ConfirmedEvents))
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

func nudgePolicyIdentity(c *risk.Constitution) string {
	if c == nil {
		return ""
	}
	return stateio.OpaqueIdentity("risk-policy", c.EffectiveFingerprintKey())
}

// migratePolicyIdentity preserves an existing shadow counter only when the
// accepted document proves its exact old provenance. It changes no receipts or
// permissions. Unmatched historical identities are never treated as aliases.
func (st *nudgeStateStore) migratePolicyIdentity(c *risk.Constitution) error {
	if st == nil || c == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.loadErr {
		return fmt.Errorf("governance nudge persistence is unavailable")
	}
	if st.state.Shadow.PolicyIdentity != stateio.OpaqueIdentity("risk-policy", c.FingerprintKey()) {
		return nil
	}
	st.state.Shadow.PolicyIdentity = nudgePolicyIdentity(c)
	return st.persistLocked()
}

type nudgeAuthorityState struct {
	riskPolicyEvaluation
	policyIdentity string
	policyHealth   rpc.NudgeInputHealth
	pinsReadable   bool
	// eligible is the current, validated base policy authority used by
	// version-independent facts (policy drift, capital latch/shadow, and
	// reconciliation exceptions). Cadence and confirmed-flow features have
	// narrower gates so a missing process-reminder field cannot suppress an
	// unrelated risk fact.
	eligible              bool
	cadenceEligible       bool
	confirmedFlowEligible bool
}

func (s *Server) governanceMonthlyPulseForAuthority(authority nudgeAuthorityState, constitution *risk.Constitution, _ *rpc.ReconResult, now time.Time) risk.MonthlyPulseEvaluation {
	if constitution == nil || !constitution.Semantics().ProcessReminders {
		return risk.MonthlyPulseEvaluation{}
	}
	identity := nudgePolicyIdentity(constitution)
	// Without require_signoff the pins are informational disclosure, so a
	// changed or unpinned sibling never holds the pulse open.
	pinsClean := !constitution.SignoffRequired() || policyPinsReady(authority.report.Inventory)
	return risk.EvaluateMonthlyPulse(risk.MonthlyPulseInput{
		Now: now, Cadence: constitution.Cadence, PolicyFingerprint: identity,
		PolicyEvidenceReady: authority.cadenceEligible && authority.policyIdentity == identity && pinsClean,
	})
}

// currentNudgeAuthority builds the governance view from the daemon's current
// manager state in one read. A retained last-good constitution is not current
// authority when the file is absent, errored, drifted, stale, or internally
// inconsistent.
func (s *Server) currentNudgeAuthority(now time.Time) nudgeAuthorityState {
	return s.nudgeAuthorityForPolicy(s.acceptedRiskPolicy(now), now)
}

func (s *Server) nudgeAuthorityForPolicy(evaluation riskPolicyEvaluation, now time.Time) nudgeAuthorityState {
	now = now.UTC()
	unavailable := rpc.NudgeInputHealth{Status: rpc.NudgeInputStatusUnavailable, Reason: rpc.NudgeHealthReasonSourceUnavailable, AsOf: now}
	state := nudgeAuthorityState{riskPolicyEvaluation: evaluation, policyHealth: unavailable}
	mgr := evaluation.manager
	lastFingerprint, reloadInterval := mgr.fingerprint, mgr.reloadInterval
	if mgr.policy != nil {
		state.policyIdentity = nudgePolicyIdentity(mgr.policy)
	}

	healthAt := mgr.lastCheckedAt.UTC()
	if healthAt.IsZero() || healthAt.After(now) {
		healthAt = now
	}
	setHealth := func(status, reason string) {
		state.policyHealth = rpc.NudgeInputHealth{Status: status, Reason: reason, AsOf: healthAt}
	}
	switch mgr.status {
	case rpc.RiskPolicyStatusAbsent:
		setHealth(rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
		return state
	case rpc.RiskPolicyStatusDrift:
		setHealth(rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
		return state
	case rpc.RiskPolicyStatusError:
		setHealth(rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
		return state
	case rpc.RiskPolicyStatusActive:
	default:
		setHealth(rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
		return state
	}
	if mgr.source != "file" || mgr.policy == nil {
		setHealth(rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
		return state
	}
	if mgr.loadedAt.IsZero() || mgr.loadedAt.After(now) || mgr.lastCheckedAt.After(now) {
		setHealth(rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
		return state
	}
	freshFor := max(2*reloadInterval, time.Minute)
	if mgr.lastCheckedAt.IsZero() || now.Sub(mgr.lastCheckedAt) > freshFor {
		setHealth(rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
		return state
	}
	baseUnapproved := false
	for _, key := range state.report.Unapproved {
		if !strings.HasPrefix(key, "cadence.nudges.") && !strings.HasPrefix(key, "cadence.monthly.") {
			baseUnapproved = true
			break
		}
	}
	if baseUnapproved {
		setHealth(rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
		return state
	}
	if err := mgr.policy.Validate(); err != nil || mgr.policy.FingerprintKey() == "" || mgr.policy.FingerprintKey() != lastFingerprint {
		setHealth(rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
		return state
	}
	state.pinsReadable = policyPinsReadable(state.report.Inventory, false)
	if !mgr.policy.Semantics().StatementReconciliation {
		setHealth(rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
		return state
	}
	setHealth(rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	state.eligible = true
	state.confirmedFlowEligible = mgr.policy.Semantics().ProcessReminders
	// Cadence keys all default in code (machine timezone, code schedule);
	// authored overrides are validated at load, so a healthy current-format policy is
	// always cadence-eligible.
	state.cadenceEligible = state.confirmedFlowEligible && len(state.report.Unapproved) == 0
	return state
}

// observeConfirmedFlows is the governance-only adapter around successful
// capital incorporation. Capital truth remains installed regardless of this
// advisory check; coverage advances only under current healthy process-reminder evidence
// and fresh, fully healthy broker-backed statement evidence.
func (s *Server) observeConfirmedFlows(snapshot riskcapital.NudgeConfirmedFlowSnapshot) {
	if s == nil || s.policies.nudges == nil {
		return
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	authority := s.currentNudgeAuthority(now)
	if !authority.confirmedFlowEligible || !snapshot.ProcessReminders ||
		snapshot.PolicyIdentity != authority.policyIdentity || snapshot.ReportStatus != rpc.ReconStatusActive ||
		!snapshot.StatementsHealthy || strings.TrimSpace(snapshot.ReportIdentity) == "" || snapshot.StatementAsOf.IsZero() ||
		snapshot.StatementAsOf.After(now) || reconReportStale(authority.policy, &rpc.ReconResult{StatementAsOf: snapshot.StatementAsOf}, now) {
		return
	}
	_ = s.policies.nudges.observeConfirmedFlows(snapshot)
}

func confirmedFlowContentIdentity(row rpc.ReconException) string {
	amount := ""
	if row.AmountBase != nil {
		amount = strconv.FormatFloat(*row.AmountBase, 'g', -1, 64)
	}
	return stateio.OpaqueIdentity("confirmed-flow", row.LineID, row.Category, row.Type,
		row.Description, row.ValueDate.UTC().Format(time.RFC3339Nano), amount)
}

func (s *Server) handleNudgesSnapshot(ctx context.Context, req *rpc.Request) (*rpc.NudgesSnapshotResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Params) > 0 {
		var p rpc.NudgesSnapshotParams
		if err := decodeFor(api.NudgesSnapshot, req.Params, &p); err != nil {
			return nil, err
		}
	}
	var shadowInput alertshadow.NudgeInput
	result, err := s.composeNudgesSnapshotContextWithAuthority(ctx, &shadowInput)
	if err != nil {
		return nil, err
	}
	// The custom RPC marshal is a mandatory safety boundary: it validates
	// timestamps/coverage and replaces every display field with canonical copy.
	wire, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("marshal nudge snapshot: %w", err)
	}
	var canonical rpc.NudgesSnapshotResult
	if err := json.Unmarshal(wire, &canonical); err != nil {
		return nil, fmt.Errorf("decode canonical nudge snapshot: %w", err)
	}
	shadowInput.Snapshot = canonical
	s.observeNudgesAlertShadow(ctx, shadowInput)
	return &canonical, nil
}

// composeNudgesSnapshotContextWithAuthority captures the exact policy,
// nudge-store health, and broker scope used by this composition for the
// source-neutral alert producer. This avoids later independent reads racing a
// policy reload, persistence fault, or account/mode transition after the
// snapshot was built.
func (s *Server) composeNudgesSnapshotContextWithAuthority(ctx context.Context, shadowInput *alertshadow.NudgeInput) (rpc.NudgesSnapshotResult, error) {
	now := time.Now().UTC()
	if s != nil && s.now != nil {
		now = s.now().UTC()
	}
	result := rpc.NudgesSnapshotResult{AsOf: now, Candidates: []rpc.NudgeCandidate{}}
	unavailable := nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	result.SourceHealth = rpc.NudgeSourceHealth{
		Policy: unavailable, Reconciliation: unavailable, Capital: unavailable,
		Pins: unavailable, Cadence: unavailable,
		ConfirmedFlow: nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonCoverageUnavailable),
	}
	authority := s.currentNudgeAuthority(now)
	if shadowInput != nil {
		storeHealth := s.nudgeStoreHealth(now)
		scope, _ := alertshadow.NewBrokerScope(s.currentBrokerStateScope())
		*shadowInput = alertshadow.NudgeInput{
			PolicyFingerprint: rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: authority.policyIdentity},
			StoreHealth:       storeHealth,
			Scope:             scope,
		}
	}
	result.SourceHealth.Policy = authority.policyHealth
	if authority.policyHealth.Status == rpc.NudgeInputStatusInactive {
		if err := s.composeInactiveNudges(ctx, &result, authority, now); err != nil {
			return rpc.NudgesSnapshotResult{}, err
		}
		return result, nil
	}
	if authority.policyHealth.Status != rpc.NudgeInputStatusOK {
		return result, nil
	}
	policy := authority.policy
	composeNudgePins(&result, authority, now)
	switch {
	case !policy.Semantics().ProcessReminders:
		result.SourceHealth.Cadence = nudgeHealthAt(now, rpc.NudgeInputStatusInactive, rpc.NudgeHealthReasonProcessRemindersNotEnabled)
	case !authority.cadenceEligible:
		result.SourceHealth.Cadence = nudgeHealthAt(now, rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonCadenceUnapproved)
	default:
		result.SourceHealth.Cadence = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
	if s.policies.riskCapital != nil {
		s.composeNudgeCapital(&result, authority, now)
	}

	var report *rpc.ReconResult
	if s.policies.riskCapital != nil {
		var err error
		report, err = s.buildReconReportContext(ctx)
		if err != nil {
			return rpc.NudgesSnapshotResult{}, err
		}
	}
	currentConfirmed := []string(nil)
	if report != nil {
		result.Reconciliation = &report.Automation
		for _, row := range report.Confirmed {
			currentConfirmed = append(currentConfirmed, confirmedFlowContentIdentity(row))
		}
		result.SourceHealth.Reconciliation = nudgeReconciliationHealth(policy, report, now)
		unresolved, occurredAt := reconcileNudgeIdentities(report)
		if candidate := risk.EvaluateReconcileException(unresolved, occurredAt); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		}
	}
	if err := s.composeNudgeConfirmedFlow(ctx, &result, authority, report, currentConfirmed); err != nil {
		return rpc.NudgesSnapshotResult{}, err
	}

	monthly := s.governanceMonthlyPulseForAuthority(authority, policy, report, now)
	if monthly.Candidate != nil {
		result.Candidates = append(result.Candidates, rpcNudgeCandidate(monthly.Candidate))
	}

	sort.Slice(result.Candidates, func(i, j int) bool {
		if result.Candidates[i].Kind != result.Candidates[j].Kind {
			return result.Candidates[i].Kind < result.Candidates[j].Kind
		}
		return result.Candidates[i].Fingerprint < result.Candidates[j].Fingerprint
	})
	if err := ctx.Err(); err != nil {
		return rpc.NudgesSnapshotResult{}, err
	}
	return result, nil
}

// nudgeHealthAt is one input's health row as of the composition's instant.
func nudgeHealthAt(now time.Time, status, reason string) rpc.NudgeInputHealth {
	return rpc.NudgeInputHealth{Status: status, Reason: reason, AsOf: now}
}

// nudgeStoreHealth is the health of the nudge store itself.
func (s *Server) nudgeStoreHealth(now time.Time) rpc.NudgeInputHealth {
	if s == nil || s.policies.nudges == nil {
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	}
	if s.policies.nudges.healthOK() {
		return nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
	return nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
}

// nudgeCapitalHealth grades the capital evidence: an unapproved policy first,
// then an equity reading that is missing or stale.
func nudgeCapitalHealth(capital rpc.CapitalStateReport, now time.Time) rpc.NudgeInputHealth {
	switch {
	case capital.Tier == risk.CapitalTierUnapproved:
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
	case capital.EquityAsOf.IsZero():
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	case capital.EquityStale:
		return nudgeHealthAt(now, rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
	default:
		return nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
}

// nudgeReconciliationHealth grades the reconciliation report by its status
// and, while active, by the age of its statement.
func nudgeReconciliationHealth(policy *risk.Constitution, report *rpc.ReconResult, now time.Time) rpc.NudgeInputHealth {
	switch report.Status {
	case rpc.ReconStatusActive:
		if reconReportStale(policy, report, now) {
			return nudgeHealthAt(now, rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
		}
		return nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	case rpc.ReconStatusUnapproved:
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
	case rpc.ReconStatusUnavailable:
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	default:
		return nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
	}
}

// composeInactiveNudges fills the source health while the policy's process
// reminders are off. No candidate is raised; the capital and reconciliation
// evidence is still reported.
func (s *Server) composeInactiveNudges(ctx context.Context, result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, now time.Time) error {
	inactive := nudgeHealthAt(now, rpc.NudgeInputStatusInactive, rpc.NudgeHealthReasonProcessRemindersNotEnabled)
	result.SourceHealth.Cadence = inactive
	result.SourceHealth.ConfirmedFlow = inactive
	if authority.pinsReadable {
		result.SourceHealth.Pins = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
	if s.policies.riskCapital == nil {
		return nil
	}
	result.SourceHealth.Capital = nudgeCapitalHealth(authority.report.Capital, now)
	report, err := s.buildReconReportContext(ctx)
	if err != nil {
		return err
	}
	result.Reconciliation = &report.Automation
	result.SourceHealth.Reconciliation = nudgeReconciliationHealth(authority.policy, report, now)
	return nil
}

// composeNudgePins raises the policy-drift candidate when a pinned policy
// differs from the live one and the policy requires sign-off.
func composeNudgePins(result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, now time.Time) {
	inventory := authority.report.Inventory
	var mismatches []risk.NudgePinMismatch
	for _, pin := range inventory {
		switch pin.Status {
		case "match":
		case "drift":
			mismatches = append(mismatches, risk.NudgePinMismatch{
				Policy: pin.Policy, PinnedID: pin.PinnedID, PinnedVersion: pin.PinnedVersion,
				LiveID: pin.LiveID, LiveVersion: pin.LiveVersion,
			})
		}
	}
	if authority.pinsReadable {
		result.SourceHealth.Pins = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	} else {
		result.SourceHealth.Pins = nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	}
	if authority.pinsReadable && authority.policy.SignoffRequired() {
		if candidate := risk.EvaluatePolicyDrift(mismatches, stableNudgeTime(authority.loadedAt, now)); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		}
	}
}

// composeNudgeCapital grades the capital evidence and raises the candidates
// that rest on it: the drawdown latch, the shadow observation and a
// reconciliation coming due.
func (s *Server) composeNudgeCapital(result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, now time.Time) {
	policy, capital := authority.policy, authority.report.Capital
	result.SourceHealth.Capital = nudgeCapitalHealth(capital, now)
	latchOpen, latchEpisode, latchedAt := authority.capitalNudge.LatchOpen, authority.capitalNudge.Episode, authority.capitalNudge.OccurredAt
	if candidate := risk.EvaluateDrawdownLatched(latchEpisode, latchOpen, latchedAt); candidate != nil {
		result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		if result.Context == nil {
			result.Context = &rpc.NudgeSnapshotContext{}
		}
		result.Context.Drawdown = &rpc.NudgeDrawdownSummary{Tier: rpc.NudgeDrawdownTierBlock, ConsumedPct: capital.ConsumedPct}
	}
	if s.policies.nudges != nil {
		if candidate, count := s.policies.nudges.shadowObservation(authority.policyIdentity, latchEpisode, latchOpen); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
			if result.Context == nil {
				result.Context = &rpc.NudgeSnapshotContext{}
			}
			result.Context.Shadow = &rpc.NudgeShadowSummary{Count: count}
		}
	}
	clock := s.policies.riskCapital.UnreconciledClockForScope(policy, now, authority.scope)
	if authority.cadenceEligible && clock.Approved && !clock.Deadline.IsZero() {
		if candidate := risk.EvaluateReconcileDue(risk.ReconcileDueInput{
			Now: now, Deadline: clock.Deadline,
			WarningDays: new(policy.Cadence.ResolvedReconcileWarningDays()),
		}); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		}
	}
}

// composeNudgeConfirmedFlow grades the coverage of confirmed cash movements
// against the reconciliation report they come from.
func (s *Server) composeNudgeConfirmedFlow(ctx context.Context, result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, report *rpc.ReconResult, currentConfirmed []string) error {
	policy, now := authority.policy, result.AsOf
	if !authority.confirmedFlowEligible {
		result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusInactive, rpc.NudgeHealthReasonProcessRemindersNotEnabled)
	} else if s.policies.nudges != nil && s.policies.nudges.healthOK() {
		coverage, _, established, err := s.policies.nudges.confirmedSnapshotContext(ctx, currentConfirmed)
		if err != nil {
			return err
		}
		if established {
			result.ConfirmedFlowCoverage = coverage
			switch {
			case report == nil || report.Status == rpc.ReconStatusUnavailable:
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
			case report.Status != rpc.ReconStatusActive:
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
			case reconReportStale(policy, report, now):
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
			default:
				// Statement-confirmed cash movements emit NO candidate: the
				// statement is the confirmation, the capital state has already
				// credited the flow, and the journal remembers it permanently.
				// The daily brief's capital-events row carries the awareness.
				// Nothing the authority already
				// proved may stand as a pending confirmation, however briefly.
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
			}
		}
	} else if s.policies.nudges != nil {
		result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
	}
	return nil
}

func stableNudgeTime(preferred, fallback time.Time) time.Time {
	if preferred.IsZero() || preferred.After(fallback) {
		return fallback
	}
	return preferred
}

func reconReportStale(policy *risk.Constitution, report *rpc.ReconResult, now time.Time) bool {
	rc := reconcile.PolicyOf(policy)
	return rc == nil || report == nil || report.StatementAsOf.IsZero() || report.StatementAsOf.After(now) ||
		now.Sub(report.StatementAsOf) > time.Duration(*rc.MaxReportAgeDays)*24*time.Hour
}

func reconcileNudgeIdentities(report *rpc.ReconResult) ([]risk.ReconcileExceptionIdentity, time.Time) {
	if report == nil {
		return nil, time.Time{}
	}
	rows := make([]risk.ReconcileExceptionIdentity, 0, report.Unresolved)
	var occurredAt time.Time
	for _, row := range report.Exceptions {
		if row.Dismissed {
			continue
		}
		material := []string{row.Category, row.ValueDate.UTC().Format(time.RFC3339Nano), row.EventAt.UTC().Format(time.RFC3339Nano)}
		if row.AmountBase != nil {
			material = append(material, strconv.FormatFloat(*row.AmountBase, 'g', -1, 64))
		}
		if row.EventAmountBase != nil {
			material = append(material, strconv.FormatFloat(*row.EventAmountBase, 'g', -1, 64))
		}
		rows = append(rows, risk.ReconcileExceptionIdentity{Kind: row.Category, Identity: row.LineID, Material: material})
		at := row.ValueDate
		if at.IsZero() {
			at = row.EventAt
		}
		if !at.IsZero() && (occurredAt.IsZero() || at.Before(occurredAt)) {
			occurredAt = at
		}
	}
	if occurredAt.IsZero() {
		occurredAt = stableNudgeTime(report.CoverageFrom, report.AsOf)
	}
	return rows, occurredAt
}

func rpcNudgeCandidate(candidate *risk.NudgeCandidate) rpc.NudgeCandidate {
	if candidate == nil {
		return rpc.NudgeCandidate{}
	}
	return rpc.NudgeCandidate{
		Fingerprint: candidate.Fingerprint, Kind: candidate.Kind, State: candidate.State,
		Severity: candidate.Severity, Title: candidate.Title, Body: candidate.Body,
		OccurredAt: candidate.OccurredAt, DueAt: candidate.DueAt,
		ExpiresAt: candidate.ExpiresAt, Destination: candidate.Destination,
	}
}
