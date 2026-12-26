// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

type StatementCapitalSnapshot struct {
	Scope      stateio.BrokerScope
	FlowsBase  float64
	CoverageTo time.Time
	Flows      []ReconFlow
	// EquityDayTotals maps calendar days ("2006-01-02") to the broker
	// statement's official end-of-day equity in base currency, already
	// filtered to this reconciliation scope. The legacy-latch replay uses
	// the latch day's row as its engagement-equity reconstruction.
	EquityDayTotals     map[string]float64
	NudgeConfirmedFlows NudgeConfirmedFlowSnapshot
}

// IncorporateStatementSnapshotForScope installs one fully healthy
// reconstruction: statement-authoritative flows and coverage, the one-time R4
// peak corrections keyed by broker value dates, and — once coverage reaches
// the latch day — the provisional-latch decision.
func (st *Store) IncorporateStatementSnapshotForScope(snap StatementCapitalSnapshot, c *risk.Constitution) error {
	st.mu.Lock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(snap.Scope); err != nil {
			st.mu.Unlock()
			return err
		}
	}
	incorporated := make(map[string]struct{}, len(st.state.IncorporatedStatementLineIDs))
	for _, id := range st.state.IncorporatedStatementLineIDs {
		incorporated[id] = struct{}{}
	}
	applied := make(map[string]struct{}, len(st.state.AppliedStatementPeakCorrectionIDs))
	for _, id := range st.state.AppliedStatementPeakCorrectionIDs {
		applied[id] = struct{}{}
	}
	activation := !st.state.StatementAuthorityActive
	for _, flow := range snap.Flows {
		if _, seen := incorporated[flow.ID]; seen {
			continue
		}
		incorporated[flow.ID] = struct{}{}
		st.state.IncorporatedStatementLineIDs = append(st.state.IncorporatedStatementLineIDs, flow.ID)
		if activation || flow.AmountBase <= 0 || !st.state.Seeded || st.state.PeakAsOf.IsZero() || UTCDateAfter(flow.ValueDate, st.state.PeakAsOf) {
			continue
		}
		if _, corrected := applied[flow.ID]; corrected {
			continue
		}
		st.state.AdjustedPeakBase -= flow.AmountBase
		applied[flow.ID] = struct{}{}
		st.state.AppliedStatementPeakCorrectionIDs = append(st.state.AppliedStatementPeakCorrectionIDs, flow.ID)
	}
	st.state.StatementAuthorityActive = true
	st.state.StatementFlowsBase = snap.FlowsBase
	st.state.StatementCoverageTo = snap.CoverageTo
	st.resolveProvisionalLatchLocked(snap, c)
	st.resolveLegacyLatchLocked(snap, c)
	persistErr := st.persistLocked(true)
	persisted := persistErr == nil
	observeFlows := st.observeConfirmedFlows
	st.mu.Unlock()
	// The nudge store has its own lock and persistence boundary. Observe only
	// after capital state is installed so neither store is held while writing
	// the other, and never let advisory nudge persistence alter capital truth.
	if persisted && observeFlows != nil {
		observeFlows(snap.NudgeConfirmedFlows)
	}
	if !persisted {
		return persistErr
	}
	return nil
}

// resolveProvisionalLatchLocked decides a provisional latch once statement
// coverage includes the latch day. The engagement equity is replayed against
// statement-true flows value-dated through that day: a drop those flows
// explain dissolves the latch automatically; anything else — trading loss,
// missing policy numbers, incomplete engagement evidence — promotes it to
// confirmed. This historical replay freezes engagement equity; independently,
// With drawdown.release = automatic, Observe releases either stage when
// verified current drawdown recovers.
func (st *Store) resolveProvisionalLatchLocked(snap StatementCapitalSnapshot, c *risk.Constitution) {
	if !st.state.BlockLatched || !st.state.LatchProvisional || st.state.LatchedAt.IsZero() {
		return
	}
	if snap.CoverageTo.IsZero() || UTCDateBefore(snap.CoverageTo, st.state.LatchedAt) {
		return // the statement window cannot see the latch day yet
	}
	now := st.now().UTC()
	entry := map[string]any{
		"version": 1, "at": now, "latched_at": st.state.LatchedAt,
		"latch_consumed_pct": st.state.LatchConsumedPct, "coverage_to": snap.CoverageTo,
		"policy_fingerprint": ConstitutionFingerprint(c),
	}
	dissolve := false
	if c != nil && c.Capital.DeclaredRiskCapital != nil && c.Drawdown.BlockConsumedPct != nil && st.state.LatchEquityBase > 0 {
		flows := 0.0
		lineIDs := []string{}
		for _, flow := range snap.Flows {
			if !UTCDateAfter(flow.ValueDate, st.state.LatchedAt) {
				flows += flow.AmountBase
				lineIDs = append(lineIDs, flow.ID)
			}
		}
		peak, _, _ := st.brakePeakLocked(c)
		dd := max(peak-(st.state.LatchEquityBase-flows), 0)
		pct := dd / *c.Capital.DeclaredRiskCapital * 100
		entry["statement_flows_to_latch_base"] = flows
		entry["statement_consumed_pct"] = pct
		// The decision's evidence: which broker statement lines were replayed.
		entry["statement_line_ids"] = lineIDs
		dissolve = pct < *c.Drawdown.BlockConsumedPct
	} else {
		entry["reason"] = "policy numbers or engagement evidence incomplete; brake retained pending verified recovery"
	}
	if dissolve {
		entry["kind"] = "drawdown_latch_dissolved"
		st.state.BlockLatched = false
		st.state.LatchedAt = time.Time{}
		st.state.LatchProvisional = false
		st.state.LatchConsumedPct = 0
		st.state.LatchEquityBase = 0
	} else {
		entry["kind"] = "drawdown_latch_promoted"
		st.state.LatchProvisional = false
	}
	st.appendPolicyJournalLocked(entry)
}

// resolveLegacyLatchLocked decides a latch engaged before the two-stage
// feature existed. Such a latch carries no provisional marker and no frozen
// engagement equity, so it reads as durable — but durable is meant to be
// the OUTCOME of a statement replay that failed to explain the drop, and a
// pre-feature latch never received that replay. The broker statement's own
// end-of-day equity for the latch day reconstructs the engagement equity
// (it already reflects that day's flows, exactly as the frozen value would
// have), and the replay is otherwise identical to the provisional path:
// flows through the latch day that explain the drop below the block line
// dissolve the latch with the full evidence journaled. Anything less than
// complete evidence — no statement equity row for the exact latch day,
// missing policy numbers, coverage short of the latch day — leaves the
// latch untouched, where the human reset path still applies. A prior-day
// equity row is deliberately NOT a substitute: it predates the drop, so it
// would understate the replayed drawdown and dissolve unsafely. A
// statement-proven withdrawal must release the brake without a human
// attestation.
func (st *Store) resolveLegacyLatchLocked(snap StatementCapitalSnapshot, c *risk.Constitution) {
	if !st.state.BlockLatched || st.state.LatchProvisional || st.state.LatchedAt.IsZero() || st.state.LatchEquityBase > 0 {
		return
	}
	if snap.CoverageTo.IsZero() || UTCDateBefore(snap.CoverageTo, st.state.LatchedAt) {
		return
	}
	if c == nil || c.Capital.DeclaredRiskCapital == nil || c.Drawdown.BlockConsumedPct == nil {
		return
	}
	day := st.state.LatchedAt.UTC().Format("2006-01-02")
	equity, ok := snap.EquityDayTotals[day]
	if !ok || equity <= 0 {
		return
	}
	flows := 0.0
	lineIDs := []string{}
	for _, flow := range snap.Flows {
		if !UTCDateAfter(flow.ValueDate, st.state.LatchedAt) {
			flows += flow.AmountBase
			lineIDs = append(lineIDs, flow.ID)
		}
	}
	peak, _, _ := st.brakePeakLocked(c)
	dd := max(peak-(equity-flows), 0)
	pct := dd / *c.Capital.DeclaredRiskCapital * 100
	if pct >= *c.Drawdown.BlockConsumedPct {
		return // not explained: the latch stays durable, human path unchanged
	}
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": st.now().UTC(), "kind": "drawdown_latch_backfill_dissolved",
		"latched_at": st.state.LatchedAt, "latch_consumed_pct": st.state.LatchConsumedPct,
		"coverage_to": snap.CoverageTo, "statement_equity_day": day,
		"statement_equity_base":         equity,
		"statement_flows_to_latch_base": flows, "statement_consumed_pct": pct,
		"statement_line_ids": lineIDs,
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	st.state.BlockLatched = false
	st.state.LatchedAt = time.Time{}
	st.state.LatchConsumedPct = 0
	st.state.LatchEquityBase = 0
}

// ActivateStatementAuthorityWithoutStatements is the ForScope form without a
// scope. With daemon.db attached it does nothing, and the error is dropped.
func (st *Store) ActivateStatementAuthorityWithoutStatements() {
	_ = st.ActivateStatementAuthorityWithoutStatementsForScope(stateio.BrokerScope{})
}

// ActivateStatementAuthorityWithoutStatementsForScope makes statements the
// authority for capital flows before the first one has arrived.
func (st *Store) ActivateStatementAuthorityWithoutStatementsForScope(scope stateio.BrokerScope) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	if st.state.StatementAuthorityActive {
		return nil
	}
	st.state.StatementAuthorityActive = true
	return st.persistLocked(true)
}

// GrantOverride records a one-shot, expiring exception against one named
// control. The caller has already verified a human origin; this layer
// enforces the policy's lifetime cap and journals the grant.
func (st *Store) GrantOverride(p rpc.OverrideParams, c *risk.Constitution) (rpc.OverrideRecord, error) {
	return st.GrantOverrideForScope(p, c, stateio.BrokerScope{})
}

// GrantOverrideForScope is GrantOverride for one account and mode.
func (st *Store) GrantOverrideForScope(p rpc.OverrideParams, c *risk.Constitution, scope stateio.BrokerScope) (rpc.OverrideRecord, error) {
	rec, _, err := st.grantOverride(p, c, scope, ConsoleOverrideGrant{})
	return rec, err
}

// ConsoleOverrideGrant is the provenance of an override the owner granted on
// the device from Desk's console: the terms Canary prepared, the Desk action
// and the credential whose signature Canary verified. Zero for a grant from
// a terminal.
type ConsoleOverrideGrant struct {
	TermsID, DeskActionID, Verified string
}

// GrantConsoleOverrideForScope records an override the owner confirmed on
// the device from Desk's console. The caller has verified the device
// signature over the terms g names. Terms grant once: a retry of the same
// terms answers with the override they granted (replay true) and grants no
// second one.
func (st *Store) GrantConsoleOverrideForScope(p rpc.OverrideParams, c *risk.Constitution, scope stateio.BrokerScope, g ConsoleOverrideGrant) (rpc.OverrideRecord, bool, error) {
	if g.TermsID == "" || g.Verified == "" {
		return rpc.OverrideRecord{}, false, fmt.Errorf("a console override needs the terms and the verified device")
	}
	return st.grantOverride(p, c, scope, g)
}

// ConsoleOverrideByTerms finds the override prepared terms granted, if any.
func (st *Store) ConsoleOverrideByTerms(scope stateio.BrokerScope, termsID string) (rpc.OverrideRecord, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return rpc.OverrideRecord{}, false
		}
	}
	return st.overrideByTermsLocked(termsID)
}

func (st *Store) overrideByTermsLocked(termsID string) (rpc.OverrideRecord, bool) {
	for _, o := range st.state.Overrides {
		if termsID != "" && o.TermsID == termsID {
			return o, true
		}
	}
	return rpc.OverrideRecord{}, false
}

// ValidateOverride checks one override against the constitution: a control
// that takes a one-shot override, a reason, and hours within
// override.max_duration_hours. It returns the trimmed control and reason.
func ValidateOverride(p rpc.OverrideParams, c *risk.Constitution) (string, string, error) {
	control := strings.TrimSpace(p.Control)
	reason := strings.TrimSpace(p.Reason)
	if control == "" || reason == "" {
		return "", "", fmt.Errorf("override needs both control and reason")
	}
	if p.Hours <= 0 {
		return "", "", fmt.Errorf("override hours must be positive")
	}
	if c == nil || c.Override.MaxDurationHours == nil {
		return "", "", fmt.Errorf("override.max_duration_hours is unapproved; overrides are unavailable until the policy declares the cap")
	}
	if p.Hours > *c.Override.MaxDurationHours {
		return "", "", fmt.Errorf("override hours %d exceed override.max_duration_hours %d", p.Hours, *c.Override.MaxDurationHours)
	}
	known := false
	for _, l := range risk.ConstitutionLimits(c) {
		if l.Key == control {
			known = true
			break
		}
	}
	if !known {
		return "", "", fmt.Errorf("override control %q is not a constitution key; safety invariants have no keys and cannot be overridden", control)
	}
	// Of the order limits only the floor takes a one-shot override, which
	// lifts it to the ceiling until it expires: the ceiling, the option cap
	// and the short and sell-to-open permissions change only by a revision.
	if strings.HasPrefix(control, risk.OrderLimitsTable+".") && control != risk.OrderLimitFloorOverrideControl {
		return "", "", fmt.Errorf("override control %q cannot be overridden; of the order limits only %s takes a one-shot override (it lifts the floor to max_order_ceiling_base); change the others with a policy revision", control, risk.OrderLimitFloorOverrideControl)
	}
	// Of the mandate keys only the volatility target takes a one-shot
	// override: it lifts the volatility budget's additions gate and the
	// premium limits on option buys for the owner's own orders until it
	// expires. What still bounds risk meanwhile: the drawdown brake and the
	// mandate's no-room hold at the 30% maximum loss, the owner sleeve's
	// drawdown stop, every order cap, the device confirmation of every
	// order, and this override's
	// expiry under override.max_duration_hours. The maximum loss, the tax
	// reserve, the start and the gap numbers change only by a revision.
	if strings.HasPrefix(control, "mandate.") && control != risk.MandateAdditionsOverrideControl {
		return "", "", fmt.Errorf("override control %q cannot be overridden; of the mandate keys only %s takes a one-shot override (it lifts the volatility budget's additions gate and the premium limits for your orders; the maximum loss, the owner sleeve's stop and the order caps still bind); change the others with a policy revision", control, risk.MandateAdditionsOverrideControl)
	}
	return control, reason, nil
}

func (st *Store) grantOverride(p rpc.OverrideParams, c *risk.Constitution, scope stateio.BrokerScope, g ConsoleOverrideGrant) (rpc.OverrideRecord, bool, error) {
	control, reason, err := ValidateOverride(p, c)
	if err != nil {
		return rpc.OverrideRecord{}, false, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return rpc.OverrideRecord{}, false, err
		}
	}
	if o, ok := st.overrideByTermsLocked(g.TermsID); ok {
		return o, true, nil
	}
	now := st.now().UTC()
	st.overrideSeq++
	rec := rpc.OverrideRecord{
		ID:                fmt.Sprintf("ov-%s-%d", now.Format("20060102-150405"), st.overrideSeq),
		Control:           control,
		Reason:            reason,
		GrantedAt:         now,
		ExpiresAt:         now.Add(time.Duration(p.Hours) * time.Hour),
		PolicyFingerprint: ConstitutionFingerprint(c),
		Active:            true,
	}
	entry := map[string]any{
		"version": 1, "at": now, "kind": "override_granted", "id": rec.ID,
		"control": rec.Control, "reason": rec.Reason, "expires_at": rec.ExpiresAt,
		"policy_fingerprint": rec.PolicyFingerprint,
	}
	if g.TermsID != "" {
		rec.GrantedFrom, rec.Verified, rec.TermsID = rpc.OverrideGrantedFromConsole, g.Verified, g.TermsID
		entry["granted_from"], entry["verified"], entry["terms_id"], entry["desk_action_id"] = rec.GrantedFrom, rec.Verified, rec.TermsID, g.DeskActionID
	}
	st.state.Overrides = append(st.state.Overrides, rec)
	st.appendPolicyJournalLocked(entry)
	if err := st.persistLocked(true); err != nil {
		return rpc.OverrideRecord{}, false, err
	}
	return rec, false, nil
}

// ResetDrawdown clears the latch and re-bases the adjusted peak to the
// current equity reading. Human-only (caller-verified); reason mandatory.
func (st *Store) ResetDrawdown(reason string, c *risk.Constitution) error {
	return st.ResetDrawdownForScope(reason, c, stateio.BrokerScope{})
}

// ResetDrawdownForScope is ResetDrawdown for one account and mode.
func (st *Store) ResetDrawdownForScope(reason string, c *risk.Constitution, scope stateio.BrokerScope) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("drawdown reset requires a reason")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	now := st.now().UTC()
	wasLatched := st.state.BlockLatched
	wasProvisional := st.state.LatchProvisional
	st.state.BlockLatched = false
	st.state.LatchedAt = time.Time{}
	st.state.LatchConsumedPct = 0
	st.state.LatchProvisional = false
	st.state.LatchEquityBase = 0
	if st.state.LastEquityBase > 0 {
		flows, _, _ := st.effectiveFlowsLocked(c)
		st.state.AdjustedPeakBase = st.state.LastEquityBase - flows
		st.state.PeakAsOf = st.state.LastEquityAsOf
		st.state.Seeded = true
	}
	st.appendPolicyJournalLocked(map[string]any{
		"version": 1, "at": now, "kind": "drawdown_reset", "reason": reason,
		"was_latched": wasLatched, "was_provisional": wasProvisional,
		"policy_fingerprint": ConstitutionFingerprint(c),
	})
	return st.persistLocked(true)
}

// Report evaluates the current state under the active constitution for the
// snapshot surface. obs may be nil (no fresh reading): the persisted last
// equity serves with its own timestamp so staleness is honest. scope is the
// caller's connected broker identity, the same one Observe takes: a session
// whose account or mode differs from the document's adopted binding is served
// Tier unknown with the binding disclosed, never a drawdown computed from one
// account's equity against another account's peak (audit A1).
