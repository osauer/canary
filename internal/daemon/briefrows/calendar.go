// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Calendar states the session row and one row per kind of held-name event.
// borrowRelevant, when given, says whether the book is short any stock.
func Calendar(cal *rpc.MarketCalendarResult, events *rpc.MarketEventsResult, rules *rpc.RulesResult, calErr, eventsErr error, sessionOpen bool, borrowRelevant ...*bool) rpc.BriefCalendarSection {
	out := rpc.BriefCalendarSection{}
	if calErr != nil || cal == nil {
		out.Session.BriefRowState = briefview.UnavailableState("market calendar unavailable: " + wording.ErrorText(calErr))
	} else {
		s := cal.Session
		reason := s.Reason
		if strings.TrimSpace(reason) == "" {
			reason = "official session calendar"
		}
		out.Session = rpc.BriefSessionRow{BriefRowState: briefview.OKState(reason),
			Market: s.Market, State: s.State, IsOpen: s.IsOpen, Open: s.Open, Close: s.Close}
		if s.NextOpen != nil {
			out.Session.NextOpen = *s.NextOpen
		}
	}
	out.MarketEvents = briefMarketEventRows(events, rules, eventsErr, sessionOpen, borrowRelevant...)
	states := []rpc.BriefRowState{out.Session.BriefRowState}
	for _, row := range out.MarketEvents {
		states = append(states, row.BriefRowState)
	}
	out.BriefRowState = SectionState("calendar", states...)
	return out
}

func briefMarketEventRows(events *rpc.MarketEventsResult, rules *rpc.RulesResult, sourceErr error, sessionOpen bool, borrowRelevant ...*bool) []rpc.BriefMarketEventRow {
	kinds := []string{"earnings", "halt", "ssr", "borrow"}
	sets := map[string]map[string]struct{}{}
	for _, kind := range kinds {
		sets[kind] = map[string]struct{}{}
	}
	if rules != nil {
		for _, e := range rules.Earnings {
			// A terminal non-reporting issuer has no earnings to await; the
			// applicability summary below already discloses it as excluded.
			if e.Status == rpc.EarningsStatusTerminalNonReporting {
				continue
			}
			if strings.TrimSpace(e.Symbol) != "" {
				sets["earnings"][strings.ToUpper(e.Symbol)] = struct{}{}
			}
		}
	}
	if events != nil {
		for _, flag := range events.Flags {
			id := strings.ToLower(flag.ID + " " + flag.Label)
			kind := ""
			switch {
			case strings.Contains(id, "halt") || strings.Contains(id, "luld"):
				kind = "halt"
			case strings.Contains(id, "reg_sho") || strings.Contains(id, "ssr"):
				kind = "ssr"
			case strings.Contains(id, "borrow"):
				kind = "borrow"
			}
			// Active and recent flags both count: a halt that lifted
			// minutes ago is still desk-relevant on a held name.
			if kind != "" {
				sets[kind][strings.ToUpper(flag.Symbol)] = struct{}{}
			}
		}
	}
	rows := make([]rpc.BriefMarketEventRow, 0, len(kinds))
	hardErr := sourceErr != nil || events == nil
	for _, kind := range kinds {
		syms := mapKeysSorted(sets[kind])
		flagged := fmt.Sprintf("%d held %s flagged", len(syms), wording.PluralNoun(len(syms), "symbol"))
		if kind == "earnings" {
			flagged = fmt.Sprintf("%d held %s with earnings context", len(syms), wording.PluralNoun(len(syms), "symbol"))
		}
		state := briefview.OKState(flagged)
		if kind == "borrow" && len(borrowRelevant) > 0 && borrowRelevant[0] != nil && !*borrowRelevant[0] {
			state = briefview.OKState(flagged + "; borrow-fee coverage is not required because there is no short-stock exposure")
			rows = append(rows, rpc.BriefMarketEventRow{BriefRowState: state, Kind: kind, Count: len(syms), Symbols: syms})
			continue
		}
		worst, refreshState, lastChecked := briefEventKindHealth(events, kind)
		switch {
		case hardErr || (kind == "earnings" && rules == nil):
			state = briefview.DegradedState(fmt.Sprintf("%d known; one or more event sources are degraded", len(syms)))
		case worst == "" || worst == "ok":
			// healthy source: flagged copy stands as-is
		case !sessionOpen && (worst == rpc.SourceStatusStale || worst == rpc.SourceStatusUnknown) &&
			(kind != "borrow" || (refreshState == rpc.SourceRefreshNotDue && worst == rpc.SourceStatusUnknown)):
			// Only stale/unknown are quiet-eligible while closed: no fresh
			// update is expected, and the copy claims only what the code
			// verified — counts come from the last good data, not a fresh
			// check, so a zero is never asserted as current fact.
			inLast := fmt.Sprintf("%d held %s flagged in the last good data", len(syms), wording.PluralNoun(len(syms), "symbol"))
			if len(syms) == 0 {
				inLast = "no flags in the last good data"
			}
			state = briefview.OKState(inLast + "; no fresh update expected while the market is closed (source health " + worst + briefLastChecked(lastChecked) + ")")
		default:
			// Everything else — degraded, partial, any status outside the
			// known vocabulary, or any non-ok state during an open session —
			// keeps its weight: a source that misbehaved is not idle.
			state = briefview.DegradedState(flagged + "; source health is " + worst + briefLastChecked(lastChecked))
		}
		if kind == "earnings" && len(syms) > 0 {
			unresolved := UnresolvedEarnings(rules)
			if len(unresolved) > 0 {
				state = briefview.DegradedState(fmt.Sprintf("%d held earnings context unresolved (%s)", len(unresolved), strings.Join(unresolved, ", ")))
			}
			if unknown := briefUnknownEarningsRules(rules); len(unknown) > 0 {
				verb := "report"
				if len(unknown) == 1 {
					verb = "reports"
				}
				if len(unresolved) > 0 {
					state = briefview.AttentionState(fmt.Sprintf("%d held earnings context unresolved (%s) while the %s %s %s unknown; the rulebook cannot confirm the held-name earnings controls",
						len(unresolved), strings.Join(unresolved, ", "), strings.Join(unknown, " and "), wording.PluralNoun(len(unknown), "rule"), verb))
				} else {
					state = briefview.AttentionState(fmt.Sprintf("%d held earnings upcoming while the %s %s %s unknown; the rulebook cannot confirm the held-name earnings controls",
						len(syms), strings.Join(unknown, " and "), wording.PluralNoun(len(unknown), "rule"), verb))
				}
			}
			if applicability := briefEarningsApplicabilitySummary(rules); applicability != "" {
				state.Detail += "; " + applicability
			}
			if evidenceInfo := briefEarningsEvidenceInfo(rules); evidenceInfo != "" {
				state.Detail += "; " + evidenceInfo
			}
			if notice := briefWSHEntitlementNotice(rules); notice != "" {
				state.Detail += "; " + notice
			}
		}
		rows = append(rows, rpc.BriefMarketEventRow{BriefRowState: state, Kind: kind, Count: len(syms), Symbols: syms})
	}
	return rows
}

func briefEarningsApplicabilitySummary(rules *rpc.RulesResult) string {
	if rules == nil {
		return ""
	}
	broker, terminal := 0, 0
	for _, info := range rules.Earnings {
		switch {
		case info.Source == "broker_identity" && info.Status == rpc.EarningsStatusNotApplicable:
			broker++
		case info.Source == "verified_terminal" && info.Status == rpc.EarningsStatusTerminalNonReporting:
			terminal++
		}
	}
	parts := make([]string, 0, 2)
	if broker > 0 {
		parts = append(parts, fmt.Sprintf("%d broker-proven nonissuer", broker))
	}
	if terminal > 0 {
		parts = append(parts, fmt.Sprintf("%d terminal/non-reporting", terminal))
	}
	if len(parts) == 0 {
		return ""
	}
	return "issuer earnings not applicable: " + strings.Join(parts, ", ")
}

func briefEarningsEvidenceInfo(rules *rpc.RulesResult) string {
	if rules == nil {
		return ""
	}
	for _, health := range rules.InputHealth {
		if health.Source == "earnings" && health.Status == rpc.SourceStatusOK && len(health.Notes) > 0 {
			return "earnings evidence informational issue: " + strings.Join(health.Notes, "; ")
		}
	}
	return ""
}

func briefWSHEntitlementNotice(rules *rpc.RulesResult) string {
	if rules == nil {
		return ""
	}
	fallback := "Nasdaq remains active; names without a usable date stay unknown, never pass"
	if slices.ContainsFunc(rules.Earnings, func(e rpc.EarningsInfo) bool { return e.Expected != nil }) {
		fallback = "names without a published date use an expected one from past SEC filings, which can raise a watch but never a pass"
	}
	for _, info := range rules.Earnings {
		for _, provider := range info.Providers {
			failure := provider.LastFailure
			if provider.Provider != "ibkr_wsh" || failure == nil ||
				failure.Code != rpc.SourceFailureNotEntitled || failure.Retryable ||
				(failure.Stage != rpc.SourceFailureStageWSHMetadata && failure.Stage != rpc.SourceFailureStageWSHEvent) {
				continue
			}
			return "optional Wall Street Horizon earnings feed unavailable because this account lacks the WSH research subscription; " + fallback
		}
	}
	return ""
}

// BorrowFeeRelevant returns nil when positions are unavailable, false for
// a known all-long book, and true only for actual short-stock exposure. Option
// positions do not make the stock-borrow fee source decision-relevant.
func BorrowFeeRelevant(pos *rpc.PositionsResult, posErr error) *bool {
	if posErr != nil || pos == nil {
		return nil
	}
	relevant := false
	for _, stock := range pos.Stocks {
		if stock.IsStock() && stock.Quantity < 0 {
			relevant = true
			break
		}
	}
	if !relevant {
		for _, group := range pos.ByUnderlying {
			if group.Stock != nil && group.Stock.IsStock() && group.Stock.Quantity < 0 {
				relevant = true
				break
			}
		}
	}
	return &relevant
}

// briefEventKindHealth maps one brief event kind to its own source-health rows
// so an unrelated source (for example an unreachable borrow-fee feed) cannot
// degrade every event row. It returns the worst matching status and the newest
// matching observation time; empty means no matching source reported.
func briefEventKindHealth(events *rpc.MarketEventsResult, kind string) (string, string, time.Time) {
	if events == nil {
		return "", "", time.Time{}
	}
	match := func(source string) bool {
		source = strings.ToLower(source)
		switch kind {
		case "halt":
			return strings.Contains(source, "halt") || strings.Contains(source, "luld")
		case "ssr":
			return strings.Contains(source, "reg_sho") || strings.Contains(source, "ssr")
		case "borrow":
			return strings.Contains(source, "borrow")
		default:
			return false
		}
	}
	rank := map[string]int{rpc.SourceStatusOK: 0, rpc.SourceStatusStale: 1, rpc.SourceStatusUnknown: 2, rpc.SourceStatusPartial: 3, rpc.SourceStatusDegraded: 4}
	worst, worstRefresh, worstRank := "", "", -1
	var lastChecked time.Time
	for _, row := range events.SourceHealth {
		if !match(row.Source) {
			continue
		}
		if r, known := rank[row.Status]; known && r > worstRank {
			worst, worstRefresh, worstRank = row.Status, row.RefreshState, r
		} else if !known && row.Status != "" && worstRank < len(rank) {
			worst, worstRefresh, worstRank = row.Status, row.RefreshState, len(rank)
		}
		if row.AsOf.After(lastChecked) {
			lastChecked = row.AsOf
		}
	}
	return worst, worstRefresh, lastChecked
}

func briefLastChecked(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return "; last checked " + at.In(time.Local).Format("2006-01-02 15:04")
}

// briefUnknownEarningsRules cross-links the earnings event row to the rules
// that govern earnings behavior. This is disclosure only — it names which
// governing rules cannot currently be evaluated; it gates nothing.
func briefUnknownEarningsRules(rules *rpc.RulesResult) []string {
	if rules == nil {
		return nil
	}
	governing := map[string]bool{"catalyst_coverage": true, "earnings_size_freeze": true, "overwrite_earnings": true, "earnings_premium_freeze": true}
	var unknown []string
	for _, row := range rules.Rules {
		if governing[row.ID] && row.Status == risk.RuleStatusUnknown {
			unknown = append(unknown, strings.ReplaceAll(row.ID, "_", " "))
		}
	}
	slices.Sort(unknown)
	return unknown
}

// UnresolvedEarnings lists the held names whose next earnings date is not
// known, each with the reason.
func UnresolvedEarnings(rules *rpc.RulesResult) []string {
	if rules == nil {
		return nil
	}
	var unresolved []string
	for _, row := range rules.Earnings {
		if row.Status == rpc.EarningsStatusNotApplicable || row.Status == rpc.EarningsStatusTerminalNonReporting {
			continue
		}
		if x := row.Expected; x != nil {
			unresolved = append(unresolved, strings.ToUpper(row.Symbol)+" (expected "+x.From+" to "+x.To+", not announced)")
			continue
		}
		if row.Date != "" && row.Source != "unknown" && (row.Status == "" || row.Status == rpc.EarningsStatusDate) {
			continue
		}
		if row.Status == rpc.EarningsStatusReported && row.ReportedOn != "" {
			unresolved = append(unresolved, strings.ToUpper(row.Symbol)+" (reported on "+row.ReportedOn+"; next date not yet published)")
			continue
		}
		reason := row.Reason
		if strings.TrimSpace(reason) == "" {
			reason = row.Status
		}
		if strings.TrimSpace(reason) == "" {
			reason = "not_observed"
		}
		if reason == earnings.ReasonDateWithdrawn {
			reason = "published date withdrawn before the day"
		}
		unresolved = append(unresolved, strings.ToUpper(row.Symbol)+" ("+strings.ReplaceAll(reason, "_", " ")+")")
	}
	slices.Sort(unresolved)
	return unresolved
}

func mapKeysSorted(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		if key != "" {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}
