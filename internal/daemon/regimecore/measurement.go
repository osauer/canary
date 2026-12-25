// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// historyCurrent reports whether the last bar is from the last completed
// session or today's.
func historyCurrent(bars []ibkrlib.HistoricalBar, now time.Time) bool {
	if len(bars) == 0 {
		return false
	}
	date := HistoryBarSessionDate(bars[len(bars)-1])
	return date != "" && date >= spx.CompletedSessionKey(now) && date <= stateio.NYSessionKey(now)
}

// The row is judged on settled daily closes, so its clock is the session of
// those closes; the live quotes carry their own times in their qualities. A
// Current quote cannot freshen a stale SMA or annual-high baseline in the
// source summary.
func hygspyRowAsOf(now time.Time, r rpc.RegimeHYGSPYDivergence) *rpc.RegimeAsOfSummary {
	out := gatewayAsOf(now, r.Status, r.HYGDataType, "IBKR HYG/SPY quotes plus HMDS daily bars", r.HYGQuality, r.HYG50DMAQuality, r.SPYQuality, r.SPY52WHighQuality)
	if r.CloseSession != "" && (r.Status == rpc.RegimeStatusOK || r.Status == rpc.RegimeStatusStale) {
		out = officialRowAsOf(now, r.CloseSession, "IBKR HMDS settled daily closes (HYG, SPY); live quotes shown, not banded", r.Status)
	}
	for _, missing := range r.FieldsMissing {
		var q *rpc.Quality
		if missing == "hyg_history_stale" {
			q = r.HYG50DMAQuality
		}
		if missing == "spy_history_stale" {
			q = r.SPY52WHighQuality
		}
		if q != nil && !q.AsOf.IsZero() && (out.Time.IsZero() || q.AsOf.Before(out.Time)) {
			out = asOfSummary("historical baseline stale", "stale", out.Source, q.AsOf, q.AsOf.Format("2006-01-02"), now)
		}
	}
	return out
}
