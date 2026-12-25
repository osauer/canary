// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// SkippedSiblings is the count key of statements left out because they belong
// to another account.
const SkippedSiblings = "skipped_sibling_statements"

// ScopeIdentity is the opaque name of the reconciled account in a report id.
func ScopeIdentity(scope stateio.BrokerScope) string {
	if !scope.Concrete() {
		return ""
	}
	return stateio.OpaqueIdentity("reconciliation-scope-v1", strings.ToUpper(strings.TrimSpace(scope.KeyAccount())), strings.ToLower(strings.TrimSpace(scope.Mode)))
}

// SplitEvents separates the declared events the statements cover from those
// after their last day, and sums the flows of the latter.
func SplitEvents(events []riskcapital.CapitalEventV1, ctx riskcapital.CapitalReplayContext, coverageTo time.Time) (within, bridges []riskcapital.CapitalEventV1, bridgeFlows float64) {
	within = make([]riskcapital.CapitalEventV1, 0, len(events))
	for _, ev := range events {
		effectiveAt := ev.EffectiveAt
		if effectiveAt.IsZero() {
			effectiveAt = ev.At
		}
		preGenesis := ctx.Seeded && !ctx.GenesisAt.IsZero() && riskcapital.UTCDateBefore(effectiveAt, ctx.GenesisAt)
		if preGenesis || (!coverageTo.IsZero() && !riskcapital.UTCDateAfter(effectiveAt, coverageTo)) {
			within = append(within, ev)
			continue
		}
		bridges = append(bridges, ev)
		if ev.Type == "deposit" {
			bridgeFlows += ev.AmountBase
		} else if ev.Type == "withdrawal" {
			bridgeFlows -= ev.AmountBase
		}
	}
	return within, bridges, bridgeFlows
}

// PolicyOf is the policy's reconciliation section, nil while any matching key
// is unset.
func PolicyOf(c *risk.Constitution) *risk.ConstitutionRecon {
	if c == nil {
		return nil
	}
	r := c.Recon
	if r.AmountTolerancePct == nil || r.AmountToleranceMin == nil || r.DateWindowBusinessDays == nil || r.MaxReportAgeDays == nil {
		return nil
	}
	return &r
}

// MatchFlows pairs statement flows with declared events. Bijective
// matches only: a flow or event with more than one candidate is ambiguous
// and surfaces as an exception (never-false-match).
func MatchFlows(flows []riskcapital.ReconFlow, events []riskcapital.CapitalEventV1, rc *risk.ConstitutionRecon) ([]rpc.ReconException, map[string]bool) {
	tolerance := func(stmtAmount float64) float64 {
		return max(math.Abs(stmtAmount)**rc.AmountTolerancePct/100, *rc.AmountToleranceMin)
	}
	signed := func(ev riskcapital.CapitalEventV1) float64 {
		if ev.Type == "withdrawal" {
			return -ev.AmountBase
		}
		return ev.AmountBase
	}
	amountOK := func(f riskcapital.ReconFlow, ev riskcapital.CapitalEventV1) bool {
		return math.Abs(f.AmountBase-signed(ev)) <= tolerance(f.AmountBase)
	}
	dateOK := func(f riskcapital.ReconFlow, ev riskcapital.CapitalEventV1, window int) bool {
		return BusinessDaysApart(f.ValueDate, ev.EffectiveAt) <= window
	}

	flowCands := make([][]int, len(flows))
	eventCands := make([][]int, len(events))
	for fi, f := range flows {
		for ei, ev := range events {
			if amountOK(f, ev) && dateOK(f, ev, *rc.DateWindowBusinessDays) {
				flowCands[fi] = append(flowCands[fi], ei)
				eventCands[ei] = append(eventCands[ei], fi)
			}
		}
	}

	var out []rpc.ReconException
	matched := make(map[string]bool)
	flowDone := make([]bool, len(flows))
	eventDone := make([]bool, len(events))
	for fi, cands := range flowCands {
		switch {
		case len(cands) == 1 && len(eventCands[cands[0]]) == 1:
			flowDone[fi] = true
			eventDone[cands[0]] = true // matched
			matched[flows[fi].ID] = true
		case len(cands) > 1:
			f := flows[fi]
			amt := f.AmountBase
			out = append(out, rpc.ReconException{LineID: f.ID, Category: rpc.ReconAmbiguous, Type: f.Type, Description: f.Desc,
				ValueDate: f.ValueDate, AmountBase: &amt, Note: fmt.Sprintf("%d declared events qualify; tighten dates or amounts, never guessed", len(cands))})
			flowDone[fi] = true
		case len(cands) == 1: // its event serves multiple flows
			f := flows[fi]
			amt := f.AmountBase
			out = append(out, rpc.ReconException{LineID: f.ID, Category: rpc.ReconAmbiguous, Type: f.Type, Description: f.Desc,
				ValueDate: f.ValueDate, AmountBase: &amt, Note: "the qualifying declared event also matches another statement flow"})
			flowDone[fi] = true
		}
	}
	// Unmatched flows: probe for near-misses to name the exception well.
	for fi, f := range flows {
		if flowDone[fi] {
			continue
		}
		amt := f.AmountBase
		ex := rpc.ReconException{LineID: f.ID, Type: f.Type, Description: f.Desc, ValueDate: f.ValueDate, AmountBase: &amt}
		found := false
		for ei, ev := range events {
			if eventDone[ei] {
				continue
			}
			evAmt := signed(ev)
			// Plausibility bound for the amount_mismatch pairing: same
			// direction and within 10% of each other. Anything looser
			// glues unrelated flows together and hides a genuinely
			// missing line behind a nonsense pair. Categorization only —
			// both categories are exceptions the operator must resolve.
			sameSign := (f.AmountBase >= 0) == (evAmt >= 0)
			rel := math.Abs(f.AmountBase-evAmt) / max(math.Abs(f.AmountBase), math.Abs(evAmt))
			switch {
			case dateOK(f, ev, *rc.DateWindowBusinessDays) && sameSign && rel <= 0.10:
				ex.Category = rpc.ReconAmountMismatch
				ex.EventAt = ev.EffectiveAt
				ex.EventAmountBase = &evAmt
				ex.Note = "dates align but amounts differ beyond tolerance"
			case amountOK(f, ev) && dateOK(f, ev, 3**rc.DateWindowBusinessDays):
				ex.Category = rpc.ReconDateMismatch
				ex.EventAt = ev.EffectiveAt
				ex.EventAmountBase = &evAmt
				ex.Note = "amounts align but the declared effective date is outside the window"
			default:
				continue
			}
			eventDone[ei] = true
			found = true
			break
		}
		if !found {
			ex.Category = rpc.ReconMissingFromLedger
			ex.Note = "statement flow with no declared capital event; declare it or dismiss with a reason"
		}
		out = append(out, ex)
	}
	for ei, ev := range events {
		if eventDone[ei] {
			continue
		}
		evAmt := signed(ev)
		out = append(out, rpc.ReconException{
			LineID:          "event-" + ev.At.UTC().Format("20060102-150405") + fmt.Sprintf("-%d", ei),
			Category:        rpc.ReconLedgerOnly,
			Type:            ev.Type,
			Description:     ev.Note,
			EventAt:         ev.EffectiveAt,
			EventAmountBase: &evAmt,
			Note:            "declared event with no statement flow; a loss dressed as a withdrawal would land here",
		})
	}
	return out, matched
}

// PartitionBaseline separates the flows from before the runtime's seeded
// baseline, which no ledger event explains, from those to match.
func PartitionBaseline(flows []riskcapital.ReconFlow, ctx riskcapital.CapitalReplayContext) ([]riskcapital.ReconFlow, []rpc.ReconException) {
	if !ctx.Seeded || ctx.GenesisAt.IsZero() {
		return flows, nil
	}
	matchable := make([]riskcapital.ReconFlow, 0, len(flows))
	var baseline []rpc.ReconException
	for _, flow := range flows {
		if !riskcapital.UTCDateBefore(flow.ValueDate, ctx.GenesisAt) {
			matchable = append(matchable, flow)
			continue
		}
		amount := flow.AmountBase
		baseline = append(baseline, rpc.ReconException{
			LineID:      flow.ID,
			Category:    rpc.ReconBaseline,
			Type:        flow.Type,
			Description: flow.Desc,
			ValueDate:   flow.ValueDate,
			AmountBase:  &amount,
			PreGenesis:  true,
			Note:        "embedded in the seeded baseline (pre-genesis); no ledger event belongs here",
		})
	}
	return matchable, baseline
}

// BusinessDaysApart counts weekdays strictly between the earlier and later
// timestamp's calendar days (same day = 0). Exchange holidays deliberately
// not modeled: a one-holiday slack belongs in the policy window.
func BusinessDaysApart(a, b time.Time) int {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	if da.After(db) {
		da, db = db, da
	}
	n := 0
	for d := da.AddDate(0, 0, 1); !d.After(db); d = d.AddDate(0, 0, 1) {
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			n++
		}
	}
	return n
}

// ReportID pins the classified content, coverage, statement freshness,
// and policy identity. The v2 projection stays byte-identical; v3 additionally
// pins full row content so a confirmed restatement cannot reuse an id.
func ReportID(exceptions, baseline, confirmed []rpc.ReconException, statementFlows []riskcapital.ReconFlow, bridgeEvents []riskcapital.CapitalEventV1, from, to, stmtAsOf time.Time, pol *risk.Constitution, scopeIdentity string, equity *rpc.ReconEquityCheck) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|", scopeIdentity, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), stmtAsOf.UTC().Format(time.RFC3339))
	if pol != nil {
		fmt.Fprintf(h, "%s|", pol.FingerprintKey())
	}
	if pol == nil || !pol.Semantics().StatementReconciliation {
		for _, ex := range exceptions {
			fmt.Fprintf(h, "%s|%s|%t\n", ex.LineID, ex.Category, ex.Dismissed)
		}
		for _, row := range baseline {
			fmt.Fprintf(h, "%s|%s|%t\n", row.LineID, rpc.ReconBaseline, false)
		}
	} else {
		raw, _ := json.Marshal(equity)
		h.Write(raw)
		flows := append([]riskcapital.ReconFlow(nil), statementFlows...)
		sort.Slice(flows, func(i, j int) bool { return flows[i].ID < flows[j].ID })
		for _, flow := range flows {
			fmt.Fprintf(h, "flow|%s|%s|%s|%s|%.17g\n", flow.ID, flow.Type, flow.Desc, flow.ValueDate.UTC().Format(time.RFC3339Nano), flow.AmountBase)
		}
		for _, ev := range bridgeEvents {
			fmt.Fprintf(h, "bridge|%s|%s|%.17g|%s|%s\n", ev.At.UTC().Format(time.RFC3339Nano), ev.Type, ev.AmountBase,
				ev.EffectiveAt.UTC().Format(time.RFC3339Nano), ev.Note)
		}
		for _, rows := range [][]rpc.ReconException{exceptions, baseline, confirmed} {
			for _, row := range rows {
				raw, _ := json.Marshal(row)
				h.Write(raw)
				h.Write([]byte{'\n'})
			}
		}
	}
	return "recon-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// StatementsHealth is the statement source row of a reconciliation:
// degraded when rejected retained statements were left out, with the number
// skipped because they belong to another account.
func StatementsHealth(rejected, skipped int) rpc.SourceHealth {
	skippedNote := fmt.Sprintf("%s=%d", SkippedSiblings, skipped)
	if rejected == 0 {
		return rpc.SourceHealth{Source: "statements", Status: "ok", Notes: []string{skippedNote}}
	}
	return rpc.SourceHealth{Source: "statements", Status: "degraded", Notes: []string{
		rpc.ReconReportReasonResponseInvalid,
		fmt.Sprintf("invalid_retained_statements=%d", rejected),
		skippedNote,
	}}
}
