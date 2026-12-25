// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestChainFetchRefusesWidthAboveTheLineCap(t *testing.T) {
	src := Source{Connector: func() *ibkrlib.Connector { return nil }, Unavailable: func() error { return ibkrlib.ErrIBKRUnavailable }, Clock: time.Now}
	for _, p := range []rpc.ChainFetchParams{
		{Symbol: "SYNA", Expiry: "2030-01-18", Width: maxWidth + 1},
		{Symbol: "SYNA", Expiry: "2030-01-18", Width: -1},
		{Symbol: "SYNA", Expiry: "2030-01-18", Width: 5, CenterStrike: -90},
	} {
		_, err := src.Fetch(t.Context(), p)
		if _, bad := errors.AsType[*rpc.BadRequest](err); !bad {
			t.Fatalf("%+v: err %v, want a bad request", p, err)
		}
	}
	_, err := src.Fetch(t.Context(), rpc.ChainFetchParams{Symbol: "SYNA", Expiry: "2030-01-18", Width: maxWidth, CenterStrike: 90})
	if _, bad := errors.AsType[*rpc.BadRequest](err); bad || err == nil {
		t.Fatalf("width %d refused or served without a broker: %v", maxWidth, err)
	}
}

// resolvedExpiry is a cache whose bulk lookup of the expiry has run: 50 is
// listed, 52.5 is not.
type resolvedExpiry struct{ t *testing.T }

func (r resolvedExpiry) IsOptionChainPrewarmed(_, _, _ string) bool { return true }
func (r resolvedExpiry) IsOptionContractCached(_, _, _ string, strike float64, _ string) bool {
	return strike == 50
}
func (r resolvedExpiry) PrewarmOptionChain(context.Context, string, []string, string, time.Duration) []ibkrlib.PrewarmOptionChainResult {
	r.t.Fatal("a resolved expiry was looked up again")
	return nil
}

// A window may name a strike the resolved expiry does not list; that is no
// reason to look the expiry up again.
func TestPrewarmSkipsAnExpiryAlreadyResolved(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if !prewarm(cancelled, resolvedExpiry{t}, "SYNA", "SYNA", "20300118", []rpc.ChainStrike{{Strike: 52.5}}, true, true) {
		t.Fatal("prewarm did not short-circuit for an already-prewarmed expiry")
	}
}
