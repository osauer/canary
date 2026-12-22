// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"errors"
	"math"
	"time"

	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// MethodFX reads cached completed-day valuation attribution.
const MethodFX = "reporting.fx"

// MethodFXBackfill resumes owner-triggered statement acquisition.
const MethodFXBackfill = "reporting.fx.backfill"

// FXSchemaVersion identifies the missing-aware attribution contract.
const FXSchemaVersion = "canary-fx-v1"

// FXResult is [canaryrpc.FXResult].
type FXResult = canaryrpc.FXResult

// FXDay is [canaryrpc.FXDay].
type FXDay = canaryrpc.FXDay

// FXPeriod is [canaryrpc.FXPeriod].
type FXPeriod = canaryrpc.FXPeriod

// FXBackfill is [canaryrpc.FXBackfill].
type FXBackfill = canaryrpc.FXBackfill

// ValidateFXResult rejects malformed or uncertified attribution envelopes.
func ValidateFXResult(r FXResult) error {
	if r.SchemaVersion != FXSchemaVersion || r.AsOf.IsZero() || r.Method != "closing_native_book_v1" || r.Days == nil || r.Periods == nil {
		return errors.New("invalid FX envelope")
	}
	if r.State != "available" && r.State != "no_exposure" && r.State != "partial" && r.State != "unavailable" {
		return errors.New("invalid FX result state")
	}
	if r.Backfill.SnapshotDays < 0 || r.Backfill.ExpectedSnapshots < r.Backfill.SnapshotDays {
		return errors.New("invalid FX backfill coverage")
	}
	if r.Through != "" {
		if _, err := time.Parse("2006-01-02", r.Through); err != nil {
			return errors.New("invalid FX cutoff")
		}
	}
	if err := validateFXDays(r.Days); err != nil {
		return err
	}
	keys := map[string]bool{}
	if len(r.Periods) != 0 && len(r.Periods) != 4 {
		return errors.New("invalid FX period selection")
	}
	for _, p := range r.Periods {
		if keys[p.Key] || (p.Key != "day" && p.Key != "week" && p.Key != "month" && p.Key != "ytd") {
			return errors.New("invalid FX period key")
		}
		keys[p.Key] = true
		if err := validateFXPeriod(p, r.Through); err != nil {
			return err
		}
		if err := validateFXPeriodEvidence(p, r.Days); err != nil {
			return err
		}
	}
	if len(r.Periods) == 0 && r.State != "unavailable" {
		return errors.New("FX state without periods")
	}
	return nil
}

// validateFXDays checks that the days ascend and that each carries either a
// reconciled contribution or the reason it has none.
func validateFXDays(days []FXDay) error {
	prev := ""
	for _, d := range days {
		if _, err := time.Parse("2006-01-02", d.Day); err != nil || d.Day <= prev {
			return errors.New("invalid FX reporting days")
		}
		prev = d.Day
		for _, v := range []*float64{d.Contribution, d.ReconciliationResidual} {
			if v != nil && (math.IsNaN(*v) || math.IsInf(*v, 0)) {
				return errors.New("non-finite FX evidence")
			}
		}
		if d.Contribution == nil && d.Reason == "" {
			return errors.New("missing FX evidence reason")
		}
		if d.Contribution != nil {
			if _, err := time.Parse("2006-01-02", d.PreviousDay); err != nil || d.PreviousDay >= d.Day || d.Reason != "" || d.ReconciliationResidual == nil || math.Abs(*d.ReconciliationResidual) > .03 {
				return errors.New("uncertified daily FX evidence")
			}
		}
	}
	return nil
}

// validateFXPeriod checks one period on its own: its dates end at the
// result's cutoff, its missing days match its counts, and it carries a total
// exactly when its state certifies one.
func validateFXPeriod(p FXPeriod, through string) error {
	if _, err := time.Parse("2006-01-02", p.From); err != nil || p.From > p.Through || p.Through != through {
		return errors.New("invalid FX period boundaries")
	}
	if p.MissingDays == nil || p.ObservedDays < 0 || p.ExpectedDays < 0 || p.ObservedDays > p.ExpectedDays || len(p.MissingDays) != p.ExpectedDays-p.ObservedDays {
		return errors.New("invalid FX period coverage")
	}
	switch p.State {
	case "available", "no_exposure":
		if p.Contribution == nil || len(p.MissingDays) != 0 || p.ExpectedDays == 0 || p.ObservedDays != p.ExpectedDays {
			return errors.New("uncertified FX total")
		}
	case "unavailable", "partial":
		if p.Contribution != nil {
			return errors.New("incomplete FX total")
		}
	default:
		return errors.New("invalid FX period state")
	}
	if p.Contribution != nil && (math.IsNaN(*p.Contribution) || math.IsInf(*p.Contribution, 0)) {
		return errors.New("invalid FX total")
	}
	return nil
}

// validateFXPeriodEvidence checks a valid period against the days it covers:
// its counts, gaps and total, and that no_exposure means no foreign day.
func validateFXPeriodEvidence(p FXPeriod, days []FXDay) error {
	expected, observed, total := 0, 0, 0.
	missing := []string{}
	for _, d := range days {
		if d.Day < p.From || d.Day > p.Through {
			continue
		}
		expected++
		if d.Contribution == nil {
			missing = append(missing, d.Day)
		} else {
			observed++
			total += *d.Contribution
		}
	}
	if expected != p.ExpectedDays || observed != p.ObservedDays {
		return errors.New("FX coverage differs from daily evidence")
	}
	for i, day := range missing {
		if p.MissingDays[i] != day {
			return errors.New("FX gaps differ from daily evidence")
		}
	}
	if p.Contribution != nil && math.Abs(*p.Contribution-total) > .000001 {
		return errors.New("FX total differs from daily evidence")
	}
	if p.State == "no_exposure" {
		if *p.Contribution != 0 {
			return errors.New("nonzero FX without exposure")
		}
		for _, d := range days {
			if d.Day >= p.From && d.Day <= p.Through && (d.Foreign || d.Contribution == nil || *d.Contribution != 0) {
				return errors.New("foreign FX without exposure")
			}
		}
	}
	return nil
}
