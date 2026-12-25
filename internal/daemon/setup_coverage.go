// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"

	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// setupCoverageStore is where coverage persists, nil until daemon.db is attached.
func (s *Server) setupCoverageStore() setuprecord.CoverageStore {
	if s.testSeams.setupCoverageStoreForTest != nil {
		return s.testSeams.setupCoverageStoreForTest
	}
	if s.coreStore != nil {
		return s.coreStore
	}
	return nil
}

// handleSetupsCoverage reads retained coverage. It needs no gateway and
// changes nothing.
func (s *Server) handleSetupsCoverage(ctx context.Context, req *rpc.Request) (*rpc.SetupCoverageResult, error) {
	var p rpc.SetupCoverageParams
	if err := decodeFor(api.SetupsCoverage, req.Params, &p); err != nil {
		return nil, err
	}
	p, err := rpc.NormalizeSetupCoverageParams(p)
	if err != nil {
		return nil, errBadRequest(err.Error())
	}
	return s.setups.setupCoverage.Report(ctx, s.setupCoverageStore(), p, s.setupClock())
}

// setupCoverageLog says a failing or recovered write in the daemon's log.
func (s *Server) setupCoverageLog() setuprecord.CoverageLog {
	return setuprecord.CoverageLog{Warnf: s.warnf, Infof: s.infof}
}
