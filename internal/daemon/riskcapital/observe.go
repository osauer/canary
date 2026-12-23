// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func (st *Store) Observe(equityBase float64, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool) bool {
	return st.ObserveWithPnL(equityBase, MandatePnLReading{}, asOf, c, scope, recoveryAllowed)
}

// ObserveWithPnL is Observe with the broker's daily P&L of the same read,
// which the mandate's flow check sets against the equity move
// (mandate_capital.go).
func (st *Store) ObserveWithPnL(equityBase float64, pnl MandatePnLReading, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool) bool {
	return st.ObserveWithValuation(equityBase, pnl, asOf, c, scope, recoveryAllowed, nil)
}

// ObserveWithValuation is ObserveWithValuationAndSession with the options
// market open.
func (st *Store) ObserveWithValuation(equityBase float64, pnl MandatePnLReading, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool, valuation *rpc.ReconRuntimeValuation) bool {
	return st.ObserveWithValuationAndSession(equityBase, pnl, asOf, c, scope, recoveryAllowed, valuation, true)
}

// ObserveWithValuationAndSession records an account equity reading and evaluates
// the drawdown brake. When optionsOpen is false (US options session closed
// under 23/5 overnight stock trading), ratcheting high-water marks (drawdown
// peak and mandate HWM) stay frozen once seeded so mixed overnight marks cannot
// manufacture a phantom peak, while the drawdown brake latch and automatic
// release stay live 24/7.
func (st *Store) ObserveWithValuationAndSession(equityBase float64, pnl MandatePnLReading, asOf time.Time, c *risk.Constitution, scope stateio.BrokerScope, recoveryAllowed bool, valuation *rpc.ReconRuntimeValuation, optionsOpen bool) bool {
	if st == nil || equityBase <= 0 || math.IsNaN(equityBase) || math.IsInf(equityBase, 0) || asOf.IsZero() {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()

	now := st.now()
	if st.core != nil {
		// Preserve the existing live-only observation guard before selecting a
		// document. A paper observation cannot even create a live-like ladder.
		if !brokerScopeConcrete(scope) || scope.Mode != rpc.AccountModeLive {
			return false
		}
		if err := st.selectScopeLocked(scope); err != nil {
			return false
		}
	}
	if reason := st.observationScopeRejectionLocked(scope); reason != "" {
		st.journalScopeRejectionLocked(scope, equityBase, asOf, reason, c, now)
		return false
	}
	if asOf.After(now) || asOf.Before(st.state.LastEquityAsOf) {
		return false
	}
	force := false
	if st.state.GenesisAt.IsZero() {
		st.state.GenesisAt = now.UTC()
		force = true
	}
	if st.state.AccountID == "" {
		// The binding must hit disk immediately: until it persists, a
		// mis-pinned daemon sharing this state dir could adopt instead.
		st.state.AccountID = scope.Account
		st.state.AccountMode = scope.Mode
		st.state.Broker = scope.BrokerField()
		force = true
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "capital_state_scoped",
			"account": scope.Account, "account_mode": scope.Mode,
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
	}
	st.state.LastEquityBase = equityBase
	st.state.LastEquityAsOf = asOf
	if st.state.DailyEquity == nil {
		st.state.DailyEquity = make(map[string]float64)
	}
	dayKey := asOf.UTC().Format("2006-01-02")
	_, alreadyObservedToday := st.state.DailyEquity[dayKey]
	if !alreadyObservedToday {
		// The day's first reading triggers a reconciliation pass in the
		// caller; commit it at once so a restart cannot report it twice.
		force = true
	}
	st.state.DailyEquity[dayKey] = equityBase
	if valuation != nil && valuation.AsOf.Equal(asOf) && valuation.EquityBase == equityBase {
		if st.state.DailyValuation == nil {
			st.state.DailyValuation = map[string]rpc.ReconRuntimeValuation{}
		}
		// The latest complete sample is the day's evidence. An incomplete one
		// (a frame stamped after the read, near midnight) replaces only another
		// incomplete one; otherwise the day's statement could never compare.
		if previous, ok := st.state.DailyValuation[dayKey]; !ok || valuation.Reason == "" || previous.Reason != "" {
			st.state.DailyValuation[dayKey] = CloneReconValuation(*valuation)
		}
	}
	cutoff := now.UTC().Add(-riskCapitalDailySampleKeep)
	cutoff = time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)
	for day := range st.state.DailyEquity {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil || parsed.Before(cutoff) {
			delete(st.state.DailyEquity, day)
			delete(st.state.DailyValuation, day)
		}
	}

	flows, _, _ := st.effectiveFlowsLocked(c)
	if st.observeMandateWithSessionLocked(c, equityBase, pnl, asOf, flows, now, optionsOpen) {
		force = true
	}
	adjusted := equityBase - flows
	// Freeze peak ratcheting while US options are closed (23/5 mixed-mark
	// policy). Initial seeding still
	// succeeds so the 24/7 drawdown brake has a baseline on a brand-new store.
	if !st.state.Seeded || (optionsOpen && adjusted > st.state.AdjustedPeakBase) {
		// Every peak ratchet is journaled: the peak is monotonic runtime
		// state that a single bad equity observation (e.g. a reconnect-window
		// glitch) can poison, and an unexplained jump must be diagnosable
		// after the fact from the journal alone.
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "adjusted_peak_advanced",
			"from_base": st.state.AdjustedPeakBase, "to_base": adjusted,
			"seed": !st.state.Seeded, "equity_base": equityBase, "equity_as_of": asOf.UTC(),
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
		st.state.Seeded = true
		st.state.AdjustedPeakBase = adjusted
		st.state.PeakAsOf = asOf
		force = true
	}
	// The stored peak above is the brake's own; which peak the brake measures
	// from (brakePeakLocked) is journaled whenever it changes, with both
	// figures, so the block point never moves without a line saying so.
	if brakePeak, _, fromMandate := st.brakePeakLocked(c); fromMandate != st.state.BrakePeakFromMandate {
		entry := map[string]any{
			"version": 1, "at": now.UTC(), "kind": "brake_peak_source_changed",
			"source": "stored", "brake_peak_base": brakePeak, "stored_peak_base": st.state.AdjustedPeakBase,
			"equity_base": equityBase, "equity_as_of": asOf.UTC(),
			"policy_fingerprint": ConstitutionFingerprint(c),
		}
		if fromMandate {
			entry["source"] = "mandate"
		}
		if mark, _, ok := st.mandateBrakeMarkLocked(c); ok {
			entry["mandate_peak_base"] = mark
		}
		st.appendPolicyJournalLocked(entry)
		st.state.BrakePeakFromMandate = fromMandate
		force = true
	}

	obs := risk.CapitalObservation{EquityBase: equityBase, AsOf: asOf}
	runtime := st.runtimeLocked(c, now)
	// Recovery is a fresh evaluation against the same peak and flows. Keep
	// the persisted brake until usable evidence proves the breach has ended.
	if recoveryAllowed && c.ReleasesAutomatically() && c.Validate() == nil && st.state.BlockLatched && !asOf.Before(st.state.LatchedAt) {
		current := runtime
		current.BlockLatched, current.LatchProvisional = false, false
		recovery := risk.EvaluateCapital(c, current, &obs, now)
		if (recovery.Tier == risk.CapitalTierOK || recovery.Tier == risk.CapitalTierWarn) &&
			recovery.ConsumedPct != nil && !math.IsNaN(*recovery.ConsumedPct) && !math.IsInf(*recovery.ConsumedPct, 0) &&
			c.Drawdown.BlockConsumedPct != nil && *recovery.ConsumedPct < *c.Drawdown.BlockConsumedPct {
			st.appendPolicyJournalLocked(map[string]any{
				"version": 1, "at": now.UTC(), "kind": "drawdown_latch_recovered",
				"latched_at": st.state.LatchedAt, "episode_seq": st.state.LatchEpisodeSeq,
				"was_provisional": st.state.LatchProvisional, "latch_consumed_pct": st.state.LatchConsumedPct,
				"consumed_pct": recovery.ConsumedPct, "block_consumed_pct": c.Drawdown.BlockConsumedPct,
				"equity_as_of": asOf.UTC(), "adjusted_peak_base": runtime.AdjustedPeakBase,
				"policy_fingerprint": ConstitutionFingerprint(c),
			})
			st.state.BlockLatched, st.state.LatchProvisional = false, false
			st.state.LatchedAt = time.Time{}
			st.state.LatchConsumedPct, st.state.LatchEquityBase = 0, 0
			runtime.BlockLatched, runtime.LatchProvisional = false, false
			force = true
		}
	}
	v := risk.EvaluateCapital(c, runtime, &obs, now)
	if v.Tier == risk.CapitalTierBlock && !st.state.BlockLatched && v.ConsumedPct != nil {
		st.state.LatchEpisodeSeq++
		st.state.BlockLatched = true
		st.state.LatchedAt = now.UTC()
		st.state.LatchConsumedPct = *v.ConsumedPct
		// Engagement is provisional: the breach journals and alerts now,
		// and the statement window covering the latch day later dissolves
		// it (an external flow explains the drop) or promotes it to durable.
		st.state.LatchProvisional = true
		st.state.LatchEquityBase = equityBase
		force = true
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "drawdown_block_latched",
			"consumed_pct": *v.ConsumedPct, "enforcement": constitutionEnforcement(c),
			"provisional":        true,
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
	}
	if prev := st.state.LastTier; prev != v.Tier {
		st.appendPolicyJournalLocked(map[string]any{
			"version": 1, "at": now.UTC(), "kind": "capital_tier", "from": prev, "to": v.Tier,
			"policy_fingerprint": ConstitutionFingerprint(c),
		})
		st.state.LastTier = v.Tier
		force = true
	}
	st.persistLocked(force)
	return !alreadyObservedToday
}

// observationScopeRejectionLocked names why an equity observation may not
// touch this capital state, or returns "" when it may. Fail closed: an
// unidentified session is treated exactly like a wrong one.
func (st *Store) observationScopeRejectionLocked(scope stateio.BrokerScope) string {
	if !brokerScopeConcrete(scope) {
		return "scope_unresolved"
	}
	if scope.Mode != rpc.AccountModeLive {
		return "non_live_mode"
	}
	if st.state.AccountID != "" && !strings.EqualFold(st.state.AccountID, scope.Account) {
		return "account_mismatch"
	}
	return ""
}

// journalScopeRejectionLocked records a refused observation once per
// (reason, account) per process — loud enough to diagnose, quiet enough that
// a mis-pinned daemon polling every few seconds cannot flood the journal.
func (st *Store) journalScopeRejectionLocked(scope stateio.BrokerScope, equityBase float64, asOf time.Time, reason string, c *risk.Constitution, now time.Time) {
	key := reason + "\x00" + strings.ToUpper(scope.Account)
	if st.scopeRejectionsJournaled == nil {
		st.scopeRejectionsJournaled = make(map[string]bool)
	}
	if st.scopeRejectionsJournaled[key] {
		return
	}
	st.scopeRejectionsJournaled[key] = true
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": now.UTC(), "kind": "equity_observation_rejected",
		"reason": reason, "observed_account": scope.Account, "observed_mode": scope.Mode,
		"bound_account": st.state.AccountID, "equity_base": equityBase, "equity_as_of": asOf.UTC(),
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	_ = st.persistLocked(true)
}

// CorrectPeak lowers a corrupted adjusted peak to an evidence-anchored value.
// Human-only (caller-verified); reason mandatory. It deliberately never
// touches the latch: the latch records a real engagement, and clearing it
// stays ResetDrawdown's job. Corrections may only lower the peak — higher
// peaks come exclusively from scoped observations.
func (st *Store) CorrectPeak(peakBase float64, peakAsOf time.Time, source, reason string, c *risk.Constitution) (float64, error) {
	return st.CorrectPeakForScope(peakBase, peakAsOf, source, reason, c, stateio.BrokerScope{})
}

// CorrectPeakForScope lowers the equity peak to an evidenced value and
// journals why; a higher peak only comes from an observation. It returns the
// previous peak and leaves the brake's latch alone.
func (st *Store) CorrectPeakForScope(peakBase float64, peakAsOf time.Time, source, reason string, c *risk.Constitution, scope stateio.BrokerScope) (float64, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return 0, fmt.Errorf("peak correction requires a reason")
	}
	if peakBase <= 0 {
		return 0, fmt.Errorf("peak correction requires a positive peak value")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return 0, err
		}
	}
	if !st.state.Seeded {
		return 0, fmt.Errorf("capital state is not seeded; there is no peak to correct")
	}
	from := st.state.AdjustedPeakBase
	if peakBase >= from {
		return 0, fmt.Errorf("peak correction must lower the peak (current %.2f, requested %.2f); higher peaks come from observations", from, peakBase)
	}
	now := st.now().UTC()
	st.state.AdjustedPeakBase = peakBase
	if !peakAsOf.IsZero() {
		st.state.PeakAsOf = peakAsOf
	} else {
		st.state.PeakAsOf = now
	}
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": now, "kind": "adjusted_peak_corrected",
		"from_base": from, "to_base": peakBase, "source": source, "reason": reason,
		"peak_as_of": st.state.PeakAsOf, "latch_untouched": st.state.BlockLatched,
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	if err := st.persistLocked(true); err != nil {
		return 0, err
	}
	return from, nil
}

// ApplyCapitalEvent journals a declared capital fact and folds it into the
// derived aggregates. A deposit whose effective time precedes the recorded
// peak corrects the peak downward: the peak was observed with the deposit
// already in equity, and an inflated peak would overstate drawdown against
// money that was never earned (never-inflate discipline; the symmetric
// withdrawal case cannot inflate the peak, so no correction is needed).
func (st *Store) ApplyCapitalEvent(p rpc.CapitalEventParams, origin string, refs ...*CapitalReconRef) (CapitalEventV1, error) {
	return st.ApplyCapitalEventForPolicy(p, origin, nil, refs...)
}

// ApplyCapitalEventForPolicy is ApplyCapitalEventForPolicyScope without a
// scope. It works only on a store without daemon.db; with one attached it is
// refused.
func (st *Store) ApplyCapitalEventForPolicy(p rpc.CapitalEventParams, origin string, c *risk.Constitution, refs ...*CapitalReconRef) (CapitalEventV1, error) {
	return st.ApplyCapitalEventForPolicyScope(p, origin, c, stateio.BrokerScope{}, refs...)
}

// ApplyCapitalEventForPolicyScope validates, records and applies one declared
// capital event.
func (st *Store) ApplyCapitalEventForPolicyScope(p rpc.CapitalEventParams, origin string, c *risk.Constitution, scope stateio.BrokerScope, refs ...*CapitalReconRef) (CapitalEventV1, error) {
	typ := strings.ToLower(strings.TrimSpace(p.Type))
	switch typ {
	case "deposit", "withdrawal":
		if p.AmountBase <= 0 {
			return CapitalEventV1{}, fmt.Errorf("capital event amount_base must be positive")
		}
	case "reconcile":
	default:
		return CapitalEventV1{}, fmt.Errorf("capital event type %q is invalid; use deposit, withdrawal, or reconcile", p.Type)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return CapitalEventV1{}, err
		}
	}

	now := st.now().UTC()
	ev := CapitalEventV1{
		Version: 1, At: now, Type: typ, AmountBase: p.AmountBase,
		EffectiveAt: p.EffectiveAt, Note: strings.TrimSpace(p.Note), Origin: origin,
	}
	if ev.EffectiveAt.IsZero() {
		ev.EffectiveAt = now
	}
	if ev.Type == "reconcile" {
		ev.AmountBase = 0
		if len(refs) > 0 && refs[0] != nil {
			ev.ReportID = strings.TrimSpace(refs[0].ReportID)
			ev.CoverageTo = refs[0].CoverageTo
		}
	}
	if err := st.appendCapitalEvent(ev); err != nil {
		return CapitalEventV1{}, err
	}
	switch ev.Type {
	case "deposit":
		st.cumFlowsBase += ev.AmountBase
		st.declaredEvents = append(st.declaredEvents, ev)
		if (c == nil || !c.Semantics().StatementReconciliation) && st.state.Seeded && !st.state.PeakAsOf.IsZero() && !st.state.PeakAsOf.Before(ev.EffectiveAt) {
			st.state.AdjustedPeakBase -= ev.AmountBase
		}
	case "withdrawal":
		st.cumFlowsBase -= ev.AmountBase
		st.declaredEvents = append(st.declaredEvents, ev)
	case "reconcile":
		if ev.ReportID != "" {
			if st.reconciledReportIDs == nil {
				st.reconciledReportIDs = make(map[string]struct{})
			}
			st.reconciledReportIDs[ev.ReportID] = struct{}{}
		}
		if ev.At.After(st.lastReconciledAt) {
			st.lastReconciledAt = ev.At
			st.lastReconcileReportID = ev.ReportID
			st.lastReconcileSource = rpc.ReconcileSourceHuman
			if ev.Origin == riskCapitalAutoOrigin {
				st.lastReconcileSource = rpc.ReconcileSourceAutomatic
			}
		}
		if ev.Origin == riskCapitalAutoOrigin && ev.At.After(st.lastAutoExtendedAt) {
			st.lastAutoExtendedAt = ev.At
			st.lastAutoExtendReportID = ev.ReportID
		}
	}
	if err := st.persistLocked(true); err != nil {
		return CapitalEventV1{}, err
	}
	return ev, nil
}

// ApplyAutomaticReconcile appends daemon-owned evidence while holding the
// same serialization lock as human capital events. The report id is checked
// and recorded atomically, so concurrent startup/fetch evaluations cannot
// append the same pinned report twice.
func (st *Store) ApplyAutomaticReconcile(reportID string, coverageTo time.Time) (CapitalEventV1, bool, error) {
	return st.ApplyAutomaticReconcileForScope(reportID, coverageTo, stateio.BrokerScope{})
}

// ApplyAutomaticReconcileForScope is ApplyAutomaticReconcile for one account
// and mode. The bool is false when the report was already recorded.
func (st *Store) ApplyAutomaticReconcileForScope(reportID string, coverageTo time.Time, scope stateio.BrokerScope) (CapitalEventV1, bool, error) {
	reportID = strings.TrimSpace(reportID)
	if reportID == "" {
		return CapitalEventV1{}, false, fmt.Errorf("automatic reconcile requires a report id")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return CapitalEventV1{}, false, err
		}
	}
	if _, exists := st.reconciledReportIDs[reportID]; exists {
		return CapitalEventV1{}, false, nil
	}
	now := st.now().UTC()
	ev := CapitalEventV1{
		Version: 1, At: now, Type: "reconcile", Origin: riskCapitalAutoOrigin,
		ReportID: reportID, CoverageTo: coverageTo,
	}
	if err := st.appendCapitalEvent(ev); err != nil {
		return CapitalEventV1{}, false, err
	}
	if st.reconciledReportIDs == nil {
		st.reconciledReportIDs = make(map[string]struct{})
	}
	st.reconciledReportIDs[reportID] = struct{}{}
	st.lastReconciledAt = ev.At
	st.lastReconcileReportID = reportID
	st.lastReconcileSource = rpc.ReconcileSourceAutomatic
	st.lastAutoExtendedAt = ev.At
	st.lastAutoExtendReportID = reportID
	if err := st.persistLocked(true); err != nil {
		return CapitalEventV1{}, false, err
	}
	return ev, true, nil
}

// StatementCapitalSnapshot is what broker statements say about the account's
// capital.
