// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// ProcessState rolls the process rows up into the section's state.
func ProcessState(process rpc.BriefProcessSection) rpc.BriefRowState {
	rows := []rpc.BriefRowState{
		process.Reconcile.BriefRowState, process.AutoExtend.BriefRowState,
		process.Rules.BriefRowState,
	}
	if process.MonthlyPulse != nil {
		rows = append(rows, briefview.MonthlyPulseState(process.MonthlyPulse.Status))
	}
	return SectionState("process", rows...)
}

// Rules counts the rulebook's rows by outcome and says whether one needs
// action.
func Rules(current *rpc.RulesResult) rpc.BriefRulesRow {
	row := rpc.BriefRulesRow{BriefRowState: briefview.OKState("all due current rulebook checks pass")}
	if current == nil {
		row.BriefRowState = briefview.UnavailableState("rulebook snapshot unavailable")
		return row
	}
	for _, r := range current.Rules {
		mode := r.Mode
		if mode == "" {
			mode = risk.RuleModeAlert
		}
		if mode == risk.RuleModeOff {
			row.NotEvaluated++
			continue
		}
		if mode == risk.RuleModeTrack {
			if r.Status != risk.RuleStatusPass && r.Status != risk.RuleStatusNotEvaluated {
				row.Track++
			}
			if r.Status == risk.RuleStatusPass {
				row.Pass++
			}
			continue
		}
		switch r.Status {
		case risk.RuleStatusPass:
			row.Pass++
		case risk.RuleStatusInfo:
			row.Info++
		case risk.RuleStatusWatch:
			row.Watch++
		case risk.RuleStatusAct:
			row.Act++
		case risk.RuleStatusUnknown:
			row.Unknown++
		case risk.RuleStatusNotEvaluated:
			row.NotEvaluated++
		default:
			// An unrecognized future status remains fail-closed until every
			// brief consumer learns its semantics.
			row.Unknown++
		}
	}
	switch {
	case row.Act > 0:
		row.BriefRowState = briefview.AttentionState(fmt.Sprintf("%d current %s %s action", row.Act, wording.PluralNoun(row.Act, "rule"), wording.Plural(row.Act, "requires", "require")))
	case row.Watch > 0 || row.Unknown > 0 || current.Status == "degraded":
		row.BriefRowState = briefview.DegradedState(fmt.Sprintf("current rulebook: %d watch, %d unknown, %d not evaluated", row.Watch, row.Unknown, row.NotEvaluated))
	case row.Track > 0:
		row.Detail = fmt.Sprintf("no alerting rule needs attention; %d tracked finding(s), %d not evaluated", row.Track, row.NotEvaluated)
	case row.NotEvaluated > 0:
		row.Detail = fmt.Sprintf("all due current rulebook checks pass; %d not evaluated", row.NotEvaluated)
	}
	return row
}

// Fingerprint identifies what the brief says, not how the prose presents it.
func Fingerprint(res *rpc.BriefResult) string {
	projection := struct {
		Review rpc.BriefReviewSection
		Ready  rpc.BriefReadySection
	}{res.Review, res.Ready}
	raw, _ := json.Marshal(projection)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SectionState rolls a section up to its worst child — attention
// outranks data problems — and states completeness separately in the detail
// so an all-green header can never sit above a row that needs eyes.
func SectionState(name string, rows ...rpc.BriefRowState) rpc.BriefRowState {
	ok, attention, unavailable := 0, 0, 0
	for _, row := range rows {
		switch row.Status {
		case rpc.BriefStatusOK:
			ok++
		case rpc.BriefStatusAttention:
			attention++
		case rpc.BriefStatusUnavailable:
			unavailable++
		}
	}
	degraded := len(rows) - ok - attention - unavailable
	if len(rows) > 0 && unavailable == len(rows) {
		return briefview.UnavailableState(name + " section unavailable")
	}
	if attention > 0 {
		verb := "need"
		if attention == 1 {
			verb = "needs"
		}
		detail := fmt.Sprintf("%s: %d of %d %s %s attention", name, attention, len(rows), wording.PluralNoun(len(rows), "row"), verb)
		if degraded+unavailable > 0 {
			detail += fmt.Sprintf("; %d degraded or unavailable", degraded+unavailable)
		}
		return briefview.AttentionState(detail)
	}
	if ok != len(rows) {
		return briefview.DegradedState(fmt.Sprintf("%s: %d of %d %s degraded or unavailable", name, degraded+unavailable, len(rows), wording.PluralNoun(len(rows), "row")))
	}
	return briefview.OKState(name + " section complete")
}
