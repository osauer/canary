// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/internal/rpc/api"
)

func runCalendar(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "calendar")
	jsonOut := fs.Bool("json", false, "emit the daemon's typed exchange-session calendar")
	market := fs.String("market", "us", "exchange sessions: us | us-options | de | uk | jp | hk | sg | au | cn")
	date := fs.String("date", "", "YYYY-MM-DD in the market timezone, evaluated at local noon; default now")
	at := fs.String("at", "", "RFC3339 instant with timezone offset; takes precedence over --date")
	days := fs.Int("days", 14, "forward calendar dates including the selected date; default 14, capped at 400")
	symbol := fs.String("symbol", "", "with --market us: also read the broker's own hours for this US stock")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		return failUnexpectedArgs(env, fs)
	}
	params := rpc.MarketCalendarParams{Market: *market, Date: *date, Days: *days, Symbol: *symbol}
	if *at != "" {
		var err error
		params.At, err = time.Parse(time.RFC3339, *at)
		if err != nil {
			return fail(env, "calendar: --at must be an RFC3339 instant: %v", err)
		}
	}
	var res rpc.MarketCalendarResult
	if err := rpc.Call(ctx, env.Conn, api.MarketCalendar, params, &res); err != nil {
		return fail(env, "calendar: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderCalendar(env, res)
	return 0
}

func renderCalendar(env *Env, res rpc.MarketCalendarResult) {
	riskReadLine(env, "Market calendar", res.Label, res.Timezone)
	riskReadLine(env, "Source", res.Source, res.SourceURL)
	riskReadLine(env, "Coverage", res.CoverageStart+" to "+res.CoverageEnd)
	rows := res.Sessions
	if len(rows) == 0 {
		rows = []rpc.MarketSession{res.Session}
	}
	for _, row := range rows {
		riskReadLine(env, row.Date, row.State, row.Reason)
		if !row.Open.IsZero() && !row.Close.IsZero() {
			riskReadLine(env, "  Session", row.Open.Format(time.RFC3339)+" to "+row.Close.Format(time.RFC3339))
			if len(row.Windows) > 1 {
				for _, window := range row.Windows {
					riskReadLine(env, "  Trading window", window.Open.Format(time.RFC3339)+" to "+window.Close.Format(time.RFC3339))
				}
			}
		}
		if ext := row.Extended; ext != nil {
			for _, w := range []struct {
				label  string
				window *rpc.MarketWindow
			}{{"  Night", ext.Overnight}, {"  Pre-market", ext.PreMarket}, {"  After-hours", ext.PostMarket}} {
				if w.window != nil {
					riskReadLine(env, w.label, w.window.Open.Format(time.RFC3339)+" to "+w.window.Close.Format(time.RFC3339))
				}
			}
		}
	}
	if res.Session.NextOpen != nil {
		riskReadLine(env, "Next open", res.Session.NextOpen.Format(time.RFC3339))
	}
	if phase := calendarPhaseWords(res.Session.Phase); phase != "" {
		if res.Session.TradeDate != "" {
			riskReadLine(env, "Stocks now", phase, "trade date "+res.Session.TradeDate)
		} else {
			riskReadLine(env, "Stocks now", phase)
		}
	}
	if hours := res.BrokerHours; hours != nil {
		riskReadLine(env, "Broker hours", hours.Symbol, hours.Timezone)
		if hours.Unavailable != "" {
			riskReadLine(env, "  Unavailable", hours.Unavailable)
		}
		for _, w := range hours.Trading {
			riskReadLine(env, "  Can trade", w.Open.Format(time.RFC3339)+" to "+w.Close.Format(time.RFC3339))
		}
		for _, w := range hours.Liquid {
			riskReadLine(env, "  Regular", w.Open.Format(time.RFC3339)+" to "+w.Close.Format(time.RFC3339))
		}
	}
	fmt.Fprintln(env.Stdout, "Exchange sessions only; economic releases and earnings require separate evidence.")
}

// calendarPhaseWords says where US stock trading stands, for the reader of
// the calendar; the state column above stays the regular session's.
func calendarPhaseWords(phase string) string {
	switch phase {
	case "overnight":
		return "night session, thin trading"
	case "pre_market":
		return "pre-market"
	case "regular":
		return "regular session"
	case "post_market":
		return "after-hours"
	case "closed":
		return "no stock trading"
	}
	return ""
}
