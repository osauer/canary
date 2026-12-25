// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Fingerprint names one verdict for the rows sized on it: the
// evaluation time, the status, the risk and budget figures, the policy and
// the book's leg quantities. Two evaluations of the same book at the same
// instant share it; any other reading has its own.
func Fingerprint(res *rpc.MandateRiskResult) string {
	if res == nil || res.Verdict == nil {
		return ""
	}
	v := res.Verdict
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|", v.AsOf.UTC().Format(time.RFC3339Nano), v.Status)
	if v.Risk != nil {
		fmt.Fprintf(&b, "%.6f|", v.Risk.SDAnnualBase)
	}
	fmt.Fprintf(&b, "%.6f|", v.Capital.BudgetAnnualSD)
	if res.PolicyFingerprint != nil {
		b.WriteString(res.PolicyFingerprint.Key)
	}
	for _, l := range v.Legs {
		fmt.Fprintf(&b, "|%s=%g", l.ID, l.Quantity)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:6])
}

func PolicyView(m *risk.ConstitutionMandate) *rpc.MandatePolicyView {
	if m == nil {
		return nil
	}
	v := &rpc.MandatePolicyView{MaxLossPct: riskcapital.ValueOrZero(m.MaxLossPct), VolTargetPct: riskcapital.ValueOrZero(m.VolTargetPct), TaxReserveBase: riskcapital.ValueOrZero(m.TaxReserveBase),
		StartedAt: m.StartedAt, GapShockPct: riskcapital.ValueOrZero(m.GapShockPct), IndexGapShockPct: m.IndexGapShockPct, GapRoomPct: riskcapital.ValueOrZero(m.GapRoomPct), Unapproved: m.UnapprovedKeys()}
	if m.Sleeves != nil {
		v.Sleeves = &rpc.MandateSleevesView{OwnerVolPct: m.Sleeves.OwnerVolPct, CoreVolPct: m.Sleeves.CoreVolPct, OverlayVolPct: m.Sleeves.OverlayVolPct, OwnerStopPct: m.Sleeves.OwnerStopPct}
	}
	return v
}

// StatusSentence states a verdict in one sentence for a refusal.
func StatusSentence(v *mandate.Verdict, ccy string) string {
	switch v.Status {
	case mandate.StatusUnknown:
		why := "no reason given"
		if len(v.Reasons) > 0 {
			why = v.Reasons[0]
		}
		return "the mandate risk cannot be measured: " + why
	case mandate.StatusOver, mandate.StatusReduce:
		var parts []string
		if l := v.Loss; l != nil && (l.TotalBase > l.RoomBase || v.Capital.Known && !(v.Capital.Room > 0)) {
			parts = append(parts, lossSentence(l, ccy))
		} else if l == nil && v.Risk != nil {
			// A verdict kept by an older daemon: the volatility was its headline.
			parts = append(parts, fmt.Sprintf("the mandate risk %s a year is over the budget %s", riskcapital.FormatMoney(v.Risk.SDAnnualBase, ccy), riskcapital.FormatMoney(v.Capital.BudgetAnnualSD, ccy)))
		}
		if v.Stresses != nil && len(v.Stresses.GapBreaches) > 0 {
			parts = append(parts, "a gap in "+strings.Join(v.Stresses.GapBreaches, ", ")+" would lose more than the gap cap "+riskcapital.FormatMoney(v.Stresses.GapCapBase, ccy))
		}
		if len(parts) == 0 {
			return "the mandate reads " + v.Status
		}
		return strings.Join(parts, "; ")
	}
	return "the loss measure is within the mandate's maximum loss"
}

// lossSentence states the loss measure against the loss room: "the
// loss measure 140,000 EUR (options at today's value 120,000 EUR, stop loss
// 20,000 EUR; protection 9,000 EUR is not counted) is over the mandate's
// loss room 69,000 EUR (203%)".
func lossSentence(l *mandate.LossMeasure, ccy string) string {
	parts := fmt.Sprintf("options at today's value %s, stop loss %s", riskcapital.FormatMoney(l.PremiumBase, ccy), riskcapital.FormatMoney(l.StopLossBase, ccy))
	if l.ProtectionExcessBase > 0 {
		parts += fmt.Sprintf(", of which %s is index puts past the hedge band", riskcapital.FormatMoney(l.ProtectionExcessBase, ccy))
	}
	if l.ProtectionBase > 0 {
		parts += fmt.Sprintf("; protection %s is not counted", riskcapital.FormatMoney(l.ProtectionBase, ccy))
	}
	sentence := fmt.Sprintf("the loss measure %s (%s) is over the mandate's loss room %s", riskcapital.FormatMoney(l.TotalBase, ccy), parts, riskcapital.FormatMoney(l.RoomBase, ccy))
	if l.RoomBase > 0 && !math.IsInf(l.RatioToRoom, 0) {
		sentence += fmt.Sprintf(" (%.0f%%)", l.RatioToRoom*100)
	} else if !(l.RoomBase > 0) {
		sentence += " (the loss has reached the mandate's maximum, so no loss room is left)"
	}
	return sentence
}
