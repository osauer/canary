// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// SessionMarket names a bond line's session in readiness; it is no
// exchange calendar.
const SessionMarket marketcal.Market = "bond"

// SessionOf is when a line's DAY order can fill: its liquid (else
// trading) hours from contract details. Missing or malformed hours remain
// unknown; assumed weekday hours have no execution authority.
func SessionOf(line *ibkrlib.BondContractDetails, instrument string, now time.Time) *rpc.BondSession {
	conv := ConventionOf(instrument)
	if line != nil {
		if windows, source, ok := line.SessionWindows(); ok {
			s := &rpc.BondSession{Source: source, Label: nonEmptyString(conv.SessionLabel, "Bond line") + " (contract hours)", TimeZone: line.TimeZoneID}
			for _, w := range windows {
				s.Windows = append(s.Windows, rpc.BondSessionWindow{Open: w.Open, Close: w.Close})
			}
			return s
		}
	}
	return nil
}

// SessionAt reads a bond session at an instant the way readiness reads
// an exchange calendar: open inside a window, closed before the next one
// (with its open), unknown past the last window the session names.
func SessionAt(sess *rpc.BondSession, at time.Time) (marketcal.Session, bool) {
	if sess == nil || (sess.Source != rpc.BondSessionSourceLiquidHours && sess.Source != rpc.BondSessionSourceTradingHours) || len(sess.Windows) == 0 || at.IsZero() {
		return marketcal.Session{}, false
	}
	windows := slices.Clone(sess.Windows)
	slices.SortFunc(windows, func(a, b rpc.BondSessionWindow) int { return a.Open.Compare(b.Open) })
	out := marketcal.Session{Market: SessionMarket, Label: nonEmptyString(sess.Label, "Bond line"), Timezone: sess.TimeZone, Source: sess.Source}
	for _, w := range windows {
		if !at.Before(w.Open) && at.Before(w.Close) {
			out.State, out.IsOpen, out.Open, out.Close = marketcal.StateRegular, true, w.Open, w.Close
			out.Windows = []marketcal.Window{{Open: w.Open, Close: w.Close}}
			return out, true
		}
		if at.Before(w.Open) {
			open, closeAt := w.Open, w.Close
			out.State, out.Reason, out.NextOpen, out.NextClose = marketcal.StateClosed, "outside the bill's session", &open, &closeAt
			return out, true
		}
	}
	return marketcal.Session{}, false
}
