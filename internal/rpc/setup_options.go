// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// MethodSetupsOptions discovers standard calls without preparing an order.
const MethodSetupsOptions = "setups.options"

// SetupOptionsParams is [canaryrpc.SetupOptionsParams].
type SetupOptionsParams = canaryrpc.SetupOptionsParams

// NormalizeSetupOptionsParams limits discovery to exact US stock underlyings.
func NormalizeSetupOptionsParams(p SetupOptionsParams, now time.Time) (SetupOptionsParams, error) {
	base, err := NormalizeSetupEvaluateParams(SetupEvaluateParams{Spec: SetupSpec{Revision: "option-discovery"}, Contract: p.Underlying}, now)
	if err != nil {
		return p, err
	}
	p.Underlying = base.Contract
	if p.Underlying.ConID <= 0 || p.Underlying.Exchange != "SMART" || p.Underlying.Expiry != "" || p.Underlying.Right != "" || p.Underlying.Strike != 0 {
		return p, fmt.Errorf("option discovery requires an exact SMART USD stock underlying")
	}
	if p.Expiry != "" {
		loc, err := time.LoadLocation("America/New_York")
		if err != nil {
			return p, err
		}
		d, err := time.ParseInLocation("20060102", p.Expiry, loc)
		if err != nil || d.Format("20060102") != p.Expiry || p.Expiry < now.In(loc).Format("20060102") {
			return p, fmt.Errorf("expiry must be a current or future YYYYMMDD date")
		}
	}
	if p.Strike != nil && (p.Expiry == "" || *p.Strike <= 0 || math.IsNaN(*p.Strike) || math.IsInf(*p.Strike, 0)) {
		return p, fmt.Errorf("strike requires an expiry and a finite positive value")
	}
	return p, nil
}

// SetupOptionExpiry is [canaryrpc.SetupOptionExpiry].
type SetupOptionExpiry = canaryrpc.SetupOptionExpiry

// SetupOptionCall is [canaryrpc.SetupOptionCall].
type SetupOptionCall = canaryrpc.SetupOptionCall

// Setup option quote statuses. Listed strike rows are not_requested; only the
// exact selected call carries a quote object, which is quoted or missing.
const (
	SetupQuoteQuoted       = "quoted"
	SetupQuoteMissing      = "missing"
	SetupQuoteNotRequested = "not_requested"
)

// SetupOptionQuote is [canaryrpc.SetupOptionQuote].
type SetupOptionQuote = canaryrpc.SetupOptionQuote

// SetupOptionPriceIncrement is [canaryrpc.SetupOptionPriceIncrement].
type SetupOptionPriceIncrement = canaryrpc.SetupOptionPriceIncrement

// SetupOptionsResult is [canaryrpc.SetupOptionsResult].
type SetupOptionsResult = canaryrpc.SetupOptionsResult
