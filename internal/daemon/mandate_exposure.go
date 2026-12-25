// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

// mandateExposure is the exposure view (mandatebook.Exposure) of a current
// positions read under the rulebook's premium limits and the order limits'
// current net liquidation reading.
func (s *Server) mandateExposure(pos *rpc.PositionsResult, verdict *mandate.Verdict, base string, now time.Time) *rpc.MandateExposureView {
	if pos == nil {
		return nil
	}
	pol := s.rulebookPolicy()
	stage, carried := s.rulebookRegimeStage(pol, now)
	return mandatebook.Exposure(pos, verdict, base, pol, stage.Bucket, carried, s.currentOrderLimitsNLV(base, now))
}

// mandatePremiumPct words a premium share for a refusal.
func mandatePremiumPct(v float64) string {
	return fmt.Sprintf("%.1f%%", v)
}
