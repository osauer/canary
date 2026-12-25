// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// StockMarket is the calendar a stock's quote and order session
// read: the owner's market word, else the listing, else its currency. A listing
// with no calendar keeps the US one.
func StockMarket(c rpc.ContractParams) marketcal.Market {
	switch strings.ToLower(strings.TrimSpace(c.Market)) {
	case "de", "germany", "xetra", "ibis":
		return marketcal.MarketDEXetra
	case "uk", "london", "lse":
		return marketcal.MarketUKLSE
	}
	return briefview.ListingMarket(c.PrimaryExch, c.Exchange, c.Currency)
}

// SessionMarket is the calendar a contract's regular session follows; false for
// a type that has none.
func SessionMarket(c rpc.ContractParams) (marketcal.Market, bool) {
	if strings.EqualFold(strings.TrimSpace(c.SecType), "OPT") {
		return marketcal.MarketUSOptions, true
	}
	if !hasRegularSession(c) {
		return "", false
	}
	return StockMarket(c), true
}

// TradePhase uses the event clock so a weekend receipt cannot relabel
// an extended-hours trade. It does not infer an unsupported venue's hours.
func TradePhase(c rpc.ContractParams, at time.Time) string {
	market, supported := SessionMarket(c)
	if !supported || at.IsZero() {
		return ""
	}
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil || session.State == marketcal.StateUnknown {
		return ""
	}
	if session.Open.IsZero() || session.Close.IsZero() {
		return "closed"
	}
	if at.Before(session.Open) {
		return "pre_market"
	}
	if at.Before(session.Close) {
		return "regular"
	}
	return "post_market"
}

func hasRegularSession(c rpc.ContractParams) bool {
	secType := strings.ToUpper(strings.TrimSpace(c.SecType))
	return secType == "" || secType == "STK" || secType == "ETF"
}

func pricedBeforeSession(q *rpc.Quote, session rpc.MarketSession) bool {
	if q == nil || q.PriceAt.IsZero() || session.Date == "" || session.Timezone == "" {
		return false
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err != nil {
		return false
	}
	return q.PriceAt.In(loc).Format("2006-01-02") < session.Date
}

func pricedAtClose(q *rpc.Quote, session rpc.MarketSession) bool {
	if q == nil || q.PriceAt.IsZero() || session.Close.IsZero() {
		return false
	}
	return q.PriceAt.Equal(session.Close)
}

func isOffHours(q *rpc.Quote, market marketcal.Market) bool {
	session := sessionFor(q, market)
	return session != nil && !session.IsOpen
}

func volumePhaseOf(q *rpc.Quote, market marketcal.Market) string {
	session := sessionFor(q, market)
	if session == nil {
		return ""
	}
	if session.IsOpen {
		return "regular_session"
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err == nil {
		local := at.In(loc)
		switch {
		case !session.Open.IsZero() && local.Before(session.Open.In(loc)):
			return "pre_market_or_prior_session"
		case !session.Close.IsZero() && !local.Before(session.Close.In(loc)):
			return "post_market_or_regular_session"
		}
	}
	return "closed_or_prior_session"
}

func sessionFor(q *rpc.Quote, market marketcal.Market) *rpc.MarketSession {
	if q != nil && q.SessionContext != nil {
		return q.SessionContext
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil {
		return nil
	}
	converted := SessionRow(session)
	return &converted
}

// previousClose is the last regular close at or before at.
func previousClose(market marketcal.Market, at time.Time) time.Time {
	if at.IsZero() {
		at = time.Now()
	}
	cal := marketcal.New()
	session, err := cal.SessionAt(market, at)
	if err != nil {
		return time.Time{}
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err != nil {
		return time.Time{}
	}
	local := at.In(loc)
	if (session.State == marketcal.StateRegular || session.State == marketcal.StateEarlyClose) &&
		!session.Close.IsZero() && !local.Before(session.Close) {
		return session.Close
	}
	for i := 1; i <= 14; i++ {
		day := local.AddDate(0, 0, -i).Format("2006-01-02")
		res, err := cal.Query(marketcal.Query{Market: market, Date: day, Days: 1})
		if err != nil {
			continue
		}
		s := res.Session
		if (s.State == marketcal.StateRegular || s.State == marketcal.StateEarlyClose) && !s.Close.IsZero() {
			return s.Close
		}
	}
	return time.Time{}
}

func marketIsOpen(q *rpc.Quote, market marketcal.Market) bool {
	if q != nil && q.SessionContext != nil {
		return q.SessionContext.IsOpen
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	session, err := marketcal.New().SessionAt(market, at)
	return err == nil && session.IsOpen
}

// SessionRow is a calendar session as the wire carries it.
func SessionRow(s marketcal.Session) rpc.MarketSession {
	windows := make([]rpc.MarketWindow, 0, len(s.Windows))
	for _, window := range s.Windows {
		windows = append(windows, rpc.MarketWindow{Open: window.Open, Close: window.Close})
	}
	return rpc.MarketSession{
		Market:        string(s.Market),
		Label:         s.Label,
		Date:          s.Date,
		Timezone:      s.Timezone,
		State:         string(s.State),
		IsOpen:        s.IsOpen,
		Reason:        s.Reason,
		Open:          s.Open,
		Close:         s.Close,
		Windows:       windows,
		NextOpen:      s.NextOpen,
		NextClose:     s.NextClose,
		Source:        s.Source,
		SourceURL:     s.SourceURL,
		CoverageStart: s.CoverageStart,
		CoverageEnd:   s.CoverageEnd,
		Notes:         s.Notes,
	}
}

func NamesOption(c rpc.ContractParams) bool {
	return strings.EqualFold(strings.TrimSpace(c.SecType), "OPT") ||
		(strings.TrimSpace(c.Expiry) != "" && !strings.EqualFold(strings.TrimSpace(c.SecType), "FUT")) ||
		strings.TrimSpace(c.Right) != "" ||
		c.Strike > 0
}
