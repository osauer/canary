// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

func (st *Store) Report(c *risk.Constitution, obs *risk.CapitalObservation, scope stateio.BrokerScope) rpc.CapitalStateReport {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if !brokerScopeConcrete(scope) {
			return st.unavailableScopeReportLocked(c, "capital state requires one selected broker account")
		}
		if err := st.selectScopeLocked(scope); err != nil {
			return st.unavailableScopeReportLocked(c, riskCapitalPublicScopeReason(err))
		}
	}
	return st.reportLocked(c, obs, scope)
}

func riskCapitalPublicScopeReason(err error) string {
	switch {
	case errors.Is(err, errRiskCapitalScopeUnresolved):
		return "capital state requires one selected broker account"
	case errors.Is(err, errLegacyRiskCapitalScopeUnresolved):
		return "older capital safety state has no account identity; account-scoped capital state is unavailable until it is recovered"
	default:
		return "capital state is unavailable for the selected account"
	}
}

func (st *Store) unavailableScopeReportLocked(c *risk.Constitution, reason string) rpc.CapitalStateReport {
	rep := rpc.CapitalStateReport{
		Tier: risk.CapitalTierUnknown, Enforcement: constitutionEnforcement(c),
		BoundAccount: st.state.AccountID, BlockLatched: st.state.BlockLatched,
		LatchedAt: st.state.LatchedAt, LatchProvisional: st.state.LatchProvisional,
		LatchConsumedPct: latchConsumedPct(st.state),
		Reasons:          []string{reason},
	}
	if c != nil {
		rep.BaseCurrency = c.Capital.BaseCurrency
	}
	return rep
}

// NudgeSnapshot is the capital state the governance reminders are evaluated
// on.
type NudgeSnapshot struct {
	Report     rpc.CapitalStateReport
	LatchOpen  bool
	Episode    string
	OccurredAt time.Time
}

// NudgeSnapshot captures the policy-derived capital report and latch episode
// from one state generation. Snapshot composition cannot pair an old capital
// magnitude with a reset or rearmed latch.
func (st *Store) NudgeSnapshot(c *risk.Constitution, obs *risk.CapitalObservation) NudgeSnapshot {
	return st.NudgeSnapshotForScope(c, obs, stateio.BrokerScope{})
}

// NudgeSnapshotForScope returns the reminder inputs for one account and mode.
func (st *Store) NudgeSnapshotForScope(c *risk.Constitution, obs *risk.CapitalObservation, scope stateio.BrokerScope) NudgeSnapshot {
	if st == nil {
		return NudgeSnapshot{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return NudgeSnapshot{Report: st.unavailableScopeReportLocked(c, riskCapitalPublicScopeReason(err))}
		}
	}
	if st.nudgeCaptureHook != nil {
		st.nudgeCaptureHook()
	}
	// The nudge path passes no fresh observation, so the report pairs the
	// document's own persisted equity with its own peak — self-consistent for
	// the bound account regardless of the current session. An empty scope is
	// therefore correct here, not an oversight.
	report := st.reportLocked(c, obs, stateio.BrokerScope{})
	open, episode, occurredAt := st.nudgeLatchLocked()
	return NudgeSnapshot{Report: report, LatchOpen: open, Episode: episode, OccurredAt: occurredAt}
}

func (st *Store) reportLocked(c *risk.Constitution, obs *risk.CapitalObservation, scope stateio.BrokerScope) rpc.CapitalStateReport {
	now := st.now()

	if reason := st.reportScopeMismatchLocked(scope); reason != "" {
		// No drawdown across accounts: computing this document's peak against
		// a mismatched session's equity fabricates a tier in either direction
		// (a smaller sibling equity manufactures a block, a larger one
		// collapses it to ok). The document facts stay visible and attributed
		// — a latched block must not vanish from view behind a repin — but
		// the computed magnitudes do not cross the binding.
		rep := rpc.CapitalStateReport{
			Tier:             risk.CapitalTierUnknown,
			Enforcement:      constitutionEnforcement(c),
			BoundAccount:     st.state.AccountID,
			BlockLatched:     st.state.BlockLatched,
			LatchedAt:        st.state.LatchedAt,
			LatchProvisional: st.state.LatchProvisional,
			LatchConsumedPct: latchConsumedPct(st.state),
			Reasons:          []string{reason},
		}
		if c != nil {
			rep.BaseCurrency = c.Capital.BaseCurrency
		}
		return rep
	}
	// A fresh observation with no resolvable session identity cannot be
	// attributed to the bound account; the persisted last equity below is
	// self-consistent with the document and serves instead, staleness honest.
	if obs != nil && st.state.AccountID != "" && !brokerScopeConcrete(scope) {
		obs = nil
	}
	// An undated figure (the cached account fallback after a failed read) is
	// no observation; the persisted, dated equity serves instead.
	if obs != nil && obs.AsOf.IsZero() {
		obs = nil
	}

	if obs == nil && st.state.LastEquityBase > 0 {
		obs = &risk.CapitalObservation{EquityBase: st.state.LastEquityBase, AsOf: st.state.LastEquityAsOf}
	}
	_, statementFlows, flowSource := st.effectiveFlowsLocked(c)
	v := risk.EvaluateCapital(c, st.runtimeLocked(c, now), obs, now)

	rep := rpc.CapitalStateReport{
		Tier:                     v.Tier,
		Enforcement:              constitutionEnforcement(c),
		BoundAccount:             st.state.AccountID,
		EquityStale:              v.EquityStale,
		EffectiveRiskCapitalBase: v.EffectiveRiskCapitalBase,
		DrawdownBase:             v.DrawdownBase,
		ConsumedPct:              v.ConsumedPct,
		BlockLatched:             st.state.BlockLatched,
		LatchedAt:                st.state.LatchedAt,
		LatchProvisional:         st.state.LatchProvisional,
		LatchConsumedPct:         latchConsumedPct(st.state),
		LastReconciledAt:         st.lastReconciledAt,
		LastReconcileReportID:    st.lastReconcileReportID,
		LastReconcileSource:      st.lastReconcileSource,
		ReconcileStale:           v.ReconcileStale,
		Reasons:                  v.Reasons,
	}
	declared := st.cumFlowsBase
	rep.DeclaredCumFlowsBase = &declared
	rep.FlowSource = flowSource
	if c != nil && c.Semantics().StatementReconciliation {
		rep.StatementCumFlowsBase = &statementFlows
	}
	if c != nil {
		rep.BaseCurrency = c.Capital.BaseCurrency
		if v.Tier != risk.CapitalTierUnapproved && len(c.UnapprovedKeys()) == 0 {
			if c.Drawdown.WarnConsumedPct != nil {
				w := *c.Drawdown.WarnConsumedPct
				rep.WarnPct = &w
			}
			if c.Drawdown.BlockConsumedPct != nil {
				b := *c.Drawdown.BlockConsumedPct
				rep.BlockPct = &b
			}
			if v.ConsumedPct != nil && !math.IsNaN(*v.ConsumedPct) && !math.IsInf(*v.ConsumedPct, 0) {
				if rep.WarnPct != nil {
					remWarn := math.Round((*rep.WarnPct-*v.ConsumedPct)*100) / 100
					rep.RemainingToWarnPct = &remWarn
				}
				if rep.BlockPct != nil {
					remBlock := math.Round((*rep.BlockPct-*v.ConsumedPct)*100) / 100
					rep.RemainingToBlockPct = &remBlock
					if c.Capital.DeclaredRiskCapital != nil {
						remBase := math.Round((*c.Capital.DeclaredRiskCapital*(*rep.BlockPct-*v.ConsumedPct)/100)*100) / 100
						rep.RemainingToBlockBase = &remBase
					}
				}
			}
		}
	}
	if obs != nil {
		rep.EquityBase = &obs.EquityBase
		rep.EquityAsOf = obs.AsOf
	}
	if st.state.Seeded {
		// The peak the drawdown above was measured from (brakePeakLocked).
		peak, peakAsOf, _ := st.brakePeakLocked(c)
		// Preserve the existing wire field's declared-ledger meaning. The
		// evaluator receives effectiveFlows; the additive dual-compute fields
		// disclose both inputs and FlowSource identifies the selected one.
		flows := declared
		rep.AdjustedPeakBase = &peak
		rep.PeakAsOf = peakAsOf
		rep.CumExternalFlowsBase = &flows
	}
	return rep
}

// reportScopeMismatchLocked names why the calling session may not read this
// capital document as its own, or "" when it may. Unlike observation
// rejection, an unresolved scope serves: with no session identity the report
// pairs the bound account's persisted equity with its own peak, which is
// self-consistent. The hazard this guards is a resolved session handing a
// different account's fresh equity to this document's peak (audit A1).
func (st *Store) reportScopeMismatchLocked(scope stateio.BrokerScope) string {
	if st.state.AccountID == "" || !brokerScopeConcrete(scope) {
		return ""
	}
	if !strings.EqualFold(st.state.AccountID, scope.Account) {
		return "the capital ladder is bound to another account; its drawdown is not computed against this session's equity"
	}
	if st.state.AccountMode != "" && !strings.EqualFold(st.state.AccountMode, scope.Mode) {
		return "the capital ladder is bound to another account mode; its drawdown is not computed against this session's equity"
	}
	return ""
}

// latchConsumedPct discloses the consumed share recorded at latch engagement,
// so a later data glitch inflating the live consumed percentage cannot
// retroactively misrepresent why the latch fired.
func latchConsumedPct(state StateFileV1) *float64 {
	if !state.BlockLatched || state.LatchConsumedPct == 0 {
		return nil
	}
	pct := state.LatchConsumedPct
	return &pct
}

// ActiveOverrides prunes expired overrides and returns the full record list
// (active first ordering is the caller's concern; expiry is journaled once).
func (st *Store) ActiveOverrides() []rpc.OverrideRecord {
	return st.ActiveOverridesForScope(stateio.BrokerScope{})
}

// ActiveOverridesForScope marks overdue overrides inactive, journals that, and
// returns every recorded override; check Active before relying on one.
func (st *Store) ActiveOverridesForScope(scope stateio.BrokerScope) []rpc.OverrideRecord {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return nil
		}
	}
	now := st.now()
	changed := false
	for i := range st.state.Overrides {
		o := &st.state.Overrides[i]
		if o.Active && now.After(o.ExpiresAt) {
			o.Active = false
			changed = true
			st.appendPolicyJournalLocked(map[string]any{
				"version": 1, "at": now.UTC(), "kind": "override_expired", "id": o.ID, "control": o.Control,
			})
		}
	}
	if changed {
		st.persistLocked(true)
	}
	out := make([]rpc.OverrideRecord, len(st.state.Overrides))
	copy(out, st.state.Overrides)
	return out
}

// OverridesSnapshot returns the persisted override rows without expiring or
// journaling them. Read-only compositions use this instead of ActiveOverrides,
// whose expiry maintenance is intentionally write-bearing.
func (st *Store) OverridesSnapshot() []rpc.OverrideRecord {
	return st.OverridesSnapshotForScope(stateio.BrokerScope{})
}

// OverridesSnapshotForScope returns every recorded override without expiring
// any.
func (st *Store) OverridesSnapshotForScope(scope stateio.BrokerScope) []rpc.OverrideRecord {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return nil
		}
	}
	out := make([]rpc.OverrideRecord, len(st.state.Overrides))
	copy(out, st.state.Overrides)
	return out
}

// UnreconciledClock returns the evaluator's exact deadline projection without
// mutating runtime state.
func (st *Store) UnreconciledClock(c *risk.Constitution, now time.Time) risk.UnreconciledClock {
	return st.UnreconciledClockForScope(c, now, stateio.BrokerScope{})
}

// UnreconciledClockForScope reports how long capital has gone without a
// reconciliation.
func (st *Store) UnreconciledClockForScope(c *risk.Constitution, now time.Time, scope stateio.BrokerScope) risk.UnreconciledClock {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return risk.UnreconciledClock{}
		}
	}
	var maxDays *int
	if c != nil {
		maxDays = c.Capital.MaxUnreconciledDays
	}
	rt := st.runtimeLocked(c, now)
	return risk.EvaluateUnreconciledClock(maxDays, rt.LastReconciledAt, rt.UnreconciledOverrideUntil, now)
}

// NudgeLatch returns only an opaque episode identity plus the authoritative
// open/occurred facts. It never exposes capital values or changes latch state.
func (st *Store) NudgeLatch() (open bool, episode string, occurredAt time.Time) {
	return st.NudgeLatchForScope(stateio.BrokerScope{})
}

// NudgeLatchForScope is NudgeLatch for one account and mode.
func (st *Store) NudgeLatchForScope(scope stateio.BrokerScope) (open bool, episode string, occurredAt time.Time) {
	if st == nil {
		return false, "", time.Time{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return false, "", time.Time{}
		}
	}
	return st.nudgeLatchLocked()
}

func (st *Store) nudgeLatchLocked() (open bool, episode string, occurredAt time.Time) {
	if !st.state.BlockLatched || st.state.LatchedAt.IsZero() {
		return false, "", time.Time{}
	}
	sequence := st.state.LatchEpisodeSeq
	if sequence == 0 {
		sequence = 1
	}
	return true, stateio.OpaqueIdentity("drawdown-latch", st.state.LatchedAt.UTC().Format(time.RFC3339Nano), fmt.Sprintf("%d", sequence)), st.state.LatchedAt
}

// BrakeEpisodeForScope reports how many times the drawdown brake has engaged
// and whether it is engaged now. The count only grows, so a mandate confirmed
// at a lower count predates the latest engagement.
func (st *Store) BrakeEpisodeForScope(scope stateio.BrokerScope) (episode uint64, engaged bool, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, false, err
		}
	}
	return st.state.LatchEpisodeSeq, st.state.BlockLatched, nil
}

// LastEquity returns the persisted last equity observation for the recon
// equity-divergence check; zero when never observed.
func (st *Store) LastEquity() (float64, time.Time) {
	return st.LastEquityForScope(stateio.BrokerScope{})
}

// LastEquityForScope is LastEquity for one account and mode.
func (st *Store) LastEquityForScope(scope stateio.BrokerScope) (float64, time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, time.Time{}
		}
	}
	return st.state.LastEquityBase, st.state.LastEquityAsOf
}

// DailySample returns the runtime equity sample for one UTC day key.
func (st *Store) DailySample(day string) (float64, bool) {
	return st.DailySampleForScope(day, stateio.BrokerScope{})
}

// DailySampleForScope is DailySample for one account and mode.
func (st *Store) DailySampleForScope(day string, scope stateio.BrokerScope) (float64, bool) {
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, false
		}
	}
	equity, ok := st.state.DailyEquity[day]
	return equity, ok
}

// CapitalReplayContext is the read-only snapshot the backtest replay and
// the statement reconciliation (recon_engine.go) consume.
type CapitalReplayContext struct {
	GenesisAt        time.Time
	Seeded           bool
	AdjustedPeakBase float64
	PeakAsOf         time.Time
	LatchedAt        time.Time
	CumFlowsBase     float64
	DailyEquity      map[string]float64                   // copy
	DailyValuation   map[string]rpc.ReconRuntimeValuation // deep copy
}

// ReplayContext returns an isolated copy of the runtime facts used by the
// capital-ladder backtest.
func (st *Store) ReplayContext() CapitalReplayContext {
	ctx, _ := st.ReplayContextForScope(stateio.BrokerScope{})
	return ctx
}

// ReplayContextForScope is ReplayContext for one account and mode.
func (st *Store) ReplayContextForScope(scope stateio.BrokerScope) (CapitalReplayContext, error) {
	if st == nil {
		return CapitalReplayContext{}, fmt.Errorf("risk capital store is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return CapitalReplayContext{}, err
		}
	}
	ctx := CapitalReplayContext{
		GenesisAt:        st.state.GenesisAt,
		Seeded:           st.state.Seeded,
		AdjustedPeakBase: st.state.AdjustedPeakBase,
		PeakAsOf:         st.state.PeakAsOf,
		LatchedAt:        st.state.LatchedAt,
		CumFlowsBase:     st.cumFlowsBase,
	}
	if len(st.state.DailyEquity) > 0 {
		ctx.DailyEquity = make(map[string]float64, len(st.state.DailyEquity))
		maps.Copy(ctx.DailyEquity, st.state.DailyEquity)
	}
	ctx.DailyValuation = make(map[string]rpc.ReconRuntimeValuation, len(st.state.DailyValuation))
	for day, sample := range st.state.DailyValuation {
		ctx.DailyValuation[day] = CloneReconValuation(sample)
	}
	return ctx, nil
}

// CapitalFlowEventsContext is CapitalFlowEventsContextForScope without a
// scope. It works only on a store without daemon.db; with one attached it is
// refused.
func (st *Store) CapitalFlowEventsContext(ctx context.Context, checkpoint func(string) error) ([]CapitalEventV1, error) {
	return st.CapitalFlowEventsContextForScope(ctx, checkpoint, stateio.BrokerScope{})
}

// CapitalFlowEventsContextForScope returns the declared deposits and
// withdrawals of one account and mode.
func (st *Store) CapitalFlowEventsContextForScope(ctx context.Context, checkpoint func(string) error, scope stateio.BrokerScope) ([]CapitalEventV1, error) {
	if checkpoint != nil {
		if err := checkpoint("capital_events_start"); err != nil {
			return nil, err
		}
	} else if err := ctx.Err(); err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("risk capital store is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return nil, err
		}
	}
	out := make([]CapitalEventV1, 0, len(st.capitalEvents))
	if st.core == nil {
		// Explicit legacy unit/import helper; a started daemon is core-bound.
		out = append(out, replayCapitalEvents().declaredEvents...)
		return out, nil
	}
	for _, event := range st.capitalEvents {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if event.Type == "deposit" || event.Type == "withdrawal" {
			out = append(out, event)
		}
	}
	return out, nil
}

// GovernanceEventPayloads passes no scope, so it always returns an error; use
// GovernanceEventPayloadsForScope.
func (st *Store) GovernanceEventPayloads(ctx context.Context) ([][]byte, error) {
	return st.GovernanceEventPayloadsForScope(ctx, stateio.BrokerScope{})
}

// GovernanceEventPayloadsForScope returns copies of the raw governance journal
// entries, oldest first.
func (st *Store) GovernanceEventPayloadsForScope(ctx context.Context, scope stateio.BrokerScope) ([][]byte, error) {
	if st == nil || st.core == nil {
		return nil, fmt.Errorf("risk governance SQLite authority is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if err := st.selectScopeLocked(scope); err != nil {
		return nil, err
	}
	events, err := LoadCoreEventsForScope(ctx, st.core, st.scopeKey, stateio.CoreEventRiskPolicy)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(events))
	for _, event := range events {
		out = append(out, append([]byte(nil), event.PayloadJSON...))
	}
	return out, nil
}

// LastAutoExtend is LastAutoExtendForScope without a scope. With daemon.db
// attached it returns zero values.
func (st *Store) LastAutoExtend() (string, time.Time) {
	return st.LastAutoExtendForScope(stateio.BrokerScope{})
}

// LastAutoExtendForScope returns the last report that reconciled
// automatically, and when.
func (st *Store) LastAutoExtendForScope(scope stateio.BrokerScope) (string, time.Time) {
	if st == nil {
		return "", time.Time{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return "", time.Time{}
		}
	}
	return st.lastAutoExtendReportID, st.lastAutoExtendedAt
}

// EnsureLoaded reads the persisted state if nothing has yet.
func (st *Store) EnsureLoaded() {
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
}

// ConstitutionFingerprint identifies the policy c, or is empty without one.
func ConstitutionFingerprint(c *risk.Constitution) string {
	if c == nil {
		return ""
	}
	return c.FingerprintKey()
}

func constitutionEnforcement(c *risk.Constitution) string {
	if c == nil {
		return risk.EnforcementShadow
	}
	return c.EffectiveBlockEnforcement()
}

func appendCapitalEvent(ev CapitalEventV1) error {
	path, err := stateio.DefaultTradingStatePath(CapitalEventsJournal)
	if err != nil {
		return err
	}
	if err := stateio.EnsurePrivateStateDir(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(ev)
}

// AppendRiskPolicyJournal is the legacy file-backed test/import seam. Runtime
// governance events use the Store method and daemon.db. The payload
// always carries the policy fingerprint so replay can prove which exact policy
// produced a transition. Best-effort: journaling never fails the caller.
func AppendRiskPolicyJournal(entry map[string]any) {
	path, err := stateio.DefaultTradingStatePath(RiskPolicyJournal)
	if err != nil {
		return
	}
	if err := stateio.EnsurePrivateStateDir(path); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_ = json.NewEncoder(f).Encode(entry)
}

// RecordGovernanceEvent is RecordGovernanceEventForScope without a scope. It
// works only on a store without daemon.db; with one attached it is refused.
func (st *Store) RecordGovernanceEvent(entry map[string]any) error {
	return st.RecordGovernanceEventForScope(entry, stateio.BrokerScope{})
}

// RecordGovernanceEventForScope journals one governance act and persists it
// before returning.
func (st *Store) RecordGovernanceEventForScope(entry map[string]any, scope stateio.BrokerScope) error {
	if st == nil {
		return fmt.Errorf("risk capital persistence is unavailable")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	st.appendPolicyJournalLocked(entry)
	return st.persistLocked(true)
}

// RecordDeskGovernanceEvent keeps accountless policy-manager lifecycle facts
// in the daemon scope. Account-derived tiers, dismissals, overrides, and
// capital events use RecordGovernanceEventForScope instead.
func (st *Store) RecordDeskGovernanceEvent(entry map[string]any) error {
	if st == nil {
		return fmt.Errorf("risk capital persistence is unavailable")
	}
	if st.core == nil {
		AppendRiskPolicyJournal(entry)
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	at := st.now().UTC()
	if value, ok := entry["at"].(time.Time); ok && !value.IsZero() {
		at = value.UTC()
	}
	kind := strings.TrimSpace(fmt.Sprint(entry["kind"]))
	if kind == "" {
		kind = "governance_event"
	}
	key, err := stateio.CoreStoreEventKey(context.Background(), st.core, stateio.CoreEventRiskPolicy, at, raw, 0)
	if err != nil {
		return err
	}
	projection := corestore.RiskPolicyEventProjection{
		Kind: kind, PolicyID: strings.TrimSpace(fmt.Sprint(entry["policy_id"])),
		PolicyFingerprint: strings.TrimSpace(fmt.Sprint(entry["policy_fingerprint"])),
	}
	if version, ok := integerAny(entry["policy_version"]); ok {
		projection.PolicyVersion = &version
	}
	_, err = st.core.AppendEvents(context.Background(), []corestore.EventInput{{
		ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: stateio.CoreEventRiskPolicy,
		Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon,
		OccurredAt: at, PayloadJSON: raw,
		Projection: corestore.EventProjection{RiskPolicyEvent: &projection},
	}})
	return err
}

func (st *Store) warn(format string, args ...any) {
	if st.warnf != nil {
		st.warnf(format, args...)
	}
}
