// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// silentRegimeReads is a connected broker whose lines deliver no tick. Its
// daily bars are bars for every instrument.
type silentRegimeReads struct {
	broker.Reads
	bars []broker.Bar
}

func (silentRegimeReads) BriefQuote(context.Context, broker.Instrument, []string, time.Duration, func(broker.BriefQuote) bool) (broker.BriefQuote, error) {
	return broker.BriefQuote{}, nil
}

func (r silentRegimeReads) DailyBars(context.Context, broker.Instrument, int) ([]broker.Bar, error) {
	return r.bars, nil
}

// readSilentRegime reads the six rows the reader owns.
func readSilentRegime(t *testing.T, deps *regimecore.Reader) *rpc.RegimeSnapshotResult {
	t.Helper()
	got := deps.Read(t.Context(),
		func(context.Context) rpc.RegimeGammaZero { return rpc.RegimeGammaZero{} },
		func(context.Context) rpc.RegimeBreadth { return rpc.RegimeBreadth{} },
		func() string { return "deadline" })
	if !got.Complete {
		t.Fatal("the regime read did not complete")
	}
	return got.Snapshot
}
