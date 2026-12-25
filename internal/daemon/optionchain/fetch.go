// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Fetch returns width strikes either side of a centre (the spot by
// default, or center_strike) for one expiry, with each leg's quote, model IV,
// Greeks and open interest as far as the broker delivered them.
func (src Source) Fetch(ctx context.Context, p rpc.ChainFetchParams) (*rpc.ChainResult, error) {
	if p.Symbol == "" {
		return nil, badRequest("symbol required")
	}
	if p.Width < 0 || p.Width > maxWidth {
		return nil, badRequest(fmt.Sprintf("width must be 0 to %d strikes each side of the centre: every option leg holds a market-data line while it is read", maxWidth))
	}
	if p.CenterStrike < 0 || math.IsNaN(p.CenterStrike) || math.IsInf(p.CenterStrike, 0) {
		return nil, badRequest("center_strike must be a positive strike price; omit it to centre on the spot")
	}
	if p.Side == "" {
		p.Side = "both"
	}
	if !validSide(p.Side) {
		return nil, badRequest("side must be calls, puts, or both")
	}
	c := src.Connector()
	if c == nil {
		return nil, src.Unavailable()
	}
	expiryYMD, err := normalizeExpiry(p.Expiry)
	if err != nil {
		return nil, err
	}
	if liveLines.poolAtReserve(c.MarketDataLoad) {
		return nil, linesBusyError{}
	}
	dte := daysUntil(expiryYMD)

	// Per-stage budget visibility (same rationale as Expiries).
	// "snapshot=4s, legs=21s" tells investigators where the 50 s budget
	// went without re-running with debug logging.
	start := time.Now()
	sym := strings.ToUpper(p.Symbol)
	var snapshotMs, surfaceMs, prewarmMs, legsMs int64
	var legCount int
	defer func() {
		src.Infof("chain.fetch %s %s done in %dms (snapshot=%dms, strikes=%dms, contracts=%dms, legs=%d in %dms)",
			sym, expiryYMD, time.Since(start).Milliseconds(), snapshotMs, surfaceMs, prewarmMs, legCount, legsMs)
	}()

	tSnapshot := time.Now()
	spot := src.Spot(ctx, c, sym, 5*time.Second)
	snapshotMs = time.Since(tSnapshot).Milliseconds()
	if spot.Price <= 0 {
		if src.Connector() == nil {
			return nil, src.Unavailable()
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
	surface, err := selectSurface(c, sym, expiryYMD, requestedClass, spot.Price, centre, p.Width, time.Now())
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
		res.Strikes = genericRows(atm, step, centre, p.Width)
	}

	// The broker lists strikes per trading class, not per expiry, so a
	// window can name strikes this expiry does not list. A complete bulk
	// lookup of the expiry says which are listed; the window is then taken
	// from those.
	tPrewarm := time.Now()
	if prewarm(ctx, c, sym, surface.tradingClass, expiryYMD, res.Strikes, wantCalls, wantPuts) && len(surface.listed) > 0 {
		if listed := listedStrikes(c, sym, surface.tradingClass, expiryYMD, surface.listed, wantCalls, wantPuts); len(listed) > 0 {
			res.Strikes = rowsAround(listed, spot.Price, centre, p.Width)
		}
	}
	prewarmMs = time.Since(tPrewarm).Milliseconds()

	tLegs := time.Now()
	legCount, busy := readLegs(ctx, c, liveLines, c.MarketDataLoad, res.Strikes, sym, surface.tradingClass, expiryYMD, wantCalls, wantPuts, legWindow, linesDeadline(ctx, legWindow))
	legsMs = time.Since(tLegs).Milliseconds()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res.TradableSummary, res.LiquiditySummary = summaries(res, wantCalls, wantPuts)
	res.WarningDetails = append(surface.warnings, warnings(res, wantCalls, wantPuts)...)
	if busy > 0 {
		res.WarningDetails = append(res.WarningDetails, linesBusyWarning(sym, busy, "option legs"))
	}
	return res, nil
}

func validSide(side string) bool {
	switch strings.ToLower(strings.TrimSpace(side)) {
	case "calls", "puts", "both":
		return true
	default:
		return false
	}
}

func normalizeExpiry(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch len(s) {
	case 8: // YYYYMMDD
		return s, nil
	case 10: // YYYY-MM-DD
		return s[:4] + s[5:7] + s[8:], nil
	default:
		return "", fmt.Errorf("expiry must be YYYY-MM-DD or YYYYMMDD")
	}
}

func daysUntil(expiryYMD string) int {
	return daysUntilFrom(expiryYMD, time.Now())
}

func daysUntilFrom(expiryYMD string, now time.Time) int {
	ny := marketcal.NewYork()
	t, err := time.ParseInLocation("20060102", expiryYMD, ny)
	if err != nil {
		return 0
	}
	y, m, d := now.In(ny).Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	expiry := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return int(expiry.Sub(today).Hours() / 24)
}
