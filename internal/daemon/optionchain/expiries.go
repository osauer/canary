// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// expiriesByDTE keeps the expiries inside a range of calendar days, or the one
// nearest a target.
func expiriesByDTE(expiries []string, today time.Time, minDTE, maxDTE, targetDTE int) []string {
	if minDTE <= 0 && maxDTE <= 0 && targetDTE <= 0 {
		return expiries
	}
	filtered := make([]string, 0, len(expiries))
	for _, expiry := range expiries {
		dte := daysTo(today, expiry)
		if minDTE > 0 && dte < minDTE {
			continue
		}
		if maxDTE > 0 && dte > maxDTE {
			continue
		}
		filtered = append(filtered, expiry)
	}
	if targetDTE <= 0 || len(filtered) <= 1 {
		return filtered
	}
	best := filtered[0]
	bestDistance := absDays(daysTo(today, best) - targetDTE)
	for _, expiry := range filtered[1:] {
		distance := absDays(daysTo(today, expiry) - targetDTE)
		if distance < bestDistance {
			best = expiry
			bestDistance = distance
		}
	}
	return []string{best}
}

func absDays(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// expiryIVWarnings warns when no expiry has a usable volatility.
func expiryIVWarnings(symbol string, rows []rpc.ChainExpiry, requireLive bool) []rpc.DataWarning {
	if len(rows) == 0 {
		return nil
	}
	var usable int
	for _, row := range rows {
		if row.IV != nil && row.ImpliedMove != nil && row.IVQuality != "unavailable" {
			usable++
		}
	}
	if usable > 0 {
		return nil
	}
	code := "expiry_iv_unavailable"
	if requireLive {
		code = "live_option_iv_unavailable"
	}
	return []rpc.DataWarning{{
		Code:     code,
		Scope:    symbol,
		Severity: "data_quality",
		Message:  "No requested expiries returned usable IV and 1-sigma implied moves.",
		Impact:   "The chain is not sufficient for option instrument or strike selection.",
		Action:   "Retry during U.S. option regular trading hours, or use shares-only/test-mode logic.",
	}}
}

// todayLocal returns today's date at midnight local time. Surfaced as a
// helper so daysTo and the no-IV / AllExpiries-tail paths agree on
// the reference instant — they all read the same wall clock at handler
// entry.
func todayLocal() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

// daysTo returns the calendar day count from today's local date to
// the YYYY-MM-DD expiry. Same-day returns 0; one calendar day out returns
// 1. Returns 0 on parse failure or expired dates — callers treat 0 as
// "intraday" and downstream math (sqrt(DTE/365)) safely yields 0 too.
func daysTo(today time.Time, expiry string) int {
	t, err := time.ParseInLocation("2006-01-02", expiry, today.Location())
	if err != nil {
		return 0
	}
	days := int(t.Sub(today).Hours() / 24)
	if days < 0 {
		return 0
	}
	return days
}

// impliedMove returns the 1-σ expected dollar move by expiration,
// computed from spot × IV × √(DTE/365). Industry-standard "expected move
// by expiry" formula — same shape the CBOE option calculator uses.
//
// Returns (move, movePct, true) when spot > 0, IV is non-nil and > 0,
// and DTE >= 0. The percent value is `move / spot` (a fraction, so 0.042
// means 4.2%). A DTE of 0 yields a zero move, which is correct: at expiry
// the option's time value collapses to intrinsic.
func impliedMove(spot float64, iv *float64, dte int) (float64, float64, bool) {
	if spot <= 0 || iv == nil || *iv <= 0 || dte < 0 {
		return 0, 0, false
	}
	mv := spot * (*iv) * math.Sqrt(float64(dte)/365.0)
	return mv, mv / spot, true
}

// expiriesError turns the low-level pkg/ibkr errors that surface from
// the chain-expiries fetch into something a user can act on. The big one:
// ErrContractDetailsTimeout, which happens when the IBKR security-definition
// data farm is degraded (often pre-market or just after gateway start). The
// underlying quote subscription typically works in this state — the chain
// path is a separate gateway request that depends on contract resolution.
// Surfacing a generic "internal: timeout" leaves the user guessing whether
// it's a bug, a bad symbol, or a transient gateway condition.
func expiriesError(symbol string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ibkrlib.ErrContractDetailsTimeout) {
		return &ContractTimeoutError{symbol: symbol, cause: err}
	}
	return err
}

// ContractTimeoutError carries the gateway-side "no security definitions"
// case. classifyError maps it to rpc.CodeTimeout so the CLI can recognise it
// distinctly from CodeInternal. The Error() text is the user-facing message —
// keep it short, name the symbol, and point at a concrete next step.
type ContractTimeoutError struct {
	symbol string
	cause  error
}

func (e *ContractTimeoutError) Error() string {
	return fmt.Sprintf("option chain unavailable for %s: gateway did not deliver security definitions in time. This is usually transient — try again in a moment, or run `canary status` to verify the gateway connection.", e.symbol)
}

func (e *ContractTimeoutError) Unwrap() error { return e.cause }

// closestStrike picks the strike closest to spot. For ties (which only happens
// when strikes straddle spot equidistantly) the lower strike wins for
// determinism — IBKR's IV surface is symmetric enough that this rarely matters.
func closestStrike(strikes []float64, spot float64) float64 {
	best := strikes[0]
	bestDist := math.Abs(best - spot)
	for _, k := range strikes[1:] {
		d := math.Abs(k - spot)
		if d < bestDist {
			best, bestDist = k, d
		}
	}
	return best
}

// expiryIV is one expiry's at-the-money volatility, or the status that says why
// there is none.
type expiryIV struct {
	IV      *float64
	Status  string
	Source  string
	Quality string
	AsOf    time.Time
}

// unavailableIV is the observation of a volatility that was not read.
func unavailableIV(status string) expiryIV {
	if status == "" {
		status = "unavailable"
	}
	return expiryIV{
		Status:  status,
		Source:  "unavailable",
		Quality: "unavailable",
		AsOf:    time.Now(),
	}
}

// readExpiryIV subscribes to the ATM option for one expiry, polls the
// connector's IV cache for up to perStrikeTimeout, then unsubscribes. The IV is
// routed through a per-contract key so concurrent expiry fan-out for the same
// underlying cannot overwrite a sibling expiry's model tick.
func readExpiryIV(ctx context.Context, c *ibkrlib.Connector, ticket *lineTicket, symbol, expiryYMD string, strike float64, perStrikeTimeout time.Duration) expiryIV {
	expiryT, err := time.Parse("20060102", expiryYMD)
	if err != nil {
		return unavailableIV("unavailable")
	}
	reqID, key, err := c.SubscribeOptionIVKeyed(ctx, symbol, expiryT, strike, "C")
	ticket.opened()
	if err != nil {
		return unavailableIV("unavailable")
	}
	// reqID-scoped cancel: sibling expiries of the same underlying run
	// concurrently and must not cancel each other's lines.
	defer c.CancelOptionIV(reqID)

	deadline := time.Now().Add(perStrikeTimeout)
	poll := time.NewTicker(75 * time.Millisecond)
	defer poll.Stop()
	for {
		if iv, ok := c.OptionIV(key); ok && iv > 0 {
			v := iv
			return expiryIV{
				IV:      &v,
				Status:  "ok",
				Source:  "live_model",
				Quality: "live_model",
				AsOf:    time.Now(),
			}
		}
		if time.Now().After(deadline) {
			return unavailableIV("timeout")
		}
		select {
		case <-ctx.Done():
			return unavailableIV("timeout")
		case <-poll.C:
		}
	}
}

func flagRepeatedIV(symbol string, rows []rpc.ChainExpiry) []rpc.DataWarning {
	type bucket struct {
		count int
		iv    float64
	}
	counts := make(map[string]bucket)
	for _, row := range rows {
		if row.IV == nil || *row.IV <= 0 {
			continue
		}
		key := fmt.Sprintf("%.6f", *row.IV)
		b := counts[key]
		b.count++
		b.iv = *row.IV
		counts[key] = b
	}
	var out []rpc.DataWarning
	for key, b := range counts {
		if b.count < 3 {
			continue
		}
		for i := range rows {
			if rows[i].IV == nil || fmt.Sprintf("%.6f", *rows[i].IV) != key {
				continue
			}
			rows[i].IVQuality = "reused_fallback"
		}
		out = append(out, rpc.DataWarning{
			Code:     "repeated_expiry_iv",
			Scope:    symbol,
			Severity: "data_quality",
			Message:  fmt.Sprintf("ATM IV %.1f%% repeated across %d expiries.", b.iv*100, b.count),
			Impact:   "IBKR may have reused a fallback/model value; term-structure and LEAPS-vs-stock decisions are degraded.",
			Action:   "Inspect the strike grid for live bid/ask before using these IVs for structure selection.",
		})
	}
	return out
}
