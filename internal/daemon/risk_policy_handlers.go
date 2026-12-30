// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/wording"
)

// Risk-constitution RPC handlers (internal-docs/design/risk-policy.md). The snapshot
// is read-only and must work without gateway connectivity (persisted last
// equity serves, disclosed as stale). The write handlers are governance
// acts: human-origin-only, journaled, and none of them can reach submit
// eligibility, blockers, freeze, pins, or tokens.

func (s *Server) handleRiskPolicySnapshot(ctx context.Context, _ *rpc.Request) (*rpc.RiskPolicyResult, error) {
	now := time.Now()
	mgr := s.policies.riskPolicies.snapshot()
	res := &rpc.RiskPolicyResult{
		AsOf:    now,
		Status:  mgr.status,
		Source:  mgr.source,
		Path:    mgr.path,
		Message: mgr.message,
	}
	if c := mgr.policy; c != nil {
		res.PolicyID = c.PolicyID
		res.PolicyVersion = c.PolicyVersion
		res.PolicyFingerprint = &rpc.Fingerprint{Version: rpc.RiskConstitutionFingerprintVersion, Key: c.FingerprintKey()}
		res.Unapproved = c.UnapprovedKeys()
	} else {
		res.Unapproved = (&risk.Constitution{}).UnapprovedKeys()
	}

	var health []rpc.SourceHealth
	policyHealth := rpc.SourceHealth{Source: "risk_policy", Status: "ok", AsOf: mgr.loadedAt}
	if mgr.status != rpc.RiskPolicyStatusActive {
		policyHealth.Status = mgr.status
		policyHealth.Notes = []string{mgr.message}
	}
	health = append(health, policyHealth)

	// Best-effort fresh equity observation; degrade to the persisted last
	// reading (Report handles nil obs) rather than failing the snapshot.
	var obs *risk.CapitalObservation
	acct, acctErr := s.handleAccountSummary(ctx)
	switch {
	case acctErr != nil || acct == nil:
		health = append(health, rpc.SourceHealth{Source: "account", Status: "unavailable",
			Notes: []string{wording.ErrorText(acctErr), "serving the persisted last equity observation, if any"}})
	case mgr.policy != nil && mgr.policy.Capital.BaseCurrency != "" && acct.BaseCurrency != "" &&
		!strings.EqualFold(mgr.policy.Capital.BaseCurrency, acct.BaseCurrency):
		health = append(health, rpc.SourceHealth{Source: "account", Status: "mismatch",
			Notes: []string{fmt.Sprintf("account base currency %s does not match capital.base_currency %s; the observation is unusable for capital math", acct.BaseCurrency, mgr.policy.Capital.BaseCurrency)}})
	case acct.Authority != nil && acct.Authority.Fields != nil && !acct.Authority.Fields.NetLiquidation:
		health = append(health, rpc.SourceHealth{Source: "account", Status: "unavailable",
			Notes: []string{"the broker did not send net liquidation", "serving the persisted last equity observation, if any"}})
	default:
		obs = &risk.CapitalObservation{EquityBase: acct.NetLiquidation, AsOf: acct.AsOf}
		health = append(health, rpc.SourceHealth{Source: "account", Status: "ok", AsOf: acct.AsOf})
	}

	scope := s.currentBrokerStateScope()
	res.Capital = s.policies.riskCapital.Report(mgr.policy, obs, scope)
	res.Limits = risk.ConstitutionLimits(mgr.policy)
	res.Overrides = s.policies.riskCapital.ActiveOverridesForScope(scope)
	res.Inventory = s.riskPolicyInventory(mgr.policy)
	res.SignoffRequired = mgr.policy != nil && mgr.policy.SignoffRequired()
	res.InputHealth = health
	res.Review = mgr.review
	res.Files = s.policyFileStatuses(mgr)
	if acctErr != nil {
		acct = nil
	}
	realised := s.policyCheckMandate(now)
	res.MandateRealised = realised.View()
	res.Plausibility = new(s.policyCheckReport(ctx, now, acct, res.Files, realised))
	res.OrderLimits = new(s.orderLimitsInForce(""))
	res.Effective = s.policyEffectiveView(res.Files, res.Limits)
	return res, nil
}

// policyCheckPositionsTimeout bounds the positions read the plausibility
// check adds to the policy snapshot; past it the position checks are skipped.
const policyCheckPositionsTimeout = 5 * time.Second

// policyCheckMandate is the mandate's capital state and the realised
// figures of the risk base as the capital store measures them, for the
// realised mandate checks; nil while the constitution carries no [mandate]
// or the daemon has no capital store. The daemon's own check reads it, and
// policy.snapshot carries it to the CLI's check (`canary policy check`
// reads the files itself and asks the daemon for what only it measures).
func (s *Server) policyCheckMandate(now time.Time) *policyfiles.CheckMandate {
	c := s.policies.riskPolicies.snapshot().policy
	if !c.MandateActive() || s.policies.riskCapital == nil {
		return nil
	}
	capital, realised := s.policies.riskCapital.MandateCapitalForScope(c, s.currentBrokerStateScope(), now)
	return &policyfiles.CheckMandate{Known: capital.Known, Reason: strings.Join(capital.Reasons, "; "), DrawdownPct: capital.DrawdownPct, Room: capital.Room,
		Samples: realised.Samples, Vol20Pct: realised.Vol20Pct, Vol60Pct: realised.Vol60Pct, BaseCurrency: capital.BaseCurrency}
}

// policyCheckReport runs the plausibility check with the daemon's own view:
// the policy paths, config.toml's [trading], an active floor override,
// the account the snapshot already read, a bounded positions read, each
// policy manager's status for version drift and the mandate's figures.
func (s *Server) policyCheckReport(ctx context.Context, now time.Time, acct *rpc.AccountResult, files []rpc.PolicyFileStatus, mandate *policyfiles.CheckMandate) rpc.PolicyCheckReport {
	in := policyfiles.CheckInput{Now: now, Files: policyfiles.FileSetFor(s.cfg), Trading: s.effectiveTradingConfig(),
		OrderCapOverride: s.orderLimitsFloorOverride(s.nowUTC()), FileStatus: map[string]string{}, Mandate: mandate}
	for _, f := range files {
		in.FileStatus[f.Policy] = f.Status
	}
	if acct == nil {
		in.BookSkipped = "the account read failed"
	} else {
		posCtx, cancel := context.WithTimeout(ctx, policyCheckPositionsTimeout)
		pos, err := s.handlePositionsList(posCtx, &rpc.Request{})
		cancel()
		if err != nil {
			pos = nil
		}
		in.Book = policyfiles.CheckBookFrom(acct, pos)
		if in.Book == nil {
			in.BookSkipped = "the account reported no net liquidation value"
		}
	}
	return policyfiles.Check(in)
}

// riskPolicyInventory compares the constitution's sibling-policy pins with
// live identities. Pins are identity references only; the siblings stay
// authoritative for their own thresholds.
func (s *Server) riskPolicyInventory(c *risk.Constitution) []rpc.PolicyPinStatus {
	rb := s.rulebookPolicy()
	stress := risk.DefaultPolicy()
	rows := []rpc.PolicyPinStatus{
		pinStatus("rulebook", pinOf(c, func(cc *risk.Constitution) *risk.ConstitutionPolicyPin { return cc.Inventory.Rulebook }), rb.ID, strconv.Itoa(rb.Version)),
		pinStatus("stress", pinOf(c, func(cc *risk.Constitution) *risk.ConstitutionPolicyPin { return cc.Inventory.Stress }), stress.PolicyProfile(), stress.PolicyVersion()),
	}
	if s.policies.protectionPolicies != nil {
		st := s.policies.protectionPolicies.Status()
		rows = append(rows, pinStatus("protection", pinOf(c, func(cc *risk.Constitution) *risk.ConstitutionPolicyPin { return cc.Inventory.Protection }), st.PolicyID, strconv.Itoa(st.PolicyVersion)))
	} else {
		rows = append(rows, rpc.PolicyPinStatus{Policy: "protection", Status: "unavailable"})
	}
	return rows
}

func pinOf(c *risk.Constitution, pick func(*risk.Constitution) *risk.ConstitutionPolicyPin) *risk.ConstitutionPolicyPin {
	if c == nil {
		return nil
	}
	return pick(c)
}

func pinStatus(name string, pin *risk.ConstitutionPolicyPin, liveID, liveVersion string) rpc.PolicyPinStatus {
	row := rpc.PolicyPinStatus{Policy: name, LiveID: liveID, LiveVersion: liveVersion, Status: "unpinned"}
	if pin != nil {
		row.PinnedID = pin.ID
		row.PinnedVersion = pin.Version
		if strings.EqualFold(pin.ID, liveID) && pin.Version == liveVersion {
			row.Status = "match"
		} else {
			row.Status = "drift"
		}
	}
	return row
}

// requireHumanRiskPolicyOrigin gates every risk-policy write. These are
// governance acts, not broker writes: they are human-only regardless of
// trading mode (interview decision 6), and no environment claim can force a
// human classification (cli.DetectWriteOrigin can only restrict).
func requireHumanRiskPolicyOrigin(origin string) error {
	if !originIsHuman(origin) {
		return errBadRequest("risk-policy writes are human-only; run this from an interactive terminal (agent-origin requests are recorded and refused)")
	}
	return nil
}

func (s *Server) handleRiskPolicyCapitalEvent(_ context.Context, req *rpc.Request) (*rpc.RiskPolicyWriteResult, error) {
	var p rpc.CapitalEventParams
	if err := decodeFor(api.RiskPolicyCapitalEvent, req.Params, &p); err != nil {
		return nil, err
	}
	if err := requireHumanRiskPolicyOrigin(p.Origin); err != nil {
		return nil, err
	}
	s.engines.reconMu.Lock()
	defer s.engines.reconMu.Unlock()
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return nil, errBadRequest("capital events require one selected broker account")
	}
	var recon *riskcapital.CapitalReconRef
	if strings.EqualFold(strings.TrimSpace(p.Type), "reconcile") {
		if strings.TrimSpace(p.Report) == "" {
			// One-tap default: resolve the current report daemon-side, then
			// pass its id through the exact same gate as an explicit id.
			p.Report = s.buildReconReport().ReportID
		}
		rep, err := s.reconcileReportGateForScope(p.Report, scope)
		if err != nil {
			return nil, err
		}
		recon = &riskcapital.CapitalReconRef{ReportID: rep.ReportID, CoverageTo: rep.CoverageTo}
	}
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return nil, errBadRequest("the selected broker account changed while the capital event was being checked; review the current state and retry")
	}
	pol := s.policies.riskPolicies.snapshot().policy
	ev, err := s.policies.riskCapital.ApplyCapitalEventForPolicyScope(p, normalizedWriteOrigin(p.Origin), pol, scope, recon)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	msg := fmt.Sprintf("recorded %s capital event", ev.Type)
	if ev.Type == "reconcile" {
		msg = fmt.Sprintf("recorded reconcile sign-off against report %s; the unreconciled clock restarts now", strings.TrimSpace(p.Report))
	}
	return &rpc.RiskPolicyWriteResult{OK: true, At: ev.At, Message: msg}, nil
}

// reconcileReportGate enforces the phase-3a contract: a reconcile is a
// sign-off against a specific, fresh, fully resolved recon report — never a
// bare attestation (internal-docs/design/post-trade-truth.md; no shadow
// period). The sanctioned escape during statement outages is a one-shot
// override on capital.max_unreconciled_days, not a soft mode here.
func (s *Server) reconcileReportGateForScope(reportID string, scope stateio.BrokerScope) (*rpc.ReconResult, error) {
	rep, blockers := s.reconcileReportAssessmentForScope(reportID, scope)
	if len(blockers) > 0 {
		return nil, errBadRequest(blockers[0])
	}
	return rep, nil
}

func (s *Server) reconcileReportAssessmentForScope(reportID string, scope stateio.BrokerScope) (*rpc.ReconResult, []string) {
	reportID = strings.TrimSpace(reportID)
	if reportID == "" {
		return nil, []string{"current reconcile report is unavailable to sign off; review `canary recon` for its blocking status"}
	}
	if !brokerScopeConcrete(scope) {
		return nil, []string{"reconciliation requires one selected broker account"}
	}
	rep, snapshot := s.buildReconReportWithSnapshot()
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) || (snapshot != nil && !sameBrokerScope(scope, snapshot.Scope)) {
		return rep, []string{"the selected broker account changed while the reconciliation report was being checked; review the current report and retry"}
	}
	switch rep.Status {
	case rpc.ReconStatusActive, rpc.ReconStatusDegraded:
	case rpc.ReconStatusUnapproved:
		return rep, []string{"recon.* policy keys are unapproved; reconcile is unavailable until they exist in the risk policy"}
	default:
		return rep, []string{"no recon report can be built: " + nonEmptyString(rep.Message, rep.Status)}
	}
	if rep.ReportID != reportID {
		return rep, []string{fmt.Sprintf("report %s is superseded; review the current report %s (`canary recon`) and sign that off", reportID, rep.ReportID)}
	}
	pol := s.policies.riskPolicies.snapshot().policy
	rc := reconcile.PolicyOf(pol)
	if rc == nil {
		return rep, []string{"recon.* policy keys are unapproved; reconcile is unavailable until they exist in the risk policy"}
	}
	var blockers []string
	if age := time.Since(rep.StatementAsOf); age > time.Duration(*rc.MaxReportAgeDays)*24*time.Hour {
		blockers = append(blockers, fmt.Sprintf("newest ingested statement is %.0f days old, past recon.max_report_age_days=%d; fetch fresher statements first (or, during an outage, grant a one-shot override on capital.max_unreconciled_days)", age.Hours()/24, *rc.MaxReportAgeDays))
	}
	if rep.Unresolved > 0 {
		blockers = append(blockers, fmt.Sprintf("report %s carries %d unresolved exception(s); declare the missing events or dismiss each with a reason, then reconcile", reportID, rep.Unresolved))
	}
	return rep, blockers
}

func (s *Server) handleReconSnapshot(ctx context.Context, req *rpc.Request) (*rpc.ReconResult, error) {
	var p rpc.ReconSnapshotParams
	if len(req.Params) > 0 {
		if err := decodeFor(api.ReconSnapshot, req.Params, &p); err != nil {
			return nil, err
		}
	}
	if p.Refresh {
		s.kickFlexFetch(ctx)
	}
	return s.buildReconReport(), nil
}

func (s *Server) currentReconAutomationStatus(ctx context.Context) (rpc.ReconAutomationStatus, error) {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	status := s.reconAutomationStatus(nil, now)
	if status.Report.State != rpc.ReconReportStateCurrent {
		return status, nil
	}
	report, err := s.buildReconReportContext(ctx)
	if err != nil {
		return rpc.ReconAutomationStatus{}, err
	}
	return report.Automation, nil
}

func (s *Server) handleReconStatus(ctx context.Context, req *rpc.Request) (*rpc.ReconStatusResult, error) {
	if len(req.Params) == 0 {
		return nil, errBadRequest("recon status params must be an empty JSON object")
	}
	var params rpc.ReconStatusParams
	if err := decodeFor(api.ReconStatus, req.Params, &params); err != nil {
		return nil, err
	}
	status, err := s.currentReconAutomationStatus(ctx)
	if err != nil {
		return nil, err
	}
	return &rpc.ReconStatusResult{Status: status}, nil
}

func (s *Server) handleReconCheck(ctx context.Context, req *rpc.Request) (*rpc.ReconCheckResult, error) {
	if len(req.Params) == 0 {
		return nil, errBadRequest("recon check params must be an empty JSON object")
	}
	var params rpc.ReconCheckParams
	if err := decodeFor(api.ReconCheck, req.Params, &params); err != nil {
		return nil, err
	}
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	before := s.flexFetchStatusAt(now)
	outcome := ""
	switch {
	case before.State == rpc.ReconReportStateChecking:
		outcome = rpc.ReconCheckOutcomeAlreadyChecking
	case before.State == rpc.ReconReportStateUnavailable:
		outcome = rpc.ReconCheckOutcomeActionRequired
	case before.State == rpc.ReconReportStateActionRequired && !before.CanCheckNow:
		outcome = rpc.ReconCheckOutcomeActionRequired
	case !before.CanCheckNow:
		outcome = rpc.ReconCheckOutcomeCooldown
	case s.startFlexFetch(ctx, true):
		outcome = rpc.ReconCheckOutcomeStarted
	default:
		after := s.flexFetchStatusAt(now)
		switch {
		case after.State == rpc.ReconReportStateChecking:
			outcome = rpc.ReconCheckOutcomeAlreadyChecking
		case !after.CanCheckNow:
			outcome = rpc.ReconCheckOutcomeCooldown
		default:
			outcome = rpc.ReconCheckOutcomeActionRequired
		}
	}
	status, err := s.currentReconAutomationStatus(ctx)
	if err != nil {
		return nil, err
	}
	return &rpc.ReconCheckResult{Outcome: outcome, Status: status}, nil
}

func (s *Server) handleReconBacktest(ctx context.Context, req *rpc.Request) (*rpc.ReconBacktestResult, error) {
	var p rpc.ReconSnapshotParams
	if len(req.Params) > 0 {
		if err := decodeFor(api.ReconBacktest, req.Params, &p); err != nil {
			return nil, err
		}
	}
	if p.Refresh {
		s.kickFlexFetch(ctx)
	}
	return s.buildReconBacktest(), nil
}

func (s *Server) handleReconDismiss(_ context.Context, req *rpc.Request) (*rpc.RiskPolicyWriteResult, error) {
	var p rpc.ReconDismissParams
	if err := decodeFor(api.ReconDismiss, req.Params, &p); err != nil {
		return nil, err
	}
	if err := requireHumanRiskPolicyOrigin(p.Origin); err != nil {
		return nil, err
	}
	res, err := s.dismissReconLine(p)
	if err == nil {
		// The dismissal gives the report a new id; one that is now clean
		// extends the clock at once rather than at the next trigger.
		s.evaluateRiskPolicyV3Reconciliation()
	}
	return res, err
}

func (s *Server) dismissReconLine(p rpc.ReconDismissParams) (*rpc.RiskPolicyWriteResult, error) {
	s.engines.reconMu.Lock()
	defer s.engines.reconMu.Unlock()
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return nil, errBadRequest("reconciliation requires one selected broker account")
	}
	lineID, reason := strings.TrimSpace(p.LineID), strings.TrimSpace(p.Reason)
	if lineID == "" || reason == "" {
		return nil, errBadRequest("recon dismiss needs both --line and --reason")
	}
	rep, snapshot := s.buildReconReportWithSnapshot()
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) || (snapshot != nil && !sameBrokerScope(scope, snapshot.Scope)) {
		return nil, errBadRequest("the selected broker account changed while the reconciliation report was being checked; review the current report and retry")
	}
	found := false
	for _, ex := range rep.Exceptions {
		if ex.LineID == lineID {
			if ex.Dismissed {
				return nil, errBadRequest("line " + lineID + " is already dismissed")
			}
			found = true
			break
		}
	}
	if !found {
		return nil, errBadRequest("line " + lineID + " is not an exception on the current report; run `canary recon` for the live list")
	}
	now := time.Now().UTC()
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return nil, errBadRequest("the selected broker account changed before the reconciliation decision could be saved; review the current report and retry")
	}
	if err := s.policies.riskCapital.RecordGovernanceEventForScope(map[string]any{
		"version": 1, "at": now, "kind": "recon_dismiss", "line_id": lineID, "reason": reason,
		"report": rep.ReportID, "policy_fingerprint": riskcapital.ConstitutionFingerprint(s.policies.riskPolicies.snapshot().policy),
	}, scope); err != nil {
		return nil, fmt.Errorf("persist reconciliation dismissal: %w", err)
	}
	return &rpc.RiskPolicyWriteResult{OK: true, At: now,
		Message: "exception dismissed and journaled; the report id changes to reflect it — rerun `canary recon` before reconciling"}, nil
}

func (s *Server) handleRiskPolicyOverride(_ context.Context, req *rpc.Request) (*rpc.RiskPolicyWriteResult, error) {
	var p rpc.OverrideParams
	if err := decodeFor(api.RiskPolicyOverride, req.Params, &p); err != nil {
		return nil, err
	}
	if err := requireHumanRiskPolicyOrigin(p.Origin); err != nil {
		return nil, err
	}
	mgr := s.policies.riskPolicies.snapshot()
	rec, err := s.policies.riskCapital.GrantOverrideForScope(p, mgr.policy, s.currentBrokerStateScope())
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	return &rpc.RiskPolicyWriteResult{
		OK: true, At: rec.GrantedAt, Override: &rec,
		Message: "override granted and journaled; it expires on its own — a durable change needs a policy revision (version bump)",
	}, nil
}

func (s *Server) handleRiskPolicyResetDrawdown(_ context.Context, req *rpc.Request) (*rpc.RiskPolicyWriteResult, error) {
	var p rpc.ResetDrawdownParams
	if err := decodeFor(api.RiskPolicyResetDrawdown, req.Params, &p); err != nil {
		return nil, err
	}
	if err := requireHumanRiskPolicyOrigin(p.Origin); err != nil {
		return nil, err
	}
	mgr := s.policies.riskPolicies.snapshot()
	if err := s.policies.riskCapital.ResetDrawdownForScope(p.Reason, mgr.policy, s.currentBrokerStateScope()); err != nil {
		return nil, errBadRequest(err.Error())
	}
	return &rpc.RiskPolicyWriteResult{
		OK: true, At: time.Now().UTC(),
		Message: "drawdown latch cleared and peak re-based to current equity; if the reset should also reduce declared risk capital, publish a policy revision",
	}, nil
}

func (s *Server) handleRiskPolicyCorrectPeak(_ context.Context, req *rpc.Request) (*rpc.RiskPolicyWriteResult, error) {
	var p rpc.CorrectPeakParams
	if err := decodeFor(api.RiskPolicyCorrectPeak, req.Params, &p); err != nil {
		return nil, err
	}
	if err := requireHumanRiskPolicyOrigin(p.Origin); err != nil {
		return nil, err
	}
	if p.FromStatements == (p.PeakBase != 0) {
		return nil, errBadRequest("choose exactly one anchor: from_statements or an explicit peak value")
	}
	mgr := s.policies.riskPolicies.snapshot()
	peak, asOf, source := p.PeakBase, time.Time{}, "manual"
	if p.FromStatements {
		bt := s.buildReconBacktest()
		if bt == nil || bt.Replay == nil || bt.Replay.ReplayedPeakBase <= 0 {
			msg := "statement replay peak is unavailable"
			if bt != nil && bt.Message != "" {
				msg += ": " + bt.Message
			}
			return nil, errBadRequest(msg)
		}
		peak, asOf, source = bt.Replay.ReplayedPeakBase, bt.Replay.ReplayedPeakAt, "statement_replay"
	}
	from, err := s.policies.riskCapital.CorrectPeakForScope(peak, asOf, source, p.Reason, mgr.policy, s.currentBrokerStateScope())
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	return &rpc.RiskPolicyWriteResult{
		OK: true, At: time.Now().UTC(),
		Message: fmt.Sprintf("adjusted peak corrected %.2f → %.2f (%s) and journaled; the drawdown latch is untouched — clearing it stays a separate reset-drawdown decision", from, peak, source),
	}, nil
}

// drawdownBrakeCode is the blocker of a risk-adding order the drawdown brake
// refuses; the readiness classes read it as not executable.
const drawdownBrakeCode = "drawdown_brake"

// capitalNotDeclaredCode is the warning a staged risk-adding order carries
// when the policy declares no risk capital.
const capitalNotDeclaredCode = "capital_not_declared"

// riskPolicyBrakeFor is the drawdown brake at every enforcement point — order
// preview, admission and the final wire guard — for a placed order (stage
// false) or one staged in TWS for a person's Transmit. A latched or breached
// block tier refuses every risk-adding order, and so does stale capital
// evidence, because the brake cannot be shown released (decision 7: hard fails
// closed). Reduce and close intents, policy-classified hedge entries (long put
// on the rulebook hedge index list) and bill purchases pass, and so does a
// staged buy of the option contracts a staged sale sold the same day
// (judgeStagedBuyBack), which this check alone exempts while riskAddingOrder
// still counts it as adding risk. A staged roll whose net price paid fits the
// notional cap in force passes too (rollPasses, stagedRollPasses), with a
// warning that names the brake it passed; it also still counts as adding
// risk. Cancels never reach it. A warn tier keeps its advisory preview cause. Without a policy
// manager or capital store there is no brake (synthetic servers); without an
// accepted policy the order limits already refuse every order. Cheap by
// construction: in-memory policy plus persisted equity, never an account
// fetch. Placed and staged orders differ in one case only: a policy that never
// declared risk capital warns a staged order instead of refusing it, because a
// new install could otherwise stage no purchase at all. With capital declared,
// a latch, a breach and stale or missing evidence refuse a staged order as
// they refuse a placed one, and a latch refuses whatever the policy declares.
func (s *Server) riskPolicyBrakeFor(draft rpc.OrderDraft, position rpc.OrderPositionImpact, stage, rollPasses bool) (*rpc.TradingBlocker, []rpc.DataWarning) {
	if s.policies.riskPolicies == nil || s.policies.riskCapital == nil {
		return nil, nil
	}
	if !s.riskAddingOrder(draft, position) {
		return nil, nil // a close, a reduce or a hedge entry stays available under a drawdown breach
	}
	if s.stagedBuyBackHolds(draft, position, stage) {
		return nil, nil // it restores the position a staged sale reduced the same day
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	evaluation := s.acceptedRiskPolicy(now)
	if evaluation.policy == nil {
		return nil, nil // unapproved constitution: policy show owns that disclosure; the order limits refuse every order
	}
	v := evaluation.capitalNudge.Report
	consumed := "n/a"
	if v.ConsumedPct != nil {
		consumed = fmt.Sprintf("%.1f%%", *v.ConsumedPct)
	}
	const open = " Reductions, closes, cancels and hedges stay open."
	undeclared := stage && evaluation.policy.Capital.DeclaredRiskCapital == nil
	latched := v.Tier == risk.CapitalTierBlock || v.BlockLatched
	known := !v.EquityStale && !v.ReconcileStale && (v.Tier == risk.CapitalTierOK || v.Tier == risk.CapitalTierWarn)
	switch {
	case rollPasses && (latched || !undeclared && !known):
		why := fmt.Sprintf("the drawdown brake is on (%s of declared risk capital consumed from the adjusted peak)", consumed)
		if !latched {
			why = "the capital evidence is stale or missing, so the drawdown brake cannot be shown released"
		}
		return nil, []rpc.DataWarning{{
			Code:     rpc.RollPassesBrakeCode,
			Scope:    "risk_policy",
			Severity: "watch",
			Message:  "This roll is let through although " + why + ": it moves a held long option to a later expiry, and its net price paid fits the order cap in force.",
			Impact:   "It adds the net price paid to the money at risk. An ordinary purchase is refused now.",
			Action:   "`canary policy show --explain` has the capital state.",
		}}
	case latched:
		s.recordBrakeRefusal(evaluation, now)
		return &rpc.TradingBlocker{
			Code:    drawdownBrakeCode,
			Message: fmt.Sprintf("Drawdown brake on: %s of declared risk capital consumed from the adjusted peak; this order adds risk.", consumed) + open,
			Action:  "Reduce or close instead, or wait for the brake to clear; `canary policy show --explain` has the capital state.",
		}, nil
	case undeclared:
		return nil, []rpc.DataWarning{{
			Code:     capitalNotDeclaredCode,
			Scope:    "risk_policy",
			Severity: "watch",
			Message:  "No risk capital is declared in the risk policy, so Canary's drawdown brake does not check this order; it adds risk.",
			Impact:   "The order is staged without a check against a loss limit of yours. A placed order would be refused.",
			Action:   "Declare your risk capital in `risk-policy.toml` to have purchases checked; `canary policy show --explain` names what is missing.",
		}}
	case v.EquityStale || v.ReconcileStale:
		return &rpc.TradingBlocker{
			Code:    drawdownBrakeCode,
			Message: "Capital evidence is stale, so the drawdown brake cannot be shown released; this order adds risk." + open,
			Action:  "Refresh the account reading or reconcile; `canary policy show --explain` names the stale input.",
		}, nil
	case v.Tier != risk.CapitalTierOK && v.Tier != risk.CapitalTierWarn:
		// No usable equity reading or an unapproved capital section leaves the
		// tier unknown, never ok: missing evidence counts as an engaged brake.
		return &rpc.TradingBlocker{
			Code:    drawdownBrakeCode,
			Message: "Capital evidence is missing, so the drawdown brake cannot be shown released; this order adds risk." + open,
			Action:  "Wait for a current account reading; `canary policy show --explain` names the missing input.",
		}, nil
	case v.Tier == risk.CapitalTierWarn:
		return nil, []rpc.DataWarning{{
			Code:     "capital_drawdown",
			Scope:    "risk_policy",
			Severity: "watch",
			Message:  fmt.Sprintf("Drawdown warning tier: %s of declared risk capital consumed from the adjusted peak; this order adds risk.", consumed),
			Impact:   "Advisory cause; at the block tier the brake refuses risk-adding orders.",
			Action:   "Run `canary policy show --explain` for the capital state and ladder.",
		}}
	}
	return nil, nil
}

func (s *Server) riskPolicyBrakeErrorFor(draft rpc.OrderDraft, position rpc.OrderPositionImpact, stage, rollPasses bool) error {
	blocker, _ := s.riskPolicyBrakeFor(draft, position, stage, rollPasses)
	if blocker == nil {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrTradingDisabled, blocker.Message)
}

// recordBrakeRefusal keeps the governance bookkeeping of the first refused
// risk-adding order per latch episode. Persistence failure cannot alter the
// refusal.
func (s *Server) recordBrakeRefusal(evaluation riskPolicyEvaluation, now time.Time) {
	if s.policies.nudges == nil {
		return
	}
	authority := s.nudgeAuthorityForPolicy(evaluation, now)
	if authority.eligible && authority.capitalNudge.LatchOpen {
		_ = s.policies.nudges.RecordShadow(authority.policyIdentity, authority.capitalNudge.Episode, true, false, true)
	}
}

func (s *Server) installRiskCapitalStore() {
	if s == nil {
		return
	}
	s.policies.riskCapital = riskcapital.NewStore(s.now, s.warnf)
}

func (s *Server) journalRiskPolicyTransition(prev, next string, c *risk.Constitution) {
	entry := map[string]any{
		"version": 1, "at": time.Now().UTC(), "kind": "policy_status", "from": prev, "to": next,
	}
	if c != nil {
		entry["policy_id"] = c.PolicyID
		entry["policy_version"] = c.PolicyVersion
		entry["fingerprint_version"] = rpc.RiskConstitutionFingerprintVersion
		entry["policy_fingerprint"] = c.FingerprintKey()
	}
	if s.policies.riskCapital != nil {
		_ = s.policies.riskCapital.RecordDeskGovernanceEvent(entry)
	}
}
