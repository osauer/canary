// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammazero"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Shutdown closes daemon.db right after stopServerContextAndWait. A compute
// still unwinding then would write to a closed store, so the barrier waits for
// it like for every other daemon worker.
func TestShutdownWaitsForTheGammaCompute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Server{logger: NewLogger(t.Output(), "error")}
		s.serverCtx, s.serverCancel = context.WithCancel(t.Context())
		deps := s.gammaDeps()
		deps.Connector = func(string) *ibkrlib.Connector { return nil }
		var unwound bool
		deps.HoldUnderlying = func(ctx context.Context, _ string) (func(), error) {
			<-ctx.Done()
			time.Sleep(time.Second) // the compute's own cleanup
			unwound = true
			return nil, ctx.Err()
		}
		s.gamma = gammazero.New("", deps)
		s.gamma.Start(s.serverCtx)
		if _, err := s.gamma.Read(t.Context(), nil, rpc.GammaZeroSPXParams{Force: true}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		s.stopServerContextAndWait()
		if !unwound {
			t.Fatal("shutdown went on while the gamma compute was still running")
		}
		if s.gamma.IsComputing() {
			t.Fatal("a gamma compute is still marked running after shutdown")
		}
	})
}
