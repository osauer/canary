// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// FXResult is the cached completed-day FX attribution returned by
// canary_reporting_fx. It contains no account identity or position details.
type FXResult = canaryrpc.FXResult

// FXDay is a reconciled daily contribution or a dated evidence gap.
type FXDay = canaryrpc.FXDay

// FXPeriod is a complete period total or an explicit coverage failure.
type FXPeriod = canaryrpc.FXPeriod

// FXBackfill is the background statement acquisition progress.
type FXBackfill = canaryrpc.FXBackfill

// ValidateFXResult checks the versioned, finite, missing-aware FX contract.
func ValidateFXResult(result FXResult) error { return rpc.ValidateFXResult(result) }
