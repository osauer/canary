// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// DeltaBand is one horizon's delta range and the delta selection aims
// at, as the opportunity policy's [add] table sets them (Side); a put's
// is written without its sign.
type DeltaBand struct{ Min, Max, Target float64 }

func (b DeltaBand) holds(delta float64) bool { return delta >= b.Min && delta <= b.Max }

// RPC is the band as a reply carries it.
func (b DeltaBand) RPC() *rpc.AddDeltaBand {
	return &rpc.AddDeltaBand{Min: b.Min, Max: b.Max, Target: b.Target}
}

// HorizonExpiry is the listed expiry nearest a horizon within its range of days,
// and its days from now in New York; empty when none is listed.
func HorizonExpiry(expiries []rpc.SetupOptionExpiry, target, minDTE, maxDTE int, now time.Time) (string, int) {
	loc := marketcal.NewYork()
	day := now.In(loc).Format("20060102")
	today, _ := time.Parse("20060102", day)
	best, dte, distance := "", 0, 10000
	for _, e := range expiries {
		date, err := time.Parse("20060102", e.Date)
		if err != nil {
			continue
		}
		n := int(date.Sub(today).Hours() / 24)
		delta := int(math.Abs(float64(n - target)))
		if n >= minDTE && n <= maxDTE && (delta < distance || delta == distance && e.Date < best) {
			best, dte, distance = e.Date, n, delta
		}
	}
	return best, dte
}

// Side is one side of the picker as the policy in force sets it.
type Side struct {
	Right    string // C or P
	Horizons []policyfiles.AddHorizon
	Now      func() time.Time // the clock evidence is judged on
}

// Word names the side in a sentence.
func (a Side) Word() string {
	if a.Right == "P" {
		return "put"
	}
	return "call"
}

// Title is the capitalised noun the picker's messages start with.
func (a Side) Title() string { return strings.ToUpper(a.Word()[:1]) + a.Word()[1:] }

// HorizonDays are the horizons by the days that name them.
func (a Side) HorizonDays() []int {
	out := make([]int, len(a.Horizons))
	for i, h := range a.Horizons {
		out[i] = h.Days
	}
	return out
}

// BandForDTE is the band of the horizon whose dte holds the days; below the
// first horizon the first, past or between horizons the nearest earlier one.
func (a Side) BandForDTE(dte int) DeltaBand {
	if len(a.Horizons) == 0 {
		return DeltaBand{}
	}
	pick := a.Horizons[0]
	for _, h := range a.Horizons {
		if dte >= h.DTE[0] {
			pick = h
		}
	}
	return DeltaBand{pick.Delta[0], pick.Delta[1], pick.Target}
}

// BandFor reads a contract's band from its expiry. A contract without a
// readable expiry keeps the first horizon's band.
func (a Side) BandFor(c *rpc.ContractParams) DeltaBand {
	if c == nil {
		return a.BandForDTE(0)
	}
	_, dte := HorizonExpiry([]rpc.SetupOptionExpiry{{Date: c.Expiry}}, 0, 0, 10000, a.Now())
	return a.BandForDTE(dte)
}

// size is the delta the bands judge: a put's without its sign.
func (a Side) size(delta float64) float64 {
	if a.Right == "P" {
		return math.Abs(delta)
	}
	return delta
}

func (a Side) holds(c *rpc.ContractParams, delta float64) bool {
	if a.Right == "P" && delta > 0 {
		return false
	}
	return a.BandFor(c).holds(a.size(delta))
}
