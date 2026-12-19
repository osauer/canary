// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// The schedule holds only time intervals, never positions or account identity.
// One worker compiles embedded calendars; readers do bounded comparisons only.
type gatewayScheduleView struct {
	from, until time.Time
	unknown     bool
	windows     []marketcal.Window
}

// required reports whether an outage over [from, until] touches a duty
// window. In scheduled mode the operator's declaration is the whole duty
// statement; no broker-side evidence is needed to quiet an off-duty interval.
// (Until 2026-10-04 quieting also demanded completed portfolio inventory no
// older than 24h, which a broker outage, or a restart during one, can never
// supply, so the weekends and overnight windows the mode exists for stayed
// at WARN.)
func (v *gatewayScheduleView) required(from, until time.Time) bool {
	if v == nil || v.unknown || until.Before(from) || from.Before(v.from) || !until.Before(v.until) {
		return true
	}
	for _, w := range v.windows {
		if until.Before(w.Open) {
			break
		}
		if from.Before(w.Close) {
			return true
		}
	}
	return false
}

type gatewaySchedule struct {
	view atomic.Pointer[gatewayScheduleView]
	wg   sync.WaitGroup
}

func (s *Server) gatewayLogRequired(from, until time.Time) bool {
	if s.cfg == nil || s.cfg.Daemon.LogCalendarMode != "scheduled" {
		return true
	}
	return s.gatewaySchedule.view.Load().required(from, until)
}

func compileGatewaySchedule(now time.Time, markets []marketcal.Market, before, after time.Duration, unknown bool) *gatewayScheduleView {
	v := &gatewayScheduleView{from: now.Add(-12 * time.Hour), until: now.Add(12 * time.Hour), unknown: unknown || len(markets) == 0}
	if v.unknown {
		return v
	}
	cal := marketcal.New()
	for _, market := range markets {
		res, err := cal.Query(marketcal.Query{Market: market, At: now.Add(-24 * time.Hour), Days: 4})
		if err != nil {
			v.unknown = true
			return v
		}
		for _, session := range res.Sessions {
			if session.State == marketcal.StateUnknown {
				v.unknown = true
				return v
			}
			if session.Open.IsZero() || session.Close.IsZero() {
				continue
			}
			// Keep lunch and auctions/preparation within one conservative duty span.
			v.windows = append(v.windows, marketcal.Window{Open: session.Open.Add(-before), Close: session.Close.Add(after)})
		}
	}
	slices.SortFunc(v.windows, func(a, b marketcal.Window) int { return a.Open.Compare(b.Open) })
	merged := v.windows[:0]
	for _, w := range v.windows {
		if len(merged) > 0 && !w.Open.After(merged[len(merged)-1].Close) {
			if w.Close.After(merged[len(merged)-1].Close) {
				merged[len(merged)-1].Close = w.Close
			}
		} else {
			merged = append(merged, w)
		}
	}
	v.windows = merged
	return v
}

// widenLoggingMarkets adds a recognised stock venue from live inventory to the
// declared duty baseline. Instruments the calendar cannot place — options,
// futures, SMART-only routes, outside-RTH orders — neither widen nor veto it:
// in scheduled mode the operator's declaration is the duty statement and
// inventory is evidence that can only extend it. (Until 2026-10-03 such
// inventory forced the unknown scope, so an option book kept every off-duty
// outage at WARN.)
func widenLoggingMarkets(markets []marketcal.Market, c ibkrlib.Contract) []marketcal.Market {
	if m, ok := loggingPositionMarket(c); ok && !slices.Contains(markets, m) {
		return append(markets, m)
	}
	return markets
}

// loggingPositionMarket deliberately has no currency, symbol or SMART fallback.
// Options and other products may have global sessions not modeled by cash calendars.
func loggingPositionMarket(c ibkrlib.Contract) (marketcal.Market, bool) {
	if c.SecType != "STK" {
		return "", false
	}
	venue := strings.TrimSpace(c.PrimaryExch)
	if venue == "" {
		venue = c.Exchange
	}
	return venueMarket(venue)
}

// venueMarket is the cash-equity calendar of an IBKR listing exchange; no
// fallback for SMART or an exchange the catalogue does not carry.
func venueMarket(venue string) (marketcal.Market, bool) {
	switch strings.ToUpper(strings.TrimSpace(venue)) {
	case "NYSE", "NASDAQ", "ISLAND", "ARCA", "AMEX", "BATS", "IEX", "EDGEA", "EDGX":
		return marketcal.MarketUSEquity, true
	case "IBIS", "IBIS2", "XETRA":
		return marketcal.MarketDEXetra, true
	case "LSE", "LSEETF":
		return marketcal.MarketUKLSE, true
	case "TSEJ":
		return marketcal.MarketJPTSE, true
	case "SEHK":
		return marketcal.MarketHKHKEX, true
	case "SGX":
		return marketcal.MarketSGSGX, true
	case "ASX", "CHIXAU":
		return marketcal.MarketAUASX, true
	case "SEHKNTL", "SEHKSZSE", "SEHKSTAR", "CHINEXT":
		return marketcal.MarketCNAShares, true
	default:
		return "", false
	}
}

// gatewayScopeEvidence tracks which connector and session the inventory that
// widened the duty declaration came from. Inventory can only widen; a new
// connector or session contributes its own rows and never narrows the scope.
type gatewayScopeEvidence struct {
	connector *ibkrlib.Connector
	session   ibkrlib.ConnectorSessionBinding
}

func (e *gatewayScopeEvidence) observeConnector(c *ibkrlib.Connector) {
	if c != nil && c != e.connector {
		e.connector = c
		e.session = ibkrlib.ConnectorSessionBinding{}
	}
}
func (e *gatewayScopeEvidence) observeSession(session ibkrlib.ConnectorSessionBinding) {
	e.session = session
}
func (s *Server) publishGatewaySchedule(c *ibkrlib.Connector, epoch uint64, view *gatewayScheduleView) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connector != c || s.connectorEpoch != epoch {
		return false
	}
	s.gatewaySchedule.view.Store(view)
	return true
}

func (s *Server) startGatewaySchedule(ctx context.Context) {
	var cfg config.Daemon
	if s.cfg != nil {
		cfg = s.cfg.Daemon
	}
	markets := cfg.GatewayLogMarkets()
	always := len(markets) == 0
	if always {
		return
	}
	// The daemon's automatic gamma/breadth work requires both US calendars.
	for _, m := range []marketcal.Market{marketcal.MarketUSEquity, marketcal.MarketUSOptions} {
		if !slices.Contains(markets, m) {
			markets = append(markets, m)
		}
	}
	before, after := cfg.GatewayLogPadding()
	// Publish the declaration before the first dial can log against it; a
	// missing view reads as on duty. The worker refines it from here.
	s.gatewaySchedule.view.Store(compileGatewaySchedule(s.gatewayLogClock(), markets, before, after, false))
	s.gatewaySchedule.wg.Go(func() {
		if cfg.LogCalendarMode != "scheduled" {
			// Conservative mode preserves incident warnings. Its baseline still
			// promotes repeated backend losses during Asian/other duty windows.
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				now := s.gatewayLogClock()
				s.gatewaySchedule.view.Store(compileGatewaySchedule(now, markets, before, after, false))
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}
		var evidence gatewayScopeEvidence
		var compiled *gatewayScheduleView
		var compiledAt time.Time
		previousCount := -1
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			now := s.gatewayLogClock()
			s.mu.Lock()
			c, epoch := s.connector, s.connectorEpoch
			s.mu.Unlock()
			evidence.observeConnector(c)
			if c != nil && !c.BackendLink().Down {
				if session, ok := c.CaptureSession(); ok {
					evidence.observeSession(session)
					if p, ok := c.CapturePortfolioProjectionForSession(session); ok {
						h := p.Health
						// Only a completed, same-account, uncontested projection
						// may widen the declaration; a partial or conflicting one
						// is not inventory evidence.
						if !h.InitialCompletedAt.IsZero() && h.Account != "" && h.Account == c.AccountID() && h.ScopeConflictAt.IsZero() && h.InvalidPayloadAt.IsZero() {
							for _, row := range p.Positions {
								if row == nil || row.Position == 0 {
									continue
								}
								markets = widenLoggingMarkets(markets, row.Contract)
							}
						}
					}
				}
			}
			// Reuse existing API-order evidence. It can widen scope but cannot prove
			// manual TWS orders absent. Never request orders solely for diagnostics.
			s.protectionOrderSnapshotMu.Lock()
			for _, order := range s.protectionOrderSnapshotCache.snapshot.Orders {
				if order.WhatIf {
					continue
				}
				markets = widenLoggingMarkets(markets, ibkrlib.Contract{SecType: order.SecType, Exchange: order.Exchange})
			}
			s.protectionOrderSnapshotMu.Unlock()
			if compiled == nil || now.Before(compiledAt) || now.Sub(compiledAt) >= time.Hour || previousCount != len(markets) {
				compiled = compileGatewaySchedule(now, markets, before, after, false)
				compiledAt, previousCount = now, len(markets)
			}
			view := *compiled
			s.publishGatewaySchedule(c, epoch, &view)
			if c != nil {
				c.CheckBackendLogRelevance(now)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}
