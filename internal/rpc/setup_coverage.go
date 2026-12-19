// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// MethodSetupsCoverage reads how live setup evaluations covered each session.
const MethodSetupsCoverage = "setups.coverage"

// SetupCoverageParams is [canaryrpc.SetupCoverageParams].
type SetupCoverageParams = canaryrpc.SetupCoverageParams

// NormalizeSetupCoverageParams validates the session date and symbol filter.
func NormalizeSetupCoverageParams(p SetupCoverageParams) (SetupCoverageParams, error) {
	p.Session = strings.TrimSpace(p.Session)
	if p.Session != "" {
		d, err := time.Parse(time.DateOnly, p.Session)
		if err != nil || d.Format(time.DateOnly) != p.Session {
			return p, fmt.Errorf("session must be a YYYY-MM-DD market session date")
		}
	}
	if strings.TrimSpace(p.Symbol) == "" {
		p.Symbol = ""
		return p, nil
	}
	symbol, err := normalizeSetupSymbol(p.Symbol)
	if err != nil {
		return p, err
	}
	p.Symbol = symbol
	return p, nil
}

// SetupCoverageResult is [canaryrpc.SetupCoverageResult].
type SetupCoverageResult = canaryrpc.SetupCoverageResult

// SetupCoverageContract is [canaryrpc.SetupCoverageContract].
type SetupCoverageContract = canaryrpc.SetupCoverageContract
