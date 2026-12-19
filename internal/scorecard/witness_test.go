// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package scorecard

import (
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/osauer/canary/v4/internal/edge"
)

// The known-answer witness: synthetic option books with a planted truth, run
// through Evaluate. The world is built so that the truth of every option
// reading is known by construction:
//
//   - every underlying has normal daily log returns, part market and part
//     its own, drifting at the world's interest rate, so Black-Scholes on
//     the variance still to come is the exact fair value of every option at
//     every instant;
//   - a no-skill book buys options at that fair value on days that carry no
//     information, several fills a name-week, the same names in consecutive
//     weeks (so horizons overlap on one path) and sizes that differ widely
//     (so a few decisions carry most of the money);
//   - a planted book departs from it in exactly one stated way.
//
// Nothing here is account data: names, prices, sizes and dates are drawn
// from a seeded generator.

// witnessSpec is one synthetic book.
type witnessSpec struct {
	seed uint64
	// weeks is the number of entry weeks; perWeek the name-weeks each holds,
	// drawn from pool names with a name staying on for consecutive weeks.
	weeks, perWeek, pool int
	// rate is the world's interest rate. At zero an option's fair value and
	// the stock are both martingales, so the wrapper's true mean is exactly
	// zero. At RiskFreeRate every price follows the scorecard's own
	// Black-Scholes convention, so the implied volatility it inverts is the
	// volatility the option was priced at; the wrapper then also holds the
	// interest on the stock leg, which the option embeds and the wrapper
	// does not charge, so its true mean is not zero.
	rate float64
	// score plants a directional score: over the PrimaryHorizon sessions
	// after an entry the name's own return drifts the decision's way by
	// score × σ_idio × √PrimaryHorizon in all, so the expected z at the
	// primary horizon is score.
	score float64
	// volDiscount plants cheap volatility: every fill and mark is priced at
	// (1 − volDiscount) of the volatility the name then realises.
	volDiscount float64
	// fillDrift plants intraday timing and nothing else: between the fill
	// and that session's close the underlying moves the decision's way by
	// fillDrift daily standard deviations. Closes, and so every
	// close-to-close reading, keep their no-skill distribution.
	fillDrift float64
}

const witnessMarketSD = 0.010

// witnessCalendar is the world's sessions: the weekdays from a Monday less
// one in twenty-nine, a holiday, so a year of 365 days holds the 252
// sessions the scorecard's conventions assume (expiry in days over 365,
// horizons in sessions over 252). gap is the calendar days a session closes
// after the one before it; weeks lists each calendar week's sessions.
type witnessCalendar struct {
	days  []time.Time
	gap   []float64
	weeks [][]int
}

func newWitnessCalendar(sessions int) witnessCalendar {
	var c witnessCalendar
	weekdays, week := 0, -1
	start := time.Date(2023, 1, 2, 0, 0, 0, 0, time.UTC)
	for current := start; len(c.days) < sessions; current = current.AddDate(0, 0, 1) {
		if current.Weekday() == time.Saturday || current.Weekday() == time.Sunday {
			continue
		}
		if weekdays++; weekdays%29 == 0 {
			continue
		}
		gap := 1.0
		if n := len(c.days); n > 0 {
			gap = current.Sub(c.days[n-1]).Hours() / 24
		}
		if w := int(current.Sub(start).Hours() / (24 * 7)); w != week {
			week = w
			c.weeks = append(c.weeks, nil)
		}
		c.weeks[len(c.weeks)-1] = append(c.weeks[len(c.weeks)-1], len(c.days))
		c.days, c.gap = append(c.days, current), append(c.gap, gap)
	}
	return c
}

// years is the calendar time from session a's close to session b's.
func (c witnessCalendar) years(a, b int) float64 {
	return c.days[b].Sub(c.days[a]).Hours() / 24 / 365
}

type witnessName struct {
	conid      int64
	symbol     string
	beta, idio float64
	call       bool
	closes     []float64
	drifted    []bool
}

type witnessEntry struct {
	name    *witnessName
	session int
	// fraction of the session elapsed at the fill.
	fraction float64
	quantity float64
	// moneyness is the strike over the last close before the entry week,
	// strikeRef that close's session.
	moneyness float64
	strikeRef int
	expiry    int
	conid     int64
	week      int
}

// newWitnessBook draws one book.
func newWitnessBook(spec witnessSpec) Input {
	rng := rand.New(rand.NewPCG(spec.seed, spec.seed^0x9e3779b97f4a7c15))
	// A year of history before the first entry week, the entry weeks, the
	// longest horizon after the last, and on to the last expiry.
	const firstWeek = 54
	calendar := newWitnessCalendar((firstWeek + spec.weeks + 22) * 5)
	total := calendar.weeks[firstWeek+spec.weeks-1][0] + 5 + MaxHorizon + 5

	names := make([]*witnessName, spec.pool)
	for i := range names {
		names[i] = &witnessName{conid: int64(1000 + i), symbol: fmt.Sprintf("SYN%02d", i), beta: 0.6 + 0.8*rng.Float64(), idio: 0.012 + 0.018*rng.Float64(),
			call: i%2 == 0, closes: []float64{20 + 280*rng.Float64()}, drifted: make([]bool, total)}
	}

	// The schedule first: which names are entered in which week, and when.
	// A name entered one week stays on the list the next with probability
	// one half, so the same path carries overlapping horizons.
	var entries []witnessEntry
	var held []*witnessName
	nextContract := int64(500000)
	for week := range spec.weeks {
		var current []*witnessName
		taken := map[int64]bool{}
		for _, name := range held {
			if len(current) < spec.perWeek && rng.IntN(2) == 0 {
				current = append(current, name)
				taken[name.conid] = true
			}
		}
		for len(current) < spec.perWeek {
			name := names[rng.IntN(len(names))]
			if !taken[name.conid] {
				current = append(current, name)
				taken[name.conid] = true
			}
		}
		held = current
		sessions := calendar.weeks[firstWeek+week]
		for _, name := range current {
			// One contract a name-week, one to five fills on it, sizes from
			// one contract to a few dozen.
			fills := 1 + rng.IntN(3) + rng.IntN(3)
			moneyness := []float64{-0.05, 0, 0.05, 0.10}[rng.IntN(4)]
			if !name.call {
				moneyness = -moneyness
			}
			nextContract++
			unit := witnessEntry{name: name, moneyness: 1 + moneyness, strikeRef: sessions[0] - 1, expiry: sessions[len(sessions)-1] + []int{32, 43, 64}[rng.IntN(3)], conid: nextContract, week: week}
			for range fills {
				e := unit
				e.session = sessions[rng.IntN(len(sessions))]
				e.fraction = 0.05 + 0.85*rng.Float64()
				e.quantity = math.Ceil(math.Exp(0.4 + 1.1*rng.NormFloat64()))
				entries = append(entries, e)
				for s := e.session + 1; s <= e.session+PrimaryHorizon && s < total; s++ {
					name.drifted[s] = true
				}
			}
		}
	}

	// The paths: the market and, per name, its market exposure plus its own
	// noise, each drifting at the world's rate (its discounted price is a
	// martingale), plus the planted drift on the sessions an entry's primary
	// horizon covers.
	market := make([]edge.DailyBar, 0, total)
	marketReturn := make([]float64, total)
	level := 400.0
	for s := range total {
		marketReturn[s] = witnessMarketSD*rng.NormFloat64() + spec.rate*calendar.gap[s]/365 - witnessMarketSD*witnessMarketSD/2
		level *= math.Exp(marketReturn[s])
		market = append(market, edge.DailyBar{Day: calendar.days[s], Close: level})
	}
	history := History{Market: market, MarketSymbol: "SPY", Underlying: map[int64][]edge.DailyBar{}}
	variance := map[int64]float64{}
	for _, name := range names {
		v := name.beta*name.beta*witnessMarketSD*witnessMarketSD + name.idio*name.idio
		variance[name.conid] = v
		sign := -1.0
		if name.call {
			sign = 1
		}
		close := name.closes[0]
		name.closes = make([]float64, total)
		bars := make([]edge.DailyBar, 0, total)
		for s := range total {
			drift := spec.rate*calendar.gap[s]/365 - v/2
			own := name.idio*rng.NormFloat64() + drift - name.beta*(spec.rate*calendar.gap[s]/365-witnessMarketSD*witnessMarketSD/2)
			if name.drifted[s] {
				own += sign * spec.score * name.idio / math.Sqrt(PrimaryHorizon)
			}
			close *= math.Exp(name.beta*marketReturn[s] + own)
			name.closes[s] = close
			bars = append(bars, edge.DailyBar{ConID: name.conid, Day: calendar.days[s], Close: close})
		}
		history.Underlying[name.conid] = bars
	}

	// The fills and the statement marks, every one at the option's value:
	// Black-Scholes at the world's rate on the variance still to come, which
	// is exact for these paths.
	marks := map[int64][]edge.ContractMark{}
	marked := map[int64]map[int]bool{}
	position := map[int64]float64{}
	decisions := make([]Decision, 0, len(entries))
	for i, e := range entries {
		name := e.name
		v := variance[name.conid]
		priced := v * (1 - spec.volDiscount) * (1 - spec.volDiscount)
		sign := -1.0
		right := RightPut
		if name.call {
			sign, right = 1, RightCall
		}
		strike := math.Round(e.moneyness*name.closes[e.strikeRef]*100) / 100
		// value is the option's worth with sessionsLeft sessions of variance
		// and years of calendar time to expiry.
		value := func(spot, sessionsLeft, years float64) float64 {
			return Price(spot, strike, years, math.Sqrt(priced*sessionsLeft/years), spec.rate, 0, name.call)
		}
		// The move from the fill to the close. The session's whole return is
		// already on the path, so the part after the fill is drawn from the
		// bridge between the two closes (its share of the session's return
		// plus the bridge's own noise): the spot at the fill and the close
		// then sit on one path. The planted intraday timing is added on top.
		rest := 1 - e.fraction
		entryClose := name.closes[e.session]
		session := math.Log(entryClose / name.closes[e.session-1])
		after := rest*session - math.Sqrt(e.fraction*rest*v)*rng.NormFloat64() + sign*spec.fillDrift*math.Sqrt(v)
		fill := value(entryClose*math.Exp(-after), rest+float64(e.expiry-e.session), calendar.years(e.session, e.expiry)+rest*calendar.gap[e.session]/365)
		position[e.conid] += e.quantity
		decisions = append(decisions, Decision{
			ID: fmt.Sprintf("w%03d-%s-%03d", e.week, name.symbol, i), Sleeve: SleeveOwner, Underlying: name.symbol, UnderlyingConID: name.conid, ConID: e.conid,
			Symbol: fmt.Sprintf("%s %s", name.symbol, right), Instrument: InstrumentOption,
			Option: &OptionContract{Expiry: calendar.days[e.expiry].Format(time.DateOnly), Strike: strike, Right: right, Multiplier: 100},
			Action: "add", Side: SideBuy, Sign: int(sign), Quantity: e.quantity, FillPrice: &fill, Multiplier: new(100.0), Currency: "USD", ExecutionFX: new(1.0),
			ExecutedAt: calendar.days[e.session].Add(14*time.Hour + 30*time.Minute + time.Duration(e.fraction*6.5*float64(time.Hour))), PositionBefore: position[e.conid] - e.quantity, PositionAfter: position[e.conid],
		})
		if marked[e.conid] == nil {
			marked[e.conid] = map[int]bool{}
		}
		for s := e.session; s <= e.session+MaxHorizon && s < total; s++ {
			if marked[e.conid][s] {
				continue
			}
			marked[e.conid][s] = true
			marks[e.conid] = append(marks[e.conid], edge.ContractMark{Day: calendar.days[s], Price: value(name.closes[s], float64(e.expiry-s), calendar.years(s, e.expiry))})
		}
	}
	return Input{AsOf: calendar.days[total-1].Add(22 * time.Hour), EvidenceTo: calendar.days[total-1], BaseCurrency: "USD", Decisions: decisions, History: history, Marks: marks}
}
