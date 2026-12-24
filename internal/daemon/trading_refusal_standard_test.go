// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !trading

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A program tells a build that cannot trade from any other refusal by the
// reason.
func TestTheStandardBuildSaysItCannotTrade(t *testing.T) {
	s := &Server{}
	_, place := s.handleOrderPlace(t.Context(), nil)
	_, modify := s.handleOrderModify(t.Context(), nil)
	_, cancel := s.handleOrderCancel(t.Context(), nil)
	for name, err := range map[string]error{"place": place, "modify": modify, "cancel": cancel} {
		if got := failureOf(err); got.Code != rpc.CodeTradingDisabled || got.Reason != refusalReasonTradingDisabled {
			t.Errorf("%s: %+v, want code and reason trading_disabled", name, got)
		}
	}
}
