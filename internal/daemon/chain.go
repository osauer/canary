// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/chainrec"
	"github.com/osauer/canary/v5/internal/daemon/briefquote"
	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/daemon/quotecache"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// defaultExpiryIVCap is how many expiries get IV by default — the front
// weeklies, the next few monthlies, plus the next quarterly. Anything
// further out is rarely on the decision path and would burn slot budget
// on every chain refresh. Callers can override via params.AllExpiries.
const defaultExpiryIVCap = 12

// chainExpiryIVWindow is how long one expiry's ATM line waits for its model
// tick.
const chainExpiryIVWindow = 2 * time.Second

// handleChainExpiries returns the sorted, deduped option expiries for the
// underlying. WithIV (default-on in the MCP chain tool) fetches per-expiry
// ATM implied volatility on lines from the shared live-chain line gate, with
// daemon-side caching so the second invocation within the TTL is instant.
// AllExpiries lifts the default 12-expiry cap. On any per-strike error the
// row keeps IV=nil with IVStatus="timeout"|"unavailable"|"line_busy" — never
// fail the whole call.
func (s *Server) handleChainExpiries(ctx context.Context, req *rpc.Request) (*rpc.ChainExpiriesResult, error) {
	var p rpc.ChainExpiriesParams
	if err := decodeFor(api.ChainExpiries, req.Params, &p); err != nil {
		return nil, err
	}
	sym := normSym(p.Symbol)
	if sym == "" {
		return nil, errBadRequest("symbol required")
	}
	if p.MinDTE < 0 || p.MaxDTE < 0 || p.TargetDTE < 0 {
		return nil, errBadRequest("min_dte, max_dte, and target_dte must be >= 0")
	}
	if p.MinDTE > 0 && p.MaxDTE > 0 && p.MinDTE > p.MaxDTE {
		return nil, errBadRequest("min_dte must be <= max_dte")
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}

	// Per-stage budget visibility. Captured at INFO so an off-hours
	// timeout shows immediately where the 50 s budget went — "spent 8 s
	// in expiries+strikes, 0 ms in IV fan-out" tells investigators the
	// SECDEF farm is sick, not the IV path.
	start := time.Now()
	var spotMs, expiriesMs, fanoutMs int64
	defer func() {
		s.logger.Infof("chain.expiries %s done in %dms (expiries+strikes=%dms, spot=%dms, iv-fanout=%dms)",
			sym, time.Since(start).Milliseconds(), expiriesMs, spotMs, fanoutMs)
	}()

	tExpiries := time.Now()
	expiries, strikesByExpiry, err := fetchExpiriesAndStrikes(c, sym, 12*time.Second)
	expiriesMs = time.Since(tExpiries).Milliseconds()
	if err != nil {
		return nil, optionchain.ExpiriesError(sym, err)
	}
	today := optionchain.Today()
	expiries = optionchain.ExpiriesByDTE(expiries, today, p.MinDTE, p.MaxDTE, p.TargetDTE)

	res := &rpc.ChainExpiriesResult{
		Symbol:   sym,
		AsOf:     time.Now(),
		Expiries: make([]rpc.ChainExpiry, 0, len(expiries)),
	}

	if !p.WithIV {
		for _, e := range expiries {
			res.Expiries = append(res.Expiries, rpc.ChainExpiry{Date: e, DTE: optionchain.DaysTo(today, e)})
		}
		return res, nil
	}

	// Cap the expiry list before IV fetch so the slow path stays bounded.
	// expiries is already sorted ascending by fetchExpiriesAndStrikes, so
	// slicing from the front picks the nearest expiries which is what
	// users actually evaluate.
	work := expiries
	if !p.AllExpiries && len(work) > defaultExpiryIVCap {
		work = work[:defaultExpiryIVCap]
	}
	if p.RequireLiveIV && !marketcal.USOptionsOpen(time.Now()) {
		for _, e := range expiries {
			res.Expiries = append(res.Expiries, rpc.ChainExpiry{
				Date:      e,
				DTE:       optionchain.DaysTo(today, e),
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
	tSpot := time.Now()
	spot := s.chainSpotForATM(ctx, c, sym, 5*time.Second)
	spotMs = time.Since(tSpot).Milliseconds()
	if spot.Price > 0 {
		res.Spot = spot.Price
		res.SpotSource = spot.Source
		res.SpotAsOf = spot.AsOf
	}

	now := time.Now()
	rows := make([]rpc.ChainExpiry, len(work))
	type job struct {
		idx       int
		expiry    string
		expiryYMD string
		atm       float64
	}
	var jobs []job
	for i, e := range work {
		row := rpc.ChainExpiry{Date: e, DTE: optionchain.DaysTo(today, e)}
		// Cache lookup first — a hit avoids the round-trip entirely.
		if cached, ok := s.marketCaches.expiryIVs.Get(sym, e, now); ok {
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
			s.marketCaches.expiryIVs.Put(sym, e, quotecache.ExpiryIV{Status: "unavailable", Source: "unavailable", Quality: "unavailable", AsOf: now}, now)
			continue
		}
		atm := optionchain.ClosestStrike(strikes, spot.Price)
		expiryYMD := strings.ReplaceAll(e, "-", "")
		rows[i] = row // populate placeholder; worker will overwrite IV/IVStatus
		jobs = append(jobs, job{idx: i, expiry: e, expiryYMD: expiryYMD, atm: atm})
	}

	// Workers write index-disjoint rows[j.idx], so no per-write mutex is
	// needed — wg.Wait inside optionchain.RunOnLines provides happens-before to the
	// caller. The expiryIVs cache is responsible for its own locking. Lines
	// come from the gate every live chain read shares (see optionchain.MaxLines).
	tFanout := time.Now()
	var busyLegs int
	var busyMu sync.Mutex
	linesUntil := optionchain.LinesDeadline(ctx, chainExpiryIVWindow)
	if liveChainLines.PoolAtReserve(c.MarketDataLoad) {
		linesUntil = time.Now() // ask once; do not wait out a saturated pool
	}
	optionchain.RunOnLines(ctx, liveChainLines, c.MarketDataLoad, linesUntil, jobs, func(j job, ticket *optionchain.LineTicket) {
		obs := optionchain.ReadExpiryIV(ctx, c, ticket, sym, j.expiryYMD, j.atm, chainExpiryIVWindow)
		entry := quotecache.ExpiryIV{Status: obs.Status, Source: obs.Source, Quality: obs.Quality, AsOf: obs.AsOf}
		if obs.IV != nil {
			entry.IV = *obs.IV
		}
		s.marketCaches.expiryIVs.Put(sym, j.expiry, entry, time.Now())
		if obs.IV != nil {
			rows[j.idx].IV = obs.IV
		}
		rows[j.idx].IVStatus = obs.Status
		rows[j.idx].IVSource = obs.Source
		rows[j.idx].IVQuality = obs.Quality
		rows[j.idx].IVAsOf = obs.AsOf
	}, func(j job) {
		// Not cached: a line that was busy says nothing about the expiry.
		obs := optionchain.UnavailableIV(optionchain.StatusLineBusy)
		rows[j.idx].IVStatus = obs.Status
		rows[j.idx].IVSource = obs.Source
		rows[j.idx].IVQuality = obs.Quality
		rows[j.idx].IVAsOf = obs.AsOf
		busyMu.Lock()
		busyLegs++
		busyMu.Unlock()
	})
	fanoutMs = time.Since(tFanout).Milliseconds()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Decorate each row with the 1-σ implied move now that IV is settled.
	// Pure derivation from spot + IV + DTE — no extra round trips. Skips
	// rows missing any of the three so the field stays nil rather than
	// silently absorbing a zero.
	for i := range rows {
		if mv, mvPct, ok := optionchain.ImpliedMove(spot.Price, rows[i].IV, rows[i].DTE); ok {
			rows[i].ImpliedMove = &mv
			rows[i].ImpliedMovePct = &mvPct
		}
	}
	res.WarningDetails = append(res.WarningDetails, optionchain.SpotWarning(sym, spot)...)
	res.WarningDetails = append(res.WarningDetails, optionchain.FlagRepeatedIV(sym, rows)...)
	res.WarningDetails = append(res.WarningDetails, optionchain.ExpiryIVWarnings(sym, rows, p.RequireLiveIV)...)
	if busyLegs > 0 {
		res.WarningDetails = append(res.WarningDetails, optionchain.LinesBusyWarning(sym, busyLegs, "expiries"))
	}

	// The working set carries IV; later expiries are listed without it
	// (iv_status not_requested) unless the caller asked for all of them.
	res.Expiries = append(res.Expiries, rows...)
	for _, e := range expiries[len(work):] {
		res.Expiries = append(res.Expiries, rpc.ChainExpiry{Date: e, DTE: optionchain.DaysTo(today, e), IVStatus: "not_requested"})
	}
	return res, nil
}

// fetchExpiriesAndStrikes is a small seam for tests — the connector's
// FetchOptionExpiries and FetchOptionExpiryStrikes share an internal fetcher,
// but the daemon needs both halves and the connector public surface returns
// them via separate calls. We do one round trip via the strikes path (which
// is a superset) and derive the sorted-expiry list from the map keys.
var fetchExpiriesAndStrikes = func(connector chainExpiriesConnector, symbol string, timeout time.Duration) ([]string, map[string][]float64, error) {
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

// chainExpiriesConnector is the narrow connector surface handleChainExpiries
// uses. Defined here (not in pkg/ibkr) so tests can stub the daemon side
// without lifting the dependency back into the library.
type chainExpiriesConnector interface {
	FetchOptionExpiryStrikes(symbol string, timeout time.Duration) (map[string][]float64, error)
}

// liveChainLines is the one line gate every live chain read shares.
var liveChainLines = &optionchain.LineGate{Max: optionchain.MaxLines, Reserve: chainrec.LineReserve}

// handleChainFetch returns width strikes either side of a centre (the spot by
// default, or center_strike) for one expiry, with each leg's quote, model IV,
// Greeks and open interest as far as the broker delivered them.
func (s *Server) handleChainFetch(ctx context.Context, req *rpc.Request) (*rpc.ChainResult, error) {
	var p rpc.ChainFetchParams
	if err := decodeFor(api.ChainFetch, req.Params, &p); err != nil {
		return nil, err
	}
	if p.Symbol == "" {
		return nil, errBadRequest("symbol required")
	}
	if p.Width < 0 || p.Width > optionchain.MaxWidth {
		return nil, errBadRequest(fmt.Sprintf("width must be 0 to %d strikes each side of the centre: every option leg holds a market-data line while it is read", optionchain.MaxWidth))
	}
	if p.CenterStrike < 0 || math.IsNaN(p.CenterStrike) || math.IsInf(p.CenterStrike, 0) {
		return nil, errBadRequest("center_strike must be a positive strike price; omit it to centre on the spot")
	}
	if p.Side == "" {
		p.Side = "both"
	}
	if !validChainSide(p.Side) {
		return nil, errBadRequest("side must be calls, puts, or both")
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	expiryYMD, err := normalizeExpiry(p.Expiry)
	if err != nil {
		return nil, err
	}
	if liveChainLines.PoolAtReserve(c.MarketDataLoad) {
		return nil, optionchain.LinesBusyError{}
	}
	dte := daysUntil(expiryYMD)

	// Per-stage budget visibility (same rationale as handleChainExpiries).
	// "snapshot=4s, legs=21s" tells investigators where the 50 s budget
	// went without re-running with debug logging.
	start := time.Now()
	sym := strings.ToUpper(p.Symbol)
	var snapshotMs, surfaceMs, prewarmMs, legsMs int64
	var legCount int
	defer func() {
		s.logger.Infof("chain.fetch %s %s done in %dms (snapshot=%dms, strikes=%dms, contracts=%dms, legs=%d in %dms)",
			sym, expiryYMD, time.Since(start).Milliseconds(), snapshotMs, surfaceMs, prewarmMs, legCount, legsMs)
	}()

	tSnapshot := time.Now()
	spot := s.chainSpotForATM(ctx, c, sym, 5*time.Second)
	snapshotMs = time.Since(tSnapshot).Milliseconds()
	if spot.Price <= 0 {
		if s.gatewayConnector() == nil {
			return nil, s.gatewayUnavailableError()
		}
		return nil, fmt.Errorf("no spot price available for %s (market closed or symbol inactive)", p.Symbol)
	}
	centre := spot.Price
	if p.CenterStrike > 0 {
		centre = p.CenterStrike
	}
	step := strikeStep(spot.Price)
	atm := math.Round(spot.Price/step) * step
	requestedClass := strings.ToUpper(strings.TrimSpace(p.TradingClass))
	tSurface := time.Now()
	surface, err := selectChainFetchSurface(c, sym, expiryYMD, requestedClass, spot.Price, centre, p.Width, time.Now())
	surfaceMs = time.Since(tSurface).Milliseconds()
	if err != nil {
		return nil, err
	}

	res := &rpc.ChainResult{
		Symbol:       sym,
		TradingClass: surface.tradingClass,
		Spot:         spot.Price,
		SpotSource:   spot.Source,
		SpotAsOf:     spot.AsOf,
		Expiry:       gammastore.DisplayExpiry(expiryYMD),
		DTE:          dte,
		DataType:     spot.DataType,
		FeedType:     spot.FeedType,
		SessionState: rpc.ClassifySession(time.Now()).String(),
		AsOf:         time.Now(),
	}
	if !rpc.IsOptionRTH(res.AsOf) {
		if res.DataType != "" {
			res.FeedType = res.DataType
		}
		res.DataType = rpc.MarketDataClosed
	}

	wantCalls := p.Side == "calls" || p.Side == "both"
	wantPuts := p.Side == "puts" || p.Side == "both"

	res.Strikes = surface.strikes
	if len(res.Strikes) == 0 {
		res.Strikes = optionchain.GenericRows(atm, step, centre, p.Width)
	}

	// The broker lists strikes per trading class, not per expiry, so a
	// window can name strikes this expiry does not list. A complete bulk
	// lookup of the expiry says which are listed; the window is then taken
	// from those.
	tPrewarm := time.Now()
	if optionchain.Prewarm(ctx, c, sym, surface.tradingClass, expiryYMD, res.Strikes, wantCalls, wantPuts) && len(surface.listed) > 0 {
		if listed := optionchain.ListedStrikes(c, sym, surface.tradingClass, expiryYMD, surface.listed, wantCalls, wantPuts); len(listed) > 0 {
			res.Strikes = optionchain.RowsAround(listed, spot.Price, centre, p.Width)
		}
	}
	prewarmMs = time.Since(tPrewarm).Milliseconds()

	tLegs := time.Now()
	legCount, busy := optionchain.ReadLegs(ctx, c, liveChainLines, c.MarketDataLoad, res.Strikes, sym, surface.tradingClass, expiryYMD, wantCalls, wantPuts, optionchain.LegWindow, optionchain.LinesDeadline(ctx, optionchain.LegWindow))
	legsMs = time.Since(tLegs).Milliseconds()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res.TradableSummary, res.LiquiditySummary = optionchain.Summaries(res, wantCalls, wantPuts)
	res.WarningDetails = append(surface.warnings, optionchain.Warnings(res, wantCalls, wantPuts)...)
	if busy > 0 {
		res.WarningDetails = append(res.WarningDetails, optionchain.LinesBusyWarning(sym, busy, "option legs"))
	}
	return res, nil
}

func (s *Server) chainSpotForATM(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration) optionchain.Spot {
	sym := normSym(symbol)
	if sym == "" {
		return optionchain.Spot{}
	}
	if spot := s.chainSnapshotSpot(ctx, c, sym, timeout); spot.Price > 0 {
		return spot
	}
	if spot := s.chainQuoteSpotFallback(ctx, sym, timeout); spot.Price > 0 {
		return spot
	}
	if px, feedType := optionchain.HistoricalSpot(ctx, c, sym, timeout); px > 0 {
		return optionchain.Spot{
			Price:    px,
			DataType: rpc.MarketDataPrevClose,
			FeedType: feedType,
			Source:   "historical_close",
			AsOf:     time.Now(),
		}
	}
	return optionchain.Spot{}
}

func (s *Server) chainSnapshotSpot(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration) optionchain.Spot {
	if s == nil || s.marketCaches.subs == nil {
		var warnf func(string, ...any)
		if s != nil {
			warnf = s.warnf
		}
		return optionchain.SpotFromTicks(briefquote.Read(ctx, c, symbol, timeout, warnf), time.Now())
	}
	release, err := s.marketCaches.subs.Hold(ctx, symbol)
	if err != nil {
		return optionchain.Spot{}
	}
	defer release()
	return optionchain.SpotFromTicks(briefquote.ReadHeld(ctx, c, symbol, timeout), time.Now())
}

func (s *Server) chainQuoteSpotFallback(ctx context.Context, symbol string, timeout time.Duration) optionchain.Spot {
	timeoutMs := int(timeout / time.Millisecond)
	if timeoutMs <= 0 {
		timeoutMs = int((5 * time.Second) / time.Millisecond)
	}
	params, err := json.Marshal(rpc.QuoteSnapshotParams{
		Contract:  rpc.ContractParams{Symbol: symbol},
		TimeoutMs: timeoutMs,
	})
	if err != nil {
		return optionchain.Spot{}
	}
	q, err := s.handleQuoteSnapshot(ctx, &rpc.Request{ID: "chain-spot-fallback", Method: rpc.MethodQuoteSnapshot, Params: params})
	if err != nil {
		return optionchain.Spot{}
	}
	return optionchain.SpotFromQuote(q)
}

type chainFetchSurface struct {
	tradingClass string
	strikes      []rpc.ChainStrike
	// listed is every strike the broker lists for the class (across its
	// expiries); nil for the generic grid.
	listed   []float64
	warnings []rpc.DataWarning
}

// selectChainFetchSurface picks the trading class and the listed strikes,
// width either side of the one nearest centre; is_atm stays on the strike
// nearest spot.
func selectChainFetchSurface(c *ibkrlib.Connector, symbol, expiryYMD, requestedClass string, spot, centre float64, width int, now time.Time) (chainFetchSurface, error) {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	class := strings.ToUpper(strings.TrimSpace(requestedClass))
	if class == "" {
		class = sym
	}

	if sym != "SPX" {
		classed, err := c.FetchOptionExpiryStrikesClassed(sym, 10*time.Second)
		if err != nil {
			step := strikeStep(spot)
			atm := math.Round(spot/step) * step
			return chainFetchSurface{
				tradingClass: class,
				strikes:      optionchain.GenericRows(atm, step, centre, width),
				warnings: []rpc.DataWarning{{
					Code:     "classed_chain_unavailable",
					Scope:    sym,
					Severity: "data_quality",
					Message:  "Option-chain strike enumeration was unavailable; falling back to a generic strike grid.",
					Impact:   "The displayed strikes may skip actively listed contracts near the money.",
					Action:   "Retry after the security-definition farm recovers; compare the strike grid against TWS.",
				}},
			}, nil
		}
		expiryDate := gammastore.DisplayExpiry(expiryYMD)
		entries := gammastore.NormalisedClassStrikes(classed[expiryDate], sym)
		if len(entries) == 0 {
			return chainFetchSurface{}, errBadRequest(fmt.Sprintf("expiry %s is not listed for %s", expiryDate, sym))
		}
		entry, auto, err := selectDefaultChainEntry(sym, entries, class, requestedClass != "", expiryDate)
		if err != nil {
			return chainFetchSurface{}, err
		}
		out := chainFetchSurface{
			tradingClass: entry.TradingClass,
			strikes:      optionchain.RowsAround(entry.Strikes, spot, centre, width),
			listed:       entry.Strikes,
		}
		if auto {
			out.warnings = append(out.warnings, rpc.DataWarning{
				Code:     "trading_class_auto",
				Scope:    sym,
				Severity: "info",
				Message:  fmt.Sprintf("%s expiry %s lists multiple trading classes; selected %s automatically.", sym, expiryDate, entry.TradingClass),
				Impact:   "Trading classes can have different listed strikes or session behavior on the same date.",
				Action:   "Pass trading_class when you need a specific class.",
			})
		}
		return out, nil
	}

	expiryDate := gammastore.DisplayExpiry(expiryYMD)
	classed, err := c.FetchOptionExpiryStrikesClassed(sym, 10*time.Second)
	if err != nil {
		step := strikeStep(spot)
		atm := math.Round(spot/step) * step
		return chainFetchSurface{
			tradingClass: class,
			strikes:      optionchain.GenericRows(atm, step, centre, width),
			warnings: []rpc.DataWarning{{
				Code:     "spx_classed_chain_unavailable",
				Scope:    sym,
				Severity: "data_quality",
				Message:  "SPX classed option-chain enumeration was unavailable; falling back to the generic strike grid.",
				Impact:   "SPX/SPXW contract selection may be wrong for daily, weekly, or same-date classed expiries.",
				Action:   "Retry after the security-definition farm recovers; compare the selected trading_class against TWS.",
			}},
		}, nil
	}

	entries := gammastore.NormalisedClassStrikes(classed[expiryDate], sym)
	if len(entries) == 0 {
		return chainFetchSurface{}, errBadRequest(fmt.Sprintf("expiry %s is not listed for %s", expiryDate, sym))
	}
	entry, auto, err := selectSPXChainEntry(entries, class, requestedClass != "", expiryDate, now)
	if err != nil {
		return chainFetchSurface{}, err
	}
	out := chainFetchSurface{
		tradingClass: entry.TradingClass,
		strikes:      optionchain.RowsAround(entry.Strikes, spot, centre, width),
		listed:       entry.Strikes,
	}
	if auto {
		out.warnings = append(out.warnings, rpc.DataWarning{
			Code:     "spx_trading_class_auto",
			Scope:    sym,
			Severity: "info",
			Message:  fmt.Sprintf("SPX expiry %s lists multiple trading classes; selected %s automatically.", expiryDate, entry.TradingClass),
			Impact:   "SPX and SPXW can have different settlement conventions and ConIDs on the same date.",
			Action:   "Pass trading_class when you need a specific SPX class.",
		})
	}
	return out, nil
}

func selectDefaultChainEntry(symbol string, entries []ibkrlib.ExpiryClassedStrikes, class string, explicit bool, expiryDate string) (ibkrlib.ExpiryClassedStrikes, bool, error) {
	if explicit {
		for _, entry := range entries {
			if entry.TradingClass == class {
				return entry, false, nil
			}
		}
		return ibkrlib.ExpiryClassedStrikes{}, false, errBadRequest(fmt.Sprintf("trading_class %s is not listed for %s expiry %s; available classes: %s", class, symbol, expiryDate, strings.Join(optionchain.ClassNames(entries), ", ")))
	}
	entry, auto := gammastore.DefaultClassStrikes(entries, class, symbol)
	return entry, auto, nil
}

func selectSPXChainEntry(entries []ibkrlib.ExpiryClassedStrikes, class string, explicit bool, expiryDate string, now time.Time) (ibkrlib.ExpiryClassedStrikes, bool, error) {
	if explicit {
		for _, entry := range entries {
			if entry.TradingClass == class {
				return entry, false, nil
			}
		}
		return ibkrlib.ExpiryClassedStrikes{}, false, errBadRequest(fmt.Sprintf("trading_class %s is not listed for SPX expiry %s; available classes: %s", class, expiryDate, strings.Join(optionchain.ClassNames(entries), ", ")))
	}
	if len(entries) == 1 {
		return entries[0], false, nil
	}

	loc := marketcal.NewYork()
	if day, parseErr := time.ParseInLocation("2006-01-02", expiryDate, loc); parseErr == nil && now.In(loc).Format("2006-01-02") == expiryDate {
		spxCutoff := gammastore.ClassSettlementInstant("SPX", day.Year(), day.Month(), day.Day(), loc).Add(gammastore.ClassSettlementBuffer)
		if now.In(loc).After(spxCutoff) {
			if entry, ok := gammastore.ClassStrikes(entries, "SPXW"); ok {
				return entry, true, nil
			}
		}
	}
	if entry, ok := gammastore.ClassStrikes(entries, "SPX"); ok {
		return entry, true, nil
	}
	if entry, ok := gammastore.ClassStrikes(entries, "SPXW"); ok {
		return entry, true, nil
	}
	return entries[0], true, nil
}
