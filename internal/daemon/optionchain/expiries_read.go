// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// expiryIVCap is how many expiries get IV by default — the front
// weeklies, the next few monthlies, plus the next quarterly. Anything
// further out is rarely on the decision path and would burn slot budget
// on every chain refresh. Callers can override via params.AllExpiries.
const expiryIVCap = 12

// expiryIVWindow is how long one expiry's ATM line waits for its model
// tick.
const expiryIVWindow = 2 * time.Second

// Expiries returns the sorted, deduped option expiries for the
// underlying. WithIV (default-on in the MCP chain tool) fetches per-expiry
// ATM implied volatility on lines from the shared live-chain line gate, with
// daemon-side caching so the second invocation within the TTL is instant.
// AllExpiries lifts the default 12-expiry cap. On any per-strike error the
// row keeps IV=nil with IVStatus="timeout"|"unavailable"|"line_busy" — never
// fail the whole call.
func (src Source) Expiries(ctx context.Context, p rpc.ChainExpiriesParams) (*rpc.ChainExpiriesResult, error) {
	sym := normSymbol(p.Symbol)
	if sym == "" {
		return nil, badRequest("symbol required")
	}
	if p.MinDTE < 0 || p.MaxDTE < 0 || p.TargetDTE < 0 {
		return nil, badRequest("min_dte, max_dte, and target_dte must be >= 0")
	}
	if p.MinDTE > 0 && p.MaxDTE > 0 && p.MinDTE > p.MaxDTE {
		return nil, badRequest("min_dte must be <= max_dte")
	}
	c := src.Connector()
	if c == nil {
		return nil, src.Unavailable()
	}

	// Per-stage budget visibility. Captured at INFO so an off-hours
	// timeout shows immediately where the 50 s budget went — "spent 8 s
	// in expiries+strikes, 0 ms in IV fan-out" tells investigators the
	// SECDEF farm is sick, not the IV path.
	start := src.Clock()
	var spotMs, expiriesMs, fanoutMs int64
	defer func() {
		src.Infof("chain.expiries %s done in %dms (expiries+strikes=%dms, spot=%dms, iv-fanout=%dms)",
			sym, src.Clock().Sub(start).Milliseconds(), expiriesMs, spotMs, fanoutMs)
	}()

	tExpiries := src.Clock()
	expiries, strikesByExpiry, err := listedByExpiry(c, sym, 12*time.Second)
	expiriesMs = src.Clock().Sub(tExpiries).Milliseconds()
	if err != nil {
		return nil, expiriesError(sym, err)
	}
	today := localDay(src.Clock())
	expiries = expiriesByDTE(expiries, today, p.MinDTE, p.MaxDTE, p.TargetDTE)

	res := &rpc.ChainExpiriesResult{
		Symbol:   sym,
		AsOf:     src.Clock(),
		Expiries: make([]rpc.ChainExpiry, 0, len(expiries)),
	}

	if !p.WithIV {
		for _, e := range expiries {
			res.Expiries = append(res.Expiries, rpc.ChainExpiry{Date: e, DTE: daysTo(today, e)})
		}
		return res, nil
	}

	// Cap the expiry list before IV fetch so the slow path stays bounded.
	// expiries is already sorted ascending by listedByExpiry, so
	// slicing from the front picks the nearest expiries which is what
	// users actually evaluate.
	work := expiries
	if !p.AllExpiries && len(work) > expiryIVCap {
		work = work[:expiryIVCap]
	}
	if p.RequireLiveIV && !marketcal.USOptionsOpen(src.Clock()) {
		for _, e := range expiries {
			res.Expiries = append(res.Expiries, rpc.ChainExpiry{
				Date:      e,
				DTE:       daysTo(today, e),
				IVStatus:  "unavailable",
				IVSource:  "unavailable",
				IVQuality: "unavailable",
			})
		}
		res.WarningDetails = append(res.WarningDetails, rpc.DataWarning{
			Code:     "live_option_iv_unavailable",
			Scope:    sym,
			Severity: "data_quality",
			Message:  "Live option IV is unavailable because the regular U.S. option-data surface is outside RTH.",
			Impact:   "Products such as SPX may have extended sessions, but expiry IV and 1-sigma moves need a broad live quote/model surface.",
			Action:   "Retry during 09:30-16:00 ET for the most complete quote/OI/IV surface, or omit require_live_iv for an off-hours/test run.",
		})
		return res, nil
	}

	// Spot is required to pick the ATM strike. A single brief subscribe
	// shared across all expiries — pre-fix this ran once before the loop
	// already; only the loop changed shape (parallel + cached).
	tSpot := src.Clock()
	spot := src.Spot(ctx, c, sym, 5*time.Second)
	spotMs = src.Clock().Sub(tSpot).Milliseconds()
	if spot.Price > 0 {
		res.Spot = spot.Price
		res.SpotSource = spot.Source
		res.SpotAsOf = spot.AsOf
	}

	now := src.Clock()
	rows := make([]rpc.ChainExpiry, len(work))
	type job struct {
		idx       int
		expiry    string
		expiryYMD string
		atm       float64
	}
	var jobs []job
	for i, e := range work {
		row := rpc.ChainExpiry{Date: e, DTE: daysTo(today, e)}
		// Cache lookup first — a hit avoids the round-trip entirely.
		if cached, ok := src.IVs.Get(sym, e, now); ok {
			if cached.IV > 0 {
				v := cached.IV
				row.IV = &v
			}
			row.IVStatus = cached.Status
			row.IVSource = "cached"
			if cached.Status == "ok" {
				row.IVQuality = "cached"
			} else {
				row.IVQuality = "unavailable"
			}
			row.IVAsOf = cached.AsOf
			rows[i] = row
			continue
		}
		strikes := strikesByExpiry[e]
		if spot.Price <= 0 || len(strikes) == 0 {
			row.IVStatus = "unavailable"
			row.IVSource = "unavailable"
			row.IVQuality = "unavailable"
			row.IVAsOf = now
			rows[i] = row
			// Negative-cache so we don't re-poll every refresh.
			src.IVs.Put(sym, e, quotes.ExpiryIV{Status: "unavailable", Source: "unavailable", Quality: "unavailable", AsOf: now}, now)
			continue
		}
		atm := closestStrike(strikes, spot.Price)
		expiryYMD := strings.ReplaceAll(e, "-", "")
		rows[i] = row // populate placeholder; worker will overwrite IV/IVStatus
		jobs = append(jobs, job{idx: i, expiry: e, expiryYMD: expiryYMD, atm: atm})
	}

	// Workers write index-disjoint rows[j.idx], so no per-write mutex is
	// needed — wg.Wait inside runOnLines provides happens-before to the
	// caller. The expiryIVs cache is responsible for its own locking. Lines
	// come from the gate every live chain read shares (see maxLines).
	tFanout := src.Clock()
	var busyLegs int
	var busyMu sync.Mutex
	linesUntil := linesDeadline(ctx, expiryIVWindow)
	if liveLines.poolAtReserve(c.MarketDataLoad) {
		linesUntil = time.Time{} // ask once; do not wait out a saturated pool
	}
	runOnLines(ctx, liveLines, c.MarketDataLoad, linesUntil, jobs, func(j job, ticket *lineTicket) {
		obs := readExpiryIV(ctx, c, ticket, sym, j.expiryYMD, j.atm, expiryIVWindow)
		entry := quotes.ExpiryIV{Status: obs.Status, Source: obs.Source, Quality: obs.Quality, AsOf: obs.AsOf}
		if obs.IV != nil {
			entry.IV = *obs.IV
		}
		src.IVs.Put(sym, j.expiry, entry, src.Clock())
		if obs.IV != nil {
			rows[j.idx].IV = obs.IV
		}
		rows[j.idx].IVStatus = obs.Status
		rows[j.idx].IVSource = obs.Source
		rows[j.idx].IVQuality = obs.Quality
		rows[j.idx].IVAsOf = obs.AsOf
	}, func(j job) {
		// Not cached: a line that was busy says nothing about the expiry.
		obs := unavailableIV(statusLineBusy)
		rows[j.idx].IVStatus = obs.Status
		rows[j.idx].IVSource = obs.Source
		rows[j.idx].IVQuality = obs.Quality
		rows[j.idx].IVAsOf = obs.AsOf
		busyMu.Lock()
		busyLegs++
		busyMu.Unlock()
	})
	fanoutMs = src.Clock().Sub(tFanout).Milliseconds()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Decorate each row with the 1-σ implied move now that IV is settled.
	// Pure derivation from spot + IV + DTE — no extra round trips. Skips
	// rows missing any of the three so the field stays nil rather than
	// silently absorbing a zero.
	for i := range rows {
		if mv, mvPct, ok := impliedMove(spot.Price, rows[i].IV, rows[i].DTE); ok {
			rows[i].ImpliedMove = &mv
			rows[i].ImpliedMovePct = &mvPct
		}
	}
	res.WarningDetails = append(res.WarningDetails, spotWarning(sym, spot)...)
	res.WarningDetails = append(res.WarningDetails, flagRepeatedIV(sym, rows)...)
	res.WarningDetails = append(res.WarningDetails, expiryIVWarnings(sym, rows, p.RequireLiveIV)...)
	if busyLegs > 0 {
		res.WarningDetails = append(res.WarningDetails, linesBusyWarning(sym, busyLegs, "expiries"))
	}

	// The working set carries IV; later expiries are listed without it
	// (iv_status not_requested) unless the caller asked for all of them.
	res.Expiries = append(res.Expiries, rows...)
	for _, e := range expiries[len(work):] {
		res.Expiries = append(res.Expiries, rpc.ChainExpiry{Date: e, DTE: daysTo(today, e), IVStatus: "not_requested"})
	}
	return res, nil
}

// listedByExpiry is what the broker lists for a symbol in one round trip: the
// expiries in order and each one's strikes.
func listedByExpiry(connector *ibkrlib.Connector, symbol string, timeout time.Duration) ([]string, map[string][]float64, error) {
	strikes, err := connector.FetchOptionExpiryStrikes(symbol, timeout)
	if err != nil {
		return nil, nil, err
	}
	expiries := make([]string, 0, len(strikes))
	for k := range strikes {
		expiries = append(expiries, k)
	}
	slices.Sort(expiries)
	return expiries, strikes, nil
}
