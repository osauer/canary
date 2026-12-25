// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	technicalDefaultLookbackDays = 420
	technicalMaxLookbackDays     = 800
	technicalMaxSymbols          = 50
	technicalWorkers             = 4
	technicalPerSymbolTimeout    = 15 * time.Second
)

func (s *Server) handleTechnical(ctx context.Context, req *rpc.Request) (*rpc.TechnicalResult, error) {
	var p rpc.TechnicalParams
	if err := decodeFor(api.Technical, req.Params, &p); err != nil {
		return nil, err
	}
	symbols := normalizeTechnicalSymbols(p.Symbols)
	if len(symbols) == 0 {
		return nil, errBadRequest("symbols required")
	}
	if len(symbols) > technicalMaxSymbols {
		return nil, errBadRequest(fmt.Sprintf("symbols capped at %d", technicalMaxSymbols))
	}
	benchmark := normSym(p.Benchmark)
	if benchmark == "" {
		benchmark = "SPY"
	}
	days := p.LookbackDays
	if days <= 0 {
		days = technicalDefaultLookbackDays
	}
	if days > technicalMaxLookbackDays {
		days = technicalMaxLookbackDays
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	route, routed, err := technicalRoute(p)
	if err != nil {
		return nil, err
	}

	res := &rpc.TechnicalResult{
		Benchmark:    benchmark,
		LookbackDays: days,
		Market:       route.Market,
		Exchange:     route.Exchange,
		PrimaryExch:  route.PrimaryExch,
		Currency:     route.Currency,
		Rows:         make([]rpc.TechnicalRow, len(symbols)),
		AsOf:         time.Now(),
	}
	benchCtx, cancelBench := context.WithTimeout(ctx, technicalPerSymbolTimeout)
	benchBars, benchErr := c.FetchHistoricalDailyBars(benchCtx, benchmark, days, 0)
	cancelBench()
	var benchRow rpc.TechnicalRow
	var bench63, bench126 *float64
	if benchErr != nil {
		res.WarningDetails = append(res.WarningDetails, rpc.DataWarning{
			Code:     "technical_benchmark_unavailable",
			Scope:    benchmark,
			Severity: "data_quality",
			Message:  fmt.Sprintf("Benchmark history for %s was unavailable within the technical-screen budget.", benchmark),
			Impact:   "Rows can still report trend and liquidity fields, but relative-strength fields are omitted.",
			Action:   "Retry when the gateway is responsive, use a warm contract cache, or run smaller batches.",
		})
	} else {
		benchRow = dailybars.TechnicalRow(benchmark, benchBars, nil, nil, res.AsOf)
		bench63 = benchRow.Return63D
		bench126 = benchRow.Return126D
	}
	type job struct {
		idx int
		sym string
	}
	jobs := make([]job, 0, len(symbols))
	for i, sym := range symbols {
		if sym == benchmark {
			if benchErr != nil {
				res.Rows[i] = rpc.TechnicalRow{
					Symbol:         sym,
					DataQuality:    "error",
					MissingReasons: []string{"history_unavailable"},
					Error:          benchErr.Error(),
					AsOf:           time.Now(),
				}
			} else {
				res.Rows[i] = dailybars.TechnicalRow(sym, benchBars, bench63, bench126, res.AsOf)
			}
			continue
		}
		jobs = append(jobs, job{idx: i, sym: sym})
	}
	ibkrpoll.RunBounded(jobs, technicalWorkers, func(j job) {
		if ctx.Err() != nil {
			return
		}
		fetchCtx, cancel := context.WithTimeout(ctx, technicalPerSymbolTimeout)
		defer cancel()
		bars, err := fetchTechnicalBars(fetchCtx, c, route, routed, j.sym, days)
		bars = dailybars.Settled(bars, route.Exchange, route.PrimaryExch, res.AsOf)
		if err != nil {
			res.Rows[j.idx] = rpc.TechnicalRow{
				Symbol:         j.sym,
				DataQuality:    "error",
				MissingReasons: []string{"history_unavailable"},
				Error:          err.Error(),
				AsOf:           time.Now(),
			}
			return
		}
		res.Rows[j.idx] = dailybars.TechnicalRow(j.sym, bars, bench63, bench126, res.AsOf)
	})
	if err := ctx.Err(); err != nil {
		res.WarningDetails = append(res.WarningDetails, rpc.DataWarning{
			Code:     "technical_partial_timeout",
			Severity: "data_quality",
			Message:  "Technical screen hit the handler deadline and returned partial rows.",
			Impact:   "Rows marked error or timeout should be excluded from ranking.",
			Action:   "Retry in smaller batches or pass explicit market/exchange routing for symbols that need it.",
		})
		for i, row := range res.Rows {
			if row.Symbol != "" {
				continue
			}
			res.Rows[i] = rpc.TechnicalRow{
				Symbol:         symbols[i],
				DataQuality:    "error",
				MissingReasons: []string{"history_unavailable"},
				Error:          err.Error(),
				AsOf:           time.Now(),
			}
		}
	}
	setTechnicalCurrencies(res, route, routed, benchmark)
	return res, nil
}

// The benchmark is always fetched through the symbol-only history route, even
// when the other rows use an explicit stock route. Keep that distinction visible.
func setTechnicalCurrencies(res *rpc.TechnicalResult, route rpc.ContractParams, routed bool, benchmark string) {
	common := ""
	for i := range res.Rows {
		row := &res.Rows[i]
		row.Currency = ibkrlib.DefaultHistoricalCurrency(row.Symbol)
		if routed && row.Symbol != benchmark {
			row.Currency = route.Currency
		}
		if i == 0 {
			common = row.Currency
		} else if row.Currency != common {
			common = ""
		}
	}
	res.Currency = common
}

func technicalRoute(p rpc.TechnicalParams) (rpc.ContractParams, bool, error) {
	route := rpc.ContractParams{
		Market:       strings.TrimSpace(p.Market),
		Exchange:     strings.ToUpper(strings.TrimSpace(p.Exchange)),
		PrimaryExch:  strings.ToUpper(strings.TrimSpace(p.PrimaryExch)),
		Currency:     strings.ToUpper(strings.TrimSpace(p.Currency)),
		LocalSymbol:  strings.TrimSpace(p.LocalSymbol),
		TradingClass: strings.TrimSpace(p.TradingClass),
	}
	routed := route.Market != "" ||
		route.Exchange != "" ||
		route.PrimaryExch != "" ||
		route.Currency != "" ||
		route.LocalSymbol != "" ||
		route.TradingClass != ""
	if !routed {
		return rpc.ContractParams{}, false, nil
	}
	if exchange, currency, ok := technicalListingMarket(route.Market); ok {
		if route.Exchange == "" && route.PrimaryExch == "" {
			route.Exchange = exchange
		}
		if route.Currency == "" {
			route.Currency = currency
		}
	}
	_, echo, _, err := normaliseStockQuoteContract(technicalContract(route, "AAPL"))
	if err != nil {
		return rpc.ContractParams{}, false, errBadRequest(fmt.Sprintf("unsupported technical market %q (supported: us, de, uk, hk, sg)", p.Market))
	}
	echo.Symbol = ""
	if _, _, ok := technicalListingMarket(route.Market); ok {
		echo.Market = strings.ToLower(route.Market)
	}
	return echo, true, nil
}

// technicalListingMarket reads the market shortcuts that name a listing's own
// exchange. They are not SMART over a primary as de and uk are: IBKR refuses a
// Hong Kong or Singapore listing on SMART. They stay out of
// normaliseStockQuoteContract, which order preview shares, so this read widens
// nothing a broker write accepts.
func technicalListingMarket(market string) (exchange, currency string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(market)) {
	case "hk":
		return "SEHK", "HKD", true
	case "sg":
		return "SGX", "SGD", true
	}
	return "", "", false
}

// technicalContract is one symbol's contract on the route. A listing market has
// already become its exchange and currency in the route.
func technicalContract(route rpc.ContractParams, symbol string) rpc.ContractParams {
	route.Symbol = symbol
	if _, _, ok := technicalListingMarket(route.Market); ok {
		route.Market = ""
	}
	return route
}

func fetchTechnicalBars(ctx context.Context, c *ibkrlib.Connector, route rpc.ContractParams, routed bool, symbol string, days int) ([]ibkrlib.HistoricalBar, error) {
	if !routed {
		return c.FetchHistoricalDailyBars(ctx, symbol, days, 0)
	}
	contract, _, _, err := normaliseStockQuoteContract(technicalContract(route, symbol))
	if err != nil {
		return nil, err
	}
	return c.FetchHistoricalDailyBarsWithContract(ctx, contract, days, 0)
}

func normalizeTechnicalSymbols(raw []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, token := range raw {
		for part := range strings.SplitSeq(token, ",") {
			sym := normSym(part)
			if sym == "" || seen[sym] {
				continue
			}
			seen[sym] = true
			out = append(out, sym)
		}
	}
	return out
}
