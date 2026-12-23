// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// gammaStrikeJobs builds the per-expiry strike grids, ordered ATM-outward, and
// reports whether the strike budget cut any of them.
//
// Iteration order matters: secDefOptParams returns a dedupe SUPERSET
// of strikes across exchanges, so the strike list contains
// candidates that don't exist as listed contracts on every expiry
// (especially far-OTM strikes that exist only for select events).
// Far-OTM legs also rarely have IV ticks flowing pre-market — the
// model-computation engine only fires for actively-quoted strikes.
// Processing strikes nearest-ATM first means the compute hits
// liquid, listed strikes quickly and accumulates legs while the
// worker pool drains the long tail of dead candidates in the
// background. With the empirical 5 % throttle threshold, this also
// avoids a worst-case where the first 50 attempts are all far-OTM
// failures and the compute aborts before ever reaching ATM.
func gammaStrikeJobs(picked []pickedExpiration, spot, strikeWidthPct float64, collection *gammaCollectionDiagnostics) (jobs []gammaLegSpec, strikeBudgetCapped bool) {
	for _, p := range picked {
		strikes := filterStrikesAroundSpot(p.strikes, spot, strikeWidthPct)
		ordered := sortStrikesATMOutward(strikes, spot)
		strikeCapped := false
		if capped, ok := capStrikesATMOutward(ordered, maxGammaStrikesPerExpiry); ok {
			ordered = capped
			strikeBudgetCapped = true
			strikeCapped = true
		}
		collection.noteStrikeSelection(p, len(strikes), len(ordered), strikeCapped, maxGammaStrikesPerExpiry)
		for _, k := range ordered {
			jobs = append(jobs, gammaLegSpec{expiryYMD: p.expiryYMD, expiryDate: p.date, strike: k, right: "C", tradingClass: p.tradingClass})
			jobs = append(jobs, gammaLegSpec{expiryYMD: p.expiryYMD, expiryDate: p.date, strike: k, right: "P", tradingClass: p.tradingClass})
		}
	}
	return jobs, strikeBudgetCapped
}

// normalizeGammaParams fills in defaults for unset fields. Mirrors the
// pattern handleChainFetch uses for its own param defaults — keeps the
// wire-shape contract liberal.
func normalizeGammaParams(p rpc.GammaZeroParams) rpc.GammaZeroParams {
	if p.ExpiryCount <= 0 {
		p.ExpiryCount = defaultExpiryCount
	}
	if p.StrikeWidthPct <= 0 {
		p.StrikeWidthPct = defaultStrikeWidthPct
	}
	if p.SweepRangePct <= 0 {
		p.SweepRangePct = defaultSweepRangePct
	}
	if p.WorkerCount <= 0 {
		p.WorkerCount = defaultWorkerCount
	}
	return p
}

func selectExpirationCandidates(strikes map[string][]float64, tradingClass string, now time.Time) []string {
	loc := marketcal.NewYork()
	nyNow := now.In(loc)
	today := nyNow.Format("2006-01-02")
	settlementCutoff := gammastore.ClassSettlementInstant(tradingClass, nyNow.Year(), nyNow.Month(), nyNow.Day(), loc).Add(gammastore.ClassSettlementBuffer)
	pastCutoff := nyNow.After(settlementCutoff)

	var candidates []string
	for date := range strikes {
		if date < today {
			continue // expired any time before today
		}
		if date == today && pastCutoff {
			continue // 0DTE post-settlement
		}
		candidates = append(candidates, date)
	}
	sort.Strings(candidates)
	return candidates
}

// pickExpirationSlots applies the front-week, EOW, monthly, quarterly, then
// nearest-unused policy to an already-filtered ascending candidate list.
//
// candidates: sorted ascending, must already be non-expired.
// nyNow:      NY-localised wall-clock; used by the EOW anchor.
// count:      maximum slots to fill (typical 6).
func pickExpirationSlots(candidates []string, nyNow time.Time, count int) []string {
	if count <= 0 || len(candidates) == 0 {
		return nil
	}
	used := make(map[string]struct{}, count)
	picks := make([]string, 0, count)

	// attempt tries to add the first candidate matching predicate that
	// hasn't been used yet. Returns true when the slot was filled.
	attempt := func(predicate func(string) bool) bool {
		if len(picks) >= count {
			return false
		}
		for _, d := range candidates {
			if _, ok := used[d]; ok {
				continue
			}
			if predicate(d) {
				used[d] = struct{}{}
				picks = append(picks, d)
				return true
			}
		}
		return false
	}

	always := func(string) bool { return true }

	// Slots 1-2: front-week-1, front-week-2 — nearest two unused.
	attempt(always)
	attempt(always)

	// Slot 3: EOW — this calendar week's Friday from nyNow (>= today).
	// Falls through silently when that Friday isn't in candidates or
	// has already been picked as a front-week slot.
	thisFri := thisWeekFriday(nyNow)
	attempt(func(d string) bool { return d == thisFri })

	// Slot 4: next-monthly — next 3rd-Friday in candidates.
	attempt(gammastore.IsThirdFridayDate)

	// Slot 5: next-quarterly — next 3rd-Friday of Mar/Jun/Sep/Dec.
	// Always runs even if the monthly slot already picked the quarter's
	// 3rd-Friday; the predicate skips used candidates so the quarterly
	// slot lands on the NEXT quarter, not the same one.
	attempt(isQuarterlyThirdFridayDate)

	// Fill: nearest unused until count is reached.
	for _, d := range candidates {
		if len(picks) >= count {
			break
		}
		if _, ok := used[d]; ok {
			continue
		}
		used[d] = struct{}{}
		picks = append(picks, d)
	}

	sort.Strings(picks)
	return picks
}

// thisWeekFriday returns the YYYY-MM-DD of the calendar Friday >= nyNow's
// date. When nyNow falls on a Friday the date returned is nyNow's own
// date; on Saturday/Sunday it rolls forward to the upcoming Friday.
//
// Used by the EOW anchor in pickExpirationSlots. Pure helper, no
// dependency on the strike map — that way the slot rule's "end of
// this week" semantics are independent of which specific Fridays the
// chain happens to list.
func thisWeekFriday(nyNow time.Time) string {
	daysToFri := (int(time.Friday) - int(nyNow.Weekday()) + 7) % 7
	fri := time.Date(nyNow.Year(), nyNow.Month(), nyNow.Day()+daysToFri, 0, 0, 0, 0, nyNow.Location())
	return fri.Format("2006-01-02")
}

func isSPXAMQuarterlyLastTradeDate(yyyyMMdd string) bool {
	if !gammastore.IsSPXAMMonthlyLastTradeDate(yyyyMMdd) {
		return false
	}
	t, _ := time.Parse("2006-01-02", yyyyMMdd)
	switch t.AddDate(0, 0, 1).Month() {
	case time.March, time.June, time.September, time.December:
		return true
	}
	return false
}

// isQuarterlyThirdFridayDate reports whether a YYYY-MM-DD is the 3rd
// Friday of a quarterly month (Mar / Jun / Sep / Dec). Used by the
// quarterly anchor.
func isQuarterlyThirdFridayDate(yyyyMMdd string) bool {
	if !gammastore.IsThirdFridayDate(yyyyMMdd) {
		return false
	}
	t, _ := time.Parse("2006-01-02", yyyyMMdd)
	switch t.Month() {
	case time.March, time.June, time.September, time.December:
		return true
	}
	return false
}

// sortStrikesATMOutward returns the input strike list reordered by
// absolute distance from spot, nearest first. Used by the gamma
// compute's leg-job builder so the worker pool hits liquid near-ATM
// strikes before the long tail of far-OTM candidates, most of which
// don't have IV ticks flowing pre-market and (for SPY/SPX) include
// chain-dedupe ghost strikes that aren't actually listed on every
// expiry. Stable for ties (strikes equidistant from spot keep their
// pre-sort order); strikes are float64 so exact ties on $0.50/$1
// grids are vanishingly rare in practice.
func sortStrikesATMOutward(strikes []float64, spot float64) []float64 {
	if len(strikes) <= 1 {
		return strikes
	}
	out := make([]float64, len(strikes))
	copy(out, strikes)
	sort.SliceStable(out, func(i, j int) bool {
		return math.Abs(out[i]-spot) < math.Abs(out[j]-spot)
	})
	return out
}

func capStrikesATMOutward(strikes []float64, maxCount int) ([]float64, bool) {
	if maxCount <= 0 || len(strikes) <= maxCount {
		return strikes, false
	}
	return strikes[:maxCount], true
}

// filterStrikesAroundSpot returns the subset of listed strikes within
// ±widthPct of spot, sorted ascending. The input slice may not be
// sorted — sort defensively because FetchOptionExpiryStrikes only
// dedupes, it doesn't promise order.
func filterStrikesAroundSpot(strikes []float64, spot, widthPct float64) []float64 {
	if spot <= 0 || widthPct <= 0 || len(strikes) == 0 {
		return nil
	}
	lo := spot * (1 - widthPct)
	hi := spot * (1 + widthPct)
	var out []float64
	for _, k := range strikes {
		if k >= lo && k <= hi {
			out = append(out, k)
		}
	}
	sort.Float64s(out)
	return out
}

// compactExpiry converts YYYY-MM-DD to YYYYMMDD — the format
// SubscribeOption (via resolveOptionContract) and the rest of the
// option-subscription path expect.
func compactExpiry(date string) string {
	if len(date) == 10 && date[4] == '-' && date[7] == '-' {
		return date[:4] + date[5:7] + date[8:10]
	}
	return date // best-effort
}

func gammaPrewarmKey(tradingClass, expiryYMD string) string {
	return strings.ToUpper(strings.TrimSpace(tradingClass)) + "|" + strings.TrimSpace(expiryYMD)
}

// keepGammaJobAfterPrewarm reports whether a leg job survives the
// post-prewarm cache filter. A cached contract always survives. An uncached
// job survives only while the per-leg resolver fallback is still an option:
// its expiry's prewarm must be incomplete (a complete prewarm IS the
// gateway's authoritative listing — absence means no such contract) and the
// prewarm failure class must not block fallback (zero-detail and timeout
// classes would just re-pay the timeout per leg and trip the throttle
// detector).
func keepGammaJobAfterPrewarm(prewarmComplete, cached, fallbackBlocked bool) bool {
	if prewarmComplete || fallbackBlocked {
		return cached
	}
	return true
}

func gammaPrewarmFailureBlocksFallback(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline") {
		return true
	}
	// A broker rejection closes fallback like the timeout it now replaces: the
	// per-leg resolver retries the same routes without observing rejections,
	// so each uncached leg would wait out every route timeout.
	if _, ok := errors.AsType[*ibkrlib.ContractDetailsRequestError](err); ok {
		return true
	}
	if classifyGammaLegFailure(err) != gammaLegFailureContractMissing {
		return false
	}
	return strings.Contains(lower, "returned zero contract details")
}
