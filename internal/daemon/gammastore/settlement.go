// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammastore

import (
	"strings"
	"time"
)

// MethodToken is the wire token stamped on persisted zero-gamma snapshots.
const MethodToken = "bs-gamma-profile-v4-local-sign-class-skew"

// ClassSettlementBuffer is the post-settlement grace window the
// expiry-filter uses before tagging a same-day listing as "expired."
// Mirrors the original 15-minute buffer on the unified 16:15 cutoff;
// applied symmetrically to AM-settled and PM-settled classes so the
// boundary semantics stay consistent across the SPX/SPXW split.
const ClassSettlementBuffer = 15 * time.Minute

func normSym(s string) string {
	return strings.ToUpper(strings.TrimSpace(s))
}

// DisplayExpiry formats YYYYMMDD as YYYY-MM-DD and leaves anything else alone.
func DisplayExpiry(expiryYMD string) string {
	if len(expiryYMD) == 8 {
		return expiryYMD[:4] + "-" + expiryYMD[4:6] + "-" + expiryYMD[6:8]
	}
	return expiryYMD
}

// CompactExpiry converts YYYY-MM-DD to YYYYMMDD — the format
// SubscribeOption (via resolveOptionContract) and the rest of the
// option-subscription path expect.
func CompactExpiry(date string) string {
	if len(date) == 10 && date[4] == '-' && date[7] == '-' {
		return date[:4] + date[5:7] + date[8:10]
	}
	return date // best-effort
}

// IsThirdFridayDate reports whether a YYYY-MM-DD string is the 3rd
// Friday of its month. 3rd Fridays fall on days 15-21 — the only
// Friday in that span each month. Used by the monthly anchor.
func IsThirdFridayDate(yyyyMMdd string) bool {
	t, err := time.Parse("2006-01-02", yyyyMMdd)
	if err != nil || t.Weekday() != time.Friday {
		return false
	}
	d := t.Day()
	return d >= 15 && d <= 21
}

// IsSPXAMMonthlyLastTradeDate reports whether the YYYY-MM-DD date is the
// Thursday before a third Friday, the last day AM-settled SPX monthlies trade.
func IsSPXAMMonthlyLastTradeDate(yyyyMMdd string) bool {
	t, err := time.Parse("2006-01-02", yyyyMMdd)
	if err != nil || t.Weekday() != time.Thursday {
		return false
	}
	return IsThirdFridayDate(t.AddDate(0, 0, 1).Format("2006-01-02"))
}

// ClassSettlementInstant returns the NY-time settlement instant for an
// option of the given trading class on the supplied chain date. SPX-class
// standard monthlies are AM-settled at 09:30 ET against the SET special
// opening quotation, but IBKR/TWS keys those contracts by their Thursday
// last-trade date; when the supplied date is that Thursday key, settlement
// rolls to Friday 09:30. SPXW weeklies and everything else are PM-settled
// at 16:00 ET. Empty class is treated as the PM default for back-compat
// with single-class callers (SPY, equities).
//
// Used by dteYears to compute time-to-expiry under the correct
// settlement convention, and by selectExpirationCandidates (with
// ClassSettlementBuffer) to decide whether a same-day listing is already
// past its cash-settlement window.
func ClassSettlementInstant(tradingClass string, year int, month time.Month, day int, loc *time.Location) time.Time {
	if strings.EqualFold(strings.TrimSpace(tradingClass), "SPX") {
		sessionDate := time.Date(year, month, day, 0, 0, 0, 0, loc)
		if IsSPXAMMonthlyLastTradeDate(sessionDate.Format("2006-01-02")) {
			sessionDate = sessionDate.AddDate(0, 0, 1)
			return time.Date(sessionDate.Year(), sessionDate.Month(), sessionDate.Day(), 9, 30, 0, 0, loc)
		}
		return time.Date(year, month, day, 9, 30, 0, 0, loc)
	}
	return time.Date(year, month, day, 16, 0, 0, 0, loc)
}
