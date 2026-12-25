// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/gammazero"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func fetchRegimeGamma(ctx context.Context, s *Server) rpc.RegimeGammaZero {
	out := rpc.RegimeGammaZero{Notes: regimecore.GammaNotes()}
	// Reuse the existing handler: daemon startup normally prewarms the cache,
	// and kickOrJoin owns any needed RTH refresh. WaitMs=0 returns the served
	// last-good immediately while a 15-minute soft-TTL refresh runs behind it;
	// without a last-good it returns the current cold/computing state.
	envelope, err := s.handleGammaZeroSPX(ctx, &rpc.Request{
		Method: rpc.MethodGammaZeroSPX,
		Params: json.RawMessage(`{}`),
	})
	if err != nil {
		out.Status = rpc.RegimeStatusError
		out.Envelope = rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusError, Error: err.Error()}
		return out
	}
	out.Envelope = *envelope
	switch envelope.Status {
	case rpc.GammaZeroStatusReady:
		out.Status = rpc.RegimeStatusOK
		// Cadence-relative staleness: gamma is intraday-capable during
		// option RTH and its inputs roll at the open (the cached profile
		// still contains the prior day's now-expired 0DTE exposure), so a
		// compute from a prior NY TRADING DATE is overdue — status stale,
		// band still visible for awareness, never confirmation-eligible.
		// A Friday-evening compute read on Saturday stays fresh: no newer
		// observation can exist until Monday. This closes the path where a
		// 22:19-prior-evening cache confirmed "contemporaneous" stress.
		if envelope.Result != nil && !envelope.Result.AsOf.IsZero() &&
			regimecore.NYTradingSessionKey(marketcal.NYTime(envelope.Result.AsOf)) != regimecore.NYTradingSessionKey(regimecore.NYDateNow()) {
			out.Status = rpc.RegimeStatusStale
		}
		if envelope.Result != nil {
			// Both scalars derive from the same compute, so AsOf is the
			// compute's completion timestamp. ZeroGamma is modelled (the
			// BS sweep's interpolation); GammaTotalAbs is the firmer
			// sign-agnostic notional aggregated from OI+IV observations
			// — still an estimate because per-leg coverage varies.
			//
			// When DerivedIVLegs == PricedLegCount, every IV in the compute came
			// from the BS-IV Newton-Raphson fallback against option quote
			// mids or prior-session closes. The Source string disclosure
			// surfaces that to the --explain reader without making the
			// fallback look like a live model tick.
			source := envelope.Result.Method
			if r := envelope.Result; r.DerivedIVLegs > 0 && r.DerivedIVLegs == r.PricedLegCount {
				source = r.Method + " · BS-IV from option quote/close fallback"
			}
			out.ZeroGammaQuality = regimecore.ModelledQuality(gammazero.InputAsOf(envelope.Result), source)
			out.GammaTotalAbsQuality = regimecore.DerivedQuality(envelope.Result.AsOf, "BS-sweep |Γ|·OI·spot²")
			if envelope.Result.Scope != rpc.GammaZeroScopeCombined {
				out.HorizonAgreement = gammazero.HorizonAgreement(envelope.Result)
			}
		}
	case rpc.GammaZeroStatusComputing:
		out.Status = rpc.RegimeStatusComputing
	case rpc.GammaZeroStatusCold:
		// Cold means no usable last-good exists and no compute is in flight.
		// Automatic refresh is deliberately not due off-hours, so map it to
		// Unavailable just as breadth maps its own cold state below.
		out.Status = rpc.RegimeStatusUnavailable
	case rpc.GammaZeroStatusError:
		out.Status = rpc.RegimeStatusError
	default:
		out.Status = rpc.RegimeStatusError
	}
	return out
}

// regimeDependencyWarnf is the production logWarnf. A regime input that fails
// while the gateway outage owner holds an incident (transport loss, pending
// dial, backend-link loss and its restore settle) is that outage's symptom:
// it logs at debug through logGatewayDependency and warns otherwise: 3 of 4
// regime dependency warnings once landed within 10 s of a backend-link loss
// the connector had already announced. Dependents of an owned outage log
// through the owner.
func (s *Server) regimeDependencyWarnf(format string, args ...any) {
	if s.logGatewayDependency(fmt.Sprintf(format, args...)) || s.logger == nil {
		return
	}
	s.logger.Warnf(format, args...)
}
