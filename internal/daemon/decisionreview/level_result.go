// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"maps"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
)

// LevelSampleEverySession is the method's sample line for a run over every session.
const LevelSampleEverySession = "Every session in the bounds for each name of the held sample (the US stocks and funds a long call was held on in any session the statements and the calendar cover), one contract each, as if a call had been held throughout. These are the names held since, so in an earlier period they are its survivors, and a name not listed then is left out. Before Canary's calendar a session is a day SPY has a recorded daily bar, at the regular hours, shortened where SPY's five-minute bars end early. The two halves are the sample's sessions in order, cut where half its stock-days lie before."

const levelMethodHistory = "Five-minute regular-session TRADES bars from the broker, kept by Canary once read (one document per name and month); the prior session's range, the average true range and the closes come from the daily history the exit replay keeps."

// LevelLook replays one look length and tallies its sample; every list is
// present on the wire, empty when it has no rows.
func LevelLook(in edgecore.LevelReplayInput, common map[string]int) rpc.EdgeLevelsLook {
	minutes := in.LookMinutes
	out := edgecore.LevelReplay(in)
	look := rpc.EdgeLevelsLook{LookMinutes: minutes, Sample: rpc.EdgeLevelsSample{Rows: map[string]int{}, Excluded: maps.Clone(common)}}
	for reason, n := range out.Excluded {
		look.Sample.Excluded[reason] += n
	}
	look.Summary, look.Counts, look.Split = edgecore.LevelReplaySummary(out)
	look.Days = out.Days
	look.Insurance, look.Entries, look.Option = edgecore.LevelReplayInsurance(out.Days), edgecore.LevelReplayEntries(out.Days), edgecore.LevelReplayOptionShare(out.Days)
	look.Actual = edgecore.LevelReplayActual(out.Days)
	if look.Insurance == nil {
		look.Insurance = []rpc.EdgeLevelsInsurance{}
	}
	if look.Days == nil {
		look.Days = []rpc.EdgeLevelsDay{}
	}
	if look.Summary == nil {
		look.Summary = []rpc.EdgeLevelsSum{}
	}
	if look.Counts == nil {
		look.Counts = []rpc.EdgeLevelsTally{}
	}
	sessionSet, nameSet := map[string]bool{}, map[string]bool{}
	for _, d := range out.Days {
		sessionSet[d.Session], nameSet[d.Symbol] = true, true
		look.Sample.Rows[d.Row]++
		if d.Later != nil {
			look.Sample.Rows[rpc.EdgeLevelsRowWatchedLater]++
		}
	}
	look.Sample.StockDays, look.Sample.Sessions, look.Sample.Names = len(out.Days), len(sessionSet), len(nameSet)
	return look
}

// LevelMethod is the rule, the prices, the sample and the tests in words, served
// with every result.
func LevelMethod() rpc.EdgeLevelsMethod {
	return rpc.EdgeLevelsMethod{
		Rule: []string{
			"The moment is the look, the close of the five-minute bar that ends 30 or 60 minutes after the open, each look reported on its own; a watched row whose stock closes a bar under the prior low later, before the last hour, is drafted again at that close.",
			"The row is the price at the look against the prior session's daily range, as the market read's held rows place it: under the low losing, inside watched, above the high working. The second reading drafts every call whose stock is under the prior close at the look.",
			"Levels are frozen at the moment from the bars completed by then: the cut level is the day's low so far; the trims are the day's midpoint and the prior low, each only while above the price, nearer first; the stop level is the cut level less the 14-session average true range through the prior session (the design's reading of one average daily range).",
			"Halves: one trim of half at the nearer trim level. Thirds: a third at each trim level. The cut or the stop sells the rest.",
			"A trim sells when a bar trades at its level, at the level or at the bar's open when it opened above; the stop likewise on the way down; when one bar reaches both, the one nearer its open comes first.",
			"The cut sells at the second of two consecutive completed five-minute closes under the cut level, at that close.",
			"The last-hour sale: at the first bar of the session's last hour, if no sale has fired, the first trim's size at that bar's open.",
			"The buy back: after the cut or the stop sold, two consecutive closes above the cut level buy back what they sold, at the second close, once per day; after it no trim and no last-hour sale, and a later cut or stop sale is final.",
			"The cut with the index agreeing: the rule, its cut sold only at a close where SPY's bar closed under SPY's own low through the look; no buy back.",
			"Reduced at once: the first trim's size sold at the moment's price.",
			"The rule with the nearer trim: the rule, its first trim a quarter of the way up the day's range at the moment (low plus a quarter of high less low) in place of the midpoint; the prior low stays the second trim level, the nearer one first.",
			"Each result is the position's value against its value at the moment, in percent, at the session's daily close and at the daily close five sessions on. These versions were fixed before the first run on the owner's sessions; nothing is tuned to the sample.",
		},
		Prices:  "The moment's price and every valuation are recorded prices (a five-minute close, a daily close). Every sale and buy back price is modelled: the level, or the bar's open or close the rule names. On the stock no spread or fee; the calls are valued as Money says.",
		Sample:  "Every regular session in Canary's exchange calendar (from its first covered day) on which the Open Positions statement of the prior session held a long call on a US stock or fund; a stock with a short option against it is left alone, as the day plan leaves it, and so is a cash index. The two halves are the sample's sessions in order, cut where half its stock-days lie before.",
		Index:   "SPY five-minute bars: the dated five-minute read serves US stocks and funds only, so the index is read through the S&P 500 fund.",
		History: levelMethodHistory,
		Money:   "Each result is also valued on the long calls held on the stock at the prior session's close, in percent of their value at the moment. A recorded option price is the statement's mark, a trade's closing price or the recorder's mid of that contract on that session, in that order; an end value is recorded when every held contract has one. The price at the moment is always modelled: Black-Scholes at the moment's stock price with the volatility backed out of the contract's recorded price at the prior close, rate zero, no dividend, calendar days over 365. A price during the session, and an end value at that session's close that is not recorded, is the price at the moment plus that model's delta at the moment times the stock's move since, never below zero. An end value on a later session that is not recorded, five sessions on among them, is that model at the later session's stock close with the time left to expiry then and the same volatility, and is marked modelled; a buy back on a later session is priced from the volatility a price recorded that session implies. A contract on or after its expiry day without a recorded price is worth its intrinsic value at the stock's close on its expiry day; without that close the value is not priced. Every sale and buy back on the calls is at the model's price with no spread or fee, which flatters the rule against Actual, whose trades are at their fills. A day whose held calls have no recorded price at the prior close, or a price no volatility explains, has no option result. Actual is the position after the owner's trades in the stock's calls that session (the statement's execution rows, hand trades among them, whenever in the session they were made) at the trades' own prices, against the same modelled value at the moment; a session with an expiry, exercise or assignment is counted and not valued, and a day whose position after the trades is not the session statement's is kept out of the aggregate. The insurance rows and the Actual rows on the calls are weighted by the calls' value at the moment, each with the largest single position's share of that weight, the one day's difference in money that is largest either way and the figure without that day; the mean and the median of the percentages stand beside them.",
		Test: []string{
			"A cut is a fall that turned when the stock closed that session above the cut level, and a fall that kept going when it closed at or under it. The cost in the first and the saving in the second are the version's result less held's on those days, per cut, at the close and five sessions on. The worst loss is the lowest result over every drafted day of the group, held and with the plan.",
			"The buy back on a later session: after the rule's cut (in halves), the first daily close above the cut level within the five sessions after the cut's session, which itself does not count. Bought once, at that close, and judged five sessions after the buy against staying out. A cut with no such close is counted as never; one whose sessions have not all closed as pending.",
			"The owner's own adds are his buys to open, one per order and contract at the order's average price.",
			"The adds, read on every stock-day and each once per session: two consecutive completed five-minute closes above the prior session's high after the look; and the reclaim, on a session that opened under the prior session's low, two consecutive closes above that low after the look. Bought at the second close, only at a close where SPY's bar has closed at or above SPY's own low through the look. A third of the position, so each is judged on what was bought: the close five sessions on against the buy, against not adding. The owner's own adds are the calls he bought on the stock that session, each judged on its recorded price five sessions on against what he paid.",
		},
	}
}
