// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/accountday"
	"github.com/osauer/canary/v5/internal/daemon/briefrows"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/wording"
)

func (s *Server) handleBriefSnapshot(ctx context.Context, req *rpc.Request) (*rpc.BriefResult, error) {
	if len(req.Params) > 0 {
		var p rpc.BriefSnapshotParams
		if err := decodeFor(api.BriefSnapshot, req.Params, &p); err != nil {
			return nil, err
		}
	}
	res, _ := s.composeBrief(ctx)
	return res, nil
}

func (s *Server) composeBrief(ctx context.Context) (*rpc.BriefResult, *rpc.RulesResult) {
	acct, acctErr := s.buildAccountSummary(ctx, false)
	pos, posErr := s.handlePositionsList(ctx, &rpc.Request{})
	pos = s.analysisPositions(pos, s.briefNow())
	regime, regimeErr := s.briefRegimeSnapshotContext(ctx)
	breadth, breadthErr := s.buildBreadthSPX(&rpc.Request{}, false)
	gamma := s.briefGammaSnapshot()

	var marketEvents *rpc.MarketEventsResult
	var marketEventsErr error
	if pos != nil {
		symbols := s.canonicalMarketEventSymbols(pos)
		marketEvents, marketEventsErr = s.handleMarketEventsSnapshot(ctx, &rpc.Request{Params: briefJSON(rpc.MarketEventsParams{Symbols: symbols})})
	} else {
		marketEventsErr = posErr
	}

	rules := s.evaluateRulesMode(ctx, false, false)
	// The brief boundary is captured after its input reads. In particular,
	// Stress source snapshots are stamped while those reads are in flight; a
	// boundary captured before them makes healthy evidence look future-dated.
	now := s.briefNow()
	res := &rpc.BriefResult{AsOf: now}
	// The session the brief speaks of is the home market of the book: the
	// venue holding most of its value, US when nothing says otherwise.
	cal, calErr := s.handleMarketCalendar(&rpc.Request{Params: briefJSON(rpc.MarketCalendarParams{Market: string(briefview.SessionMarket(pos)), At: now, Days: 1})})
	evaluation := s.acceptedRiskPolicy(now)
	renderAuthority := s.nudgeAuthorityForPolicy(evaluation, now)
	policy := s.policyResultForEvaluation(acct, acctErr, evaluation, now)
	constitution := renderAuthority.policy
	recon := s.buildReconReport()

	// A closed official session downgrades expected coldness (paused event
	// sources, an idle gamma cache) from degraded to disclosed-normal; an
	// unavailable calendar conservatively counts as open so real gaps keep
	// their full weight.
	sessionOpen := calErr != nil || cal == nil || cal.Session.IsOpen

	market, _ := briefrows.Market(now, acct, pos, regime, breadth, gamma, marketEvents, rpc.StressConcentrationFromRules(rules), rpc.StressNetExposureFromRules(rules),
		rpc.StressMarginHeadroomFromRules(rules), acctErr, posErr, regimeErr, breadthErr, marketEventsErr, sessionOpen)
	calendar := briefrows.Calendar(cal, marketEvents, rules, calErr, marketEventsErr, sessionOpen, briefrows.BorrowFeeRelevant(pos, posErr))
	portfolio := s.composeBriefPortfolio(acct, pos, acctErr, posErr, sessionOpen)
	riskLimits := briefrows.Risk(policy, constitution, now)
	riskLimits.Config = s.briefConfigRow()
	if recon != nil {
		riskLimits.Latch.ReportCoverageTo = recon.CoverageTo
		riskLimits.Latch.ReportCheckedAt = recon.Fetch.LastAttempt
		if riskLimits.Latch.Latched && !recon.CoverageTo.IsZero() && recon.CoverageTo.Before(riskLimits.Latch.At) {
			riskLimits.Latch.Detail = fmt.Sprintf("drawdown review needed; latest daily broker report covers through %s", recon.CoverageTo.In(time.Local).Format(time.DateOnly))
		}
	}
	process := s.composeBriefProcessForAuthority(policy, constitution, recon, rules, renderAuthority, now)

	// The five domain sections above are composition intermediates: the two
	// rendered movements regroup their rows without changing any row's
	// severity/status semantics or the worst-child rollup behavior.
	res.Review = s.composeBriefReview(portfolio, riskLimits, process, s.briefEdgeRow(ctx), now)
	res.Ready = briefrows.Ready(market, calendar, riskLimits, portfolio, process, s.briefReadyProposals())
	res.AttentionOrder = briefrows.AttentionOrder(res.Ready, rules)
	res.BriefFingerprint = briefrows.Fingerprint(res)
	// The narrative is a deterministic projection of the two movements above
	// (briefview.ComposeNarrative): it states served facts and their
	// served statuses and adds none of its own. It is composed after the
	// fingerprint and stays outside it — the identity hashes Review and Ready
	// only, so revised prose can never invalidate the brief identity.
	res.Narrative = briefview.ComposeNarrative(res)
	if s.opendBroker.opend != nil && res.Narrative != nil && res.Narrative.Overview != nil {
		res.Narrative.Overview.Context = slices.DeleteFunc(res.Narrative.Overview.Context, func(line rpc.BriefParagraph) bool {
			return len(line.Runs) > 0 && strings.HasPrefix(line.Runs[0].Text, "Held-name earnings")
		})
		res.Narrative.Overview.Coverage = append(res.Narrative.Overview.Coverage,
			briefview.OverviewLine("Not on OpenD", strings.Join(opendNotServed, ", ")))
		if pos != nil && len(pos.NotServed) > 0 {
			held := make([]string, 0, len(pos.NotServed))
			for _, row := range pos.NotServed {
				held = append(held, row.Symbol)
			}
			res.Narrative.Overview.Coverage = append(res.Narrative.Overview.Coverage,
				briefview.OverviewLine("Held, not analysed", strings.Join(held, ", ")+" are outside exposure and limits"))
		}
		if sentence := s.opendQuoteSentence(); sentence != "" {
			res.Narrative.Overview.Coverage = append(res.Narrative.Overview.Coverage, briefview.OverviewLine("Quotes", sentence))
		}
	}
	// Bind v4 brief identity to the current constitution even when a policy-only
	// revision happens not to alter a visible row.
	if constitution != nil && constitution.Semantics().ProcessReminders {
		res.BriefFingerprint = stateio.OpaqueIdentity("v4-brief", res.BriefFingerprint, renderAuthority.policyIdentity)
	}
	return res, rules
}

func (s *Server) briefNow() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func briefJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (s *Server) briefGammaSnapshot() *rpc.GammaZeroSPXResult {
	if s == nil || s.gamma == nil {
		return nil
	}
	env := s.gamma.Snapshot(rpc.GammaZeroScopeCombined, s.briefNow)
	return &env
}

func (s *Server) briefRegimeSnapshotContext(ctx context.Context) (*rpc.RegimeSnapshotResult, error) {
	if s == nil {
		return nil, fmt.Errorf("regime snapshot unavailable")
	}
	return s.currentDecisionReadyRegimeSnapshot(ctx)
}

func (s *Server) policyResultForEvaluation(acct *rpc.AccountResult, acctErr error, authority riskPolicyEvaluation, now time.Time) *rpc.RiskPolicyResult {
	value := authority.report
	res := &value
	res.AsOf = now
	res.Unapproved = append([]string(nil), authority.report.Unapproved...)
	res.Inventory = append([]rpc.PolicyPinStatus(nil), authority.report.Inventory...)
	if authority.policy == nil {
		res.Unapproved = (&risk.Constitution{}).UnapprovedKeys()
	}
	var obs *risk.CapitalObservation
	if acctErr == nil && acct != nil && acct.NetLiquidation > 0 &&
		brokerScopeConcrete(authority.scope) && strings.EqualFold(strings.TrimSpace(acct.AccountID), strings.TrimSpace(authority.scope.Account)) &&
		(authority.policy == nil || authority.policy.Capital.BaseCurrency == "" || acct.BaseCurrency == "" || strings.EqualFold(authority.policy.Capital.BaseCurrency, acct.BaseCurrency)) {
		obs = &risk.CapitalObservation{EquityBase: acct.NetLiquidation, AsOf: acct.AsOf}
	}
	scope := authority.scope
	res.Capital = s.policies.riskCapital.Report(authority.policy, obs, scope)
	res.Limits = risk.ConstitutionLimits(authority.policy)
	res.Overrides = s.policies.riskCapital.OverridesSnapshotForScope(scope)
	return res
}

// composeBriefReview assembles the post-trade Review movement from the existing
// portfolio, risk, and process composition intermediates, the Edge row, the
// last-session close capture, and the read-only proposals-offered-vs-acted
// derivation. Row severities and the worst-child rollup are unchanged from the
// domain composers; the Edge row stays outside the rollup.
func (s *Server) composeBriefReview(portfolio rpc.BriefPortfolioSection, riskLimits rpc.BriefRiskSection, process rpc.BriefProcessSection, edge rpc.BriefEdgeRow, now time.Time) rpc.BriefReviewSection {
	out := rpc.BriefReviewSection{
		SessionPnL:    portfolio.Account,
		LastSession:   s.composeBriefLastSession(now),
		Edge:          edge,
		Attribution:   portfolio.Movers,
		Rules:         process.Rules,
		Proposals:     s.briefProposals(now),
		Overrides:     riskLimits.Overrides,
		CapitalEvents: briefrows.CapitalEvents(riskLimits.Capital, riskLimits.Latch),
		Reconcile:     process.Reconcile,
		AutoExtend:    process.AutoExtend,
		WorkingOrders: portfolio.WorkingOrders,
	}
	// Edge is a retrospective discovery row, not current desk authority. Its
	// setup/backfill state stays visible without degrading today's brief.
	out.BriefRowState = briefrows.SectionState("review",
		out.SessionPnL.BriefRowState, out.LastSession.BriefRowState, out.Attribution.BriefRowState, out.Rules.BriefRowState,
		out.Proposals.BriefRowState, out.Overrides.BriefRowState, out.CapitalEvents.BriefRowState,
		out.Reconcile.BriefRowState, out.AutoExtend.BriefRowState,
		out.WorkingOrders.BriefRowState)
	return out
}

func (s *Server) briefEdgeRow(ctx context.Context) rpc.BriefEdgeRow {
	row := rpc.BriefEdgeRow{State: rpc.EdgeStateUnavailable, HorizonSessions: 20}
	result, err := s.handleEdgeSnapshot(ctx, &rpc.Request{Params: briefJSON(rpc.EdgeSnapshotParams{Window: "365d", AutomaticHorizon: true, Limit: 1})})
	if err != nil || result == nil {
		row.BriefRowState = briefview.UnavailableState("Canary Edge snapshot unavailable")
		return row
	}
	row.State, row.Headline, row.Fingerprint = result.State, result.Headline, result.Fingerprint
	switch result.State {
	case rpc.EdgeStateCurrent:
		row.BriefRowState = briefview.OKState("broker-truth decision review current")
	case rpc.EdgeStateDegraded, rpc.EdgeStateBackfilling, rpc.EdgeStateInsufficient:
		row.BriefRowState = briefview.DegradedState("broker-truth decision review " + result.State)
	default:
		row.BriefRowState = briefview.UnavailableState("broker-truth decision review " + result.State)
	}
	if len(result.Findings) > 0 {
		finding := result.Findings[0]
		value := finding.DecisionImpactBase
		row.ChangeID, row.Symbol, row.Action = finding.ChangeID, finding.Symbol, finding.Action
		row.HorizonSessions, row.DecisionImpactBase = finding.HorizonSessions, &value
	}
	if result.Account != nil {
		row.BaseCurrency = result.Account.BaseCurrency
	}
	return row
}

// composeBriefLastSession serves the daemon's close capture as the last
// completed session's Daily P&L. It never substitutes: a retained capture for
// any other session date, a non-concrete broker scope, or an unresolvable
// calendar all read as not captured, because everything the broker serves off
// the close is a running value at off-session marks.
func (s *Server) composeBriefLastSession(now time.Time) rpc.BriefLastSessionRow {
	row := rpc.BriefLastSessionRow{}
	date, ok := lastCompletedUSEquitySessionDate(now)
	if !ok {
		row.BriefRowState = briefview.UnavailableState("the served calendar cannot resolve the last completed session")
		return row
	}
	row.SessionDate = date
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		row.BriefRowState = briefview.UnavailableState("close captures bind to one concrete account and mode; the current broker scope names neither")
		return row
	}
	capture, ok := s.accounts.dailyPnLCloseCaptures.CaptureFor(accountday.ScopeSource(scope))
	if !ok || capture.SessionKey != date {
		row.BriefRowState = briefview.UnavailableState(fmt.Sprintf("not captured for %s — the daemon records this figure only while running and connected at the official close", date))
		return row
	}
	row.BriefRowState = briefview.OKState("account Daily P&L pinned at the official close; unlike the live row it does not move on off-session marks")
	row.DailyPnLBase = new(capture.DailyPnL)
	row.BaseCurrency = capture.BaseCurrency
	row.SessionClose = capture.SessionClose
	row.CapturedAt = capture.CapturedAt
	return row
}

// briefProposals derives protection-proposal offered-vs-acted counts read-only
// from the trade-proposal-outcomes journal. It is the one new derivation this
// restructure adds; only counts and the covered day reach the wire.
func (s *Server) briefProposals(_ time.Time) rpc.BriefProposalsRow {
	if s == nil || s.engines.proposalOutcomes == nil {
		return rpc.BriefProposalsRow{BriefRowState: briefview.UnavailableState("proposal outcome journal is unavailable")}
	}
	offered, acted, day, ok, err := s.engines.proposalOutcomes.SessionSummary()
	if err != nil {
		return rpc.BriefProposalsRow{BriefRowState: briefview.UnavailableState("proposal outcome journal could not be read")}
	}
	if !ok {
		return rpc.BriefProposalsRow{BriefRowState: briefview.OKState("no protection proposals recorded yet")}
	}
	return rpc.BriefProposalsRow{
		BriefRowState: briefview.OKState(fmt.Sprintf("%d offered, %d acted in the last recorded session (%s)", offered, acted, day)),
		Day:           day, Offered: offered, Acted: acted,
	}
}

// briefReadyProposals projects the CURRENT protection-proposal snapshot into
// the Ready movement: how much work is staged for the session ahead. It reads
// the engine's last-installed snapshot with show=false, so it emits no shown
// events, and it carries counts only. Like every Snapshot read it may kick a
// background engine refresh when a proposal's automatic-channel
// classification no longer matches the engine's merged automatic set. Staged
// work is a decision the desk owes, so a non-zero actionable count is an
// attention row — never an authorization: submission keeps every gate it has.
func (s *Server) briefReadyProposals() rpc.BriefReadyProposalsRow {
	if s == nil || s.engines.tradeProposals == nil {
		return rpc.BriefReadyProposalsRow{BriefRowState: briefview.UnavailableState("protection proposal snapshot is unavailable")}
	}
	snap := s.engines.tradeProposals.Snapshot(false)
	total, actionable, covered, queued := snap.Counts.Total, snap.Counts.Actionable, snap.Counts.Covered, snap.Counts.Queued
	// A covered row is another rule's reason on a proposal that is counted
	// already: one order per contract and side, never a blocked second one.
	// A queued row waits on Canary's executor, not on the owner.
	blocked := max(total-actionable-covered-queued, 0)
	row := rpc.BriefReadyProposalsRow{Actionable: actionable, Blocked: blocked, Covered: covered, Queued: queued, Total: total}
	also := ""
	if covered > 0 {
		also = fmt.Sprintf("; %d more rule(s) covered by them", covered)
	}
	if queued > 0 {
		also += fmt.Sprintf("; %d queued for the open", queued)
	}
	switch {
	case actionable > 0:
		row.BriefRowState = briefview.AttentionState(fmt.Sprintf("%d protection proposal(s) ready to act, %d blocked%s", actionable, blocked, also))
	case blocked > 0 || queued > 0:
		row.BriefRowState = briefview.OKState(fmt.Sprintf("no protection proposal is ready to act; %d blocked%s", blocked, also))
	default:
		row.BriefRowState = briefview.OKState("no protection proposals are staged")
	}
	return row
}

func briefAccountDataCurrent(authority *rpc.AccountDataAuthority) bool {
	return authority != nil && authority.Availability == rpc.AccountDataAvailable && authority.Freshness == rpc.AccountDataFreshnessCurrent
}

func (s *Server) composeBriefPortfolio(acct *rpc.AccountResult, pos *rpc.PositionsResult, acctErr, posErr error, sessionOpen bool) rpc.BriefPortfolioSection {
	out := rpc.BriefPortfolioSection{}
	if acctErr != nil || acct == nil || !briefAccountDataCurrent(acct.Authority) {
		detail := "account summary unavailable"
		if acctErr != nil {
			detail += ": " + wording.ErrorText(acctErr)
		} else if acct != nil {
			detail += ": current account data is not proven"
		}
		out.Account.BriefRowState = briefview.UnavailableState(detail)
	} else {
		detail := "account summary in base currency"
		if !sessionOpen {
			detail = "account summary in base currency; market closed — daily P&L is the broker's running since-close value at off-session marks, not a completed-session result"
		}
		out.Account = rpc.BriefAccountRow{BriefRowState: briefview.OKState(detail),
			DailyPnLBase: acct.DailyPnL, BaseCurrency: acct.BaseCurrency, AsOf: acct.AsOf}
		if acct.NetLiquidation > 0 {
			out.Account.EquityBase = new(acct.NetLiquidation)
		}
		if out.Account.EquityBase == nil || acct.DailyPnL == nil {
			out.Account.BriefRowState = briefview.DegradedState("daily P&L is unavailable; equity remains present")
			if out.Account.EquityBase == nil {
				out.Account.Detail = "account equity is unavailable; zero was not substituted"
			}
		}
	}
	if posErr != nil || pos == nil || !briefAccountDataCurrent(pos.Authority) {
		detail := "positions unavailable"
		if posErr != nil {
			detail += ": " + wording.ErrorText(posErr)
		} else if pos != nil {
			detail += ": current position data is not proven"
		}
		out.Movers.BriefRowState = briefview.UnavailableState(detail)
		out.PremiumAtRisk.BriefRowState = briefview.UnavailableState("positions unavailable")
		out.HedgeCost.BriefRowState = briefview.UnavailableState("positions unavailable")
	} else {
		out.Movers = briefrows.Movers(pos, sessionOpen)
		out.PremiumAtRisk = briefrows.PremiumAtRisk(pos, out.Account.BaseCurrency)
		out.HedgeCost = briefrows.HedgeCost(pos, out.Account.BaseCurrency, s.rulebookPolicy())
		// The premium-at-risk headline includes every long option leg. When a
		// hedge-candidate leg cannot be classified, the protective share of
		// that premium is unknown, so the row's confidence must say so even
		// though the amount itself is complete.
		if out.HedgeCost.ExcludedLegs > 0 && out.PremiumAtRisk.Status == rpc.BriefStatusOK {
			out.PremiumAtRisk.BriefRowState = briefview.DegradedState(fmt.Sprintf(
				"long-option market value in base currency; %d hedge-candidate %s cannot be classified, so the protective share of this premium is unknown",
				out.HedgeCost.ExcludedLegs, wording.PluralNoun(out.HedgeCost.ExcludedLegs, "leg")))
		}
	}
	out.WorkingOrders = s.briefWorkingOrders()
	out.BriefRowState = briefrows.SectionState("portfolio", out.Account.BriefRowState, out.Movers.BriefRowState,
		out.PremiumAtRisk.BriefRowState, out.HedgeCost.BriefRowState, out.WorkingOrders.BriefRowState)
	out.Cash = s.briefCashRow(acct, pos, posErr == nil && pos != nil && briefAccountDataCurrent(pos.Authority))
	return out
}

func (s *Server) briefWorkingOrders() rpc.BriefCountRow {
	views, err := s.loadOrderViewList()
	if err != nil {
		return rpc.BriefCountRow{BriefRowState: briefview.UnavailableState("open-orders journal unavailable: " + err.Error())}
	}
	scope := s.currentBrokerStateScope()
	count := 0
	for _, view := range views {
		if view.Open && orderbook.ViewInScope(view, scope) {
			count++
		}
	}
	return rpc.BriefCountRow{BriefRowState: briefview.OKState("daemon open-orders journal view"), Count: &count}
}

func (s *Server) composeBriefProcessForAuthority(policy *rpc.RiskPolicyResult, constitution *risk.Constitution, recon *rpc.ReconResult, rules *rpc.RulesResult, authority nudgeAuthorityState, now time.Time) rpc.BriefProcessSection {
	out := rpc.BriefProcessSection{}
	if policy == nil {
		out.Reconcile.BriefRowState = briefview.UnavailableState("risk policy unavailable")
	} else {
		capital := policy.Capital
		out.Reconcile = rpc.BriefReconcileRow{BriefRowState: briefview.OKState("reconcile evidence and shared constitution clock"),
			LastReconciledAt: capital.LastReconciledAt, Source: capital.LastReconcileSource}
		clock := s.policies.riskCapital.UnreconciledClockForScope(constitution, now, authority.scope)
		if !clock.Approved {
			out.Reconcile.BriefRowState = briefview.DegradedState("capital.max_unreconciled_days is unapproved")
		} else if capital.LastReconciledAt.IsZero() {
			out.Reconcile.BriefRowState = briefview.DegradedState("no reconcile evidence has been recorded")
		} else {
			out.Reconcile.Deadline, out.Reconcile.DaysRemaining = clock.Deadline, clock.DaysRemaining
			if clock.Stale {
				out.Reconcile.BriefRowState = briefview.DegradedState("reconcile evidence is past its declared horizon")
			}
		}
	}
	if recon == nil {
		out.AutoExtend.BriefRowState = briefview.UnavailableState("reconciliation report unavailable")
	} else {
		out.AutoExtend = rpc.BriefAutoExtendRow{BriefRowState: briefview.OKState("no automatic extension recorded"),
			ReportID: recon.LastAutoExtendReportID, At: recon.LastAutoExtendedAt}
		if recon.LastAutoExtendReportID != "" {
			out.AutoExtend.Detail = "latest clean-report automatic extension"
		}
	}
	out.Rules = briefrows.Rules(rules)
	if constitution != nil && constitution.Semantics().ProcessReminders {
		evaluation := s.governanceMonthlyPulseForAuthority(authority, constitution, recon, now)
		out.MonthlyPulse = &rpc.BriefMonthlyPulseRow{
			Status: evaluation.Status, Month: evaluation.Month, DueAt: evaluation.DueAt,
		}
	}
	out.BriefRowState = briefrows.ProcessState(out)
	return out
}

func policyPinsReady(inventory []rpc.PolicyPinStatus) bool {
	return policyPinsReadable(inventory, true)
}

func policyPinsReadable(inventory []rpc.PolicyPinStatus, requireMatch bool) bool {
	if len(inventory) != 3 {
		return false
	}
	want := map[string]bool{"rulebook": false, "protection": false, "stress": false}
	for _, pin := range inventory {
		statusReadable := pin.Status == "match" || (!requireMatch && pin.Status == "drift")
		if _, known := want[pin.Policy]; !known || want[pin.Policy] || !statusReadable || pin.PinnedID == "" || pin.PinnedVersion == "" || pin.LiveID == "" || pin.LiveVersion == "" {
			return false
		}
		want[pin.Policy] = true
	}
	return true
}
