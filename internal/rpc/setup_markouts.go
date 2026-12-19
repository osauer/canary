// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// MethodSetupsMarkouts reads scheduled, captured and missing entry markouts.
const MethodSetupsMarkouts = "setups.markouts"

// SetupMarkoutsKind labels every markout read as an entry diagnostic.
const SetupMarkoutsKind = "entry_diagnostic"

// Setup markout horizons. T30 is thirty regular-session minutes after the
// fill on the exchange calendar; NextClose is the scheduled close of the first
// regular session that opens after the fill.
const (
	SetupMarkoutHorizonT30       = "t30"
	SetupMarkoutHorizonNextClose = "next_close"
)

// Setup markout target states. Missing is terminal and never carries prices.
const (
	SetupMarkoutPending  = "pending"
	SetupMarkoutCaptured = "captured"
	SetupMarkoutMissing  = "missing"
)

// SetupMarkoutTarget is [canaryrpc.SetupMarkoutTarget].
type SetupMarkoutTarget = canaryrpc.SetupMarkoutTarget

// SetupMarkoutsParams is [canaryrpc.SetupMarkoutsParams].
type SetupMarkoutsParams = canaryrpc.SetupMarkoutsParams

// NormalizeSetupMarkoutsParams trims and validates the read filters.
func NormalizeSetupMarkoutsParams(p SetupMarkoutsParams) (SetupMarkoutsParams, error) {
	p.OrderRef = strings.TrimSpace(p.OrderRef)
	p.Since = strings.TrimSpace(p.Since)
	p.Symbol = strings.ToUpper(strings.TrimSpace(p.Symbol))
	if len(p.OrderRef) > 128 || len(p.Symbol) > 32 {
		return p, fmt.Errorf("order_ref or symbol is too long")
	}
	if _, err := SetupMarkoutsSince(p.Since); err != nil {
		return p, err
	}
	return p, nil
}

// SetupMarkoutsSince resolves Since to its New York midnight; empty is zero.
func SetupMarkoutsSince(since string) (time.Time, error) {
	if since == "" {
		return time.Time{}, nil
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.Time{}, err
	}
	day, err := time.ParseInLocation(time.DateOnly, since, loc)
	if err != nil || day.Format(time.DateOnly) != since {
		return time.Time{}, fmt.Errorf("since must be a YYYY-MM-DD date")
	}
	return day, nil
}

// SetupMarkoutsClock is [canaryrpc.SetupMarkoutsClock].
type SetupMarkoutsClock = canaryrpc.SetupMarkoutsClock

// SetupMarkoutsResult is [canaryrpc.SetupMarkoutsResult].
type SetupMarkoutsResult = canaryrpc.SetupMarkoutsResult
