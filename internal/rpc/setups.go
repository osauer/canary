// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// MethodSetupsEvaluate evaluates observed entry evidence without changing policy.
const MethodSetupsEvaluate = "setups.evaluate"

// SetupSpec is [canaryrpc.SetupSpec].
type SetupSpec = canaryrpc.SetupSpec

// NormalizeSetupSpec validates the small volume-turn contract and fills defaults.
func NormalizeSetupSpec(s SetupSpec) (SetupSpec, error) {
	if s.Version == 0 {
		s.Version = 1
	}
	if s.Template == "" {
		s.Template = "volume_turn_v1"
	}
	if s.SpikeMultiple == 0 {
		s.SpikeMultiple = 3
	}
	if s.ResponseBars == 0 {
		s.ResponseBars = 2
	}
	if s.BaselineSessions == 0 {
		s.BaselineSessions = 20
	}
	if s.Version != 1 || s.Template != "volume_turn_v1" {
		return s, fmt.Errorf("unsupported setup version or template")
	}
	if strings.TrimSpace(s.Revision) == "" || len(s.Revision) > 128 {
		return s, fmt.Errorf("spec revision is required (at most 128 bytes)")
	}
	for _, r := range s.Revision {
		if r < 33 || r > 126 {
			return s, fmt.Errorf("spec revision must be a printable token")
		}
	}
	if math.IsNaN(s.SpikeMultiple) || math.IsInf(s.SpikeMultiple, 0) || s.SpikeMultiple < 1 || s.SpikeMultiple > 100 {
		return s, fmt.Errorf("spike_multiple must be finite and between 1 and 100")
	}
	if s.ResponseBars < 1 || s.ResponseBars > 6 {
		return s, fmt.Errorf("response_bars must be between 1 and 6")
	}
	if s.BaselineSessions != 20 {
		return s, fmt.Errorf("volume_turn_v1 requires 20 baseline sessions")
	}
	return s, nil
}

// SetupEvaluateParams is [canaryrpc.SetupEvaluateParams].
type SetupEvaluateParams = canaryrpc.SetupEvaluateParams

// NormalizeSetupEvaluateParams refuses unsupported instruments and future clocks.
func NormalizeSetupEvaluateParams(p SetupEvaluateParams, now time.Time) (SetupEvaluateParams, error) {
	var err error
	p.Spec, err = NormalizeSetupSpec(p.Spec)
	if err != nil {
		return p, err
	}
	if p.Contract.Symbol, err = normalizeSetupSymbol(p.Contract.Symbol); err != nil {
		return p, err
	}
	if p.Contract.SecType == "" {
		p.Contract.SecType = "STK"
	}
	if p.Contract.Exchange == "" {
		p.Contract.Exchange = "SMART"
	}
	if p.Contract.Currency == "" {
		p.Contract.Currency = "USD"
	}
	if p.Contract.SecType != "STK" || p.Contract.Currency != "USD" || p.Contract.ConID < 0 || p.Contract.ConID > math.MaxInt32 {
		return p, fmt.Errorf("setups currently supports US USD stocks only")
	}
	if !p.At.IsZero() && (p.At.After(now) || p.At.Before(now.AddDate(-1, 0, 0))) {
		return p, fmt.Errorf("at must be within the preceding year and not in the future")
	}
	return p, nil
}

// normalizeSetupSymbol upper-cases one printable ASCII underlying token.
func normalizeSetupSymbol(symbol string) (string, error) {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" || len(symbol) > 32 || strings.ContainsAny(symbol, "\r\n\t, ") {
		return symbol, fmt.Errorf("one underlying symbol is required")
	}
	for _, r := range symbol {
		if r < 33 || r > 126 {
			return symbol, fmt.Errorf("underlying symbol must be a printable ASCII token")
		}
	}
	return symbol, nil
}

// SetupBar is [canaryrpc.SetupBar].
type SetupBar = canaryrpc.SetupBar

// SetupUsual is [canaryrpc.SetupUsual].
type SetupUsual = canaryrpc.SetupUsual

// SetupTraceStep is [canaryrpc.SetupTraceStep].
type SetupTraceStep = canaryrpc.SetupTraceStep

// SetupRecentSession is [canaryrpc.SetupRecentSession].
type SetupRecentSession = canaryrpc.SetupRecentSession

// SetupBaseline is [canaryrpc.SetupBaseline].
type SetupBaseline = canaryrpc.SetupBaseline

// SetupFeatures is [canaryrpc.SetupFeatures].
type SetupFeatures = canaryrpc.SetupFeatures

// SetupResult is [canaryrpc.SetupResult].
type SetupResult = canaryrpc.SetupResult
