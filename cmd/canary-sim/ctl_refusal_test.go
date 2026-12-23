// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A control command that cannot be applied says why; a holding set and
// removed, and cash set, read back from the book.
func TestControlRefusalsAndBookEdits(t *testing.T) {
	now := time.Now()
	sim := twssim.Start(t, twssim.Options{Book: twssim.OptionsBook(now)})
	for _, tc := range []struct{ args, want string }{
		{"", "canary-sim ctl -dir DIR COMMAND"},
		{"nonsense", `unknown command "nonsense"`},
		{"quote SYNA", "quote needs 2 arguments"},
		{"quote SYNA x", `parsing "x"`},
		{"feed SYNA", "feed needs 2 arguments"},
		{"spread SYNQ 1", "SYNQ is not a listed stock"},
		{"spread SYNA x", `parsing "x"`},
		{"outside-order 900001 buy 1", "outside-order needs 4 arguments"},
		{"outside-order SYNA buy 1 10", `parsing "SYNA"`},
		{"outside-order 900001 buy x 10", `parsing "x"`},
		{"transmit", "transmit needs 1 arguments"},
		{"transmit x", `parsing "x"`},
		{"churn 0", "churn needs a positive count"},
		{"fault", "fault needs 1 arguments"},
		{"cancel-confirm x", `parsing "x"`},
		{"link", "link needs 1 arguments"},
		{"fill x", `parsing "x"`},
		{"fill 1 y", `parsing "y"`},
		{"cash EUR", "cash needs 2 arguments"},
		{"cash EUR x", `parsing "x"`},
		{"position SYNQ x", `parsing "x"`},
		{"position SYNQ 1", "SYNQ is not a listed stock"},
		{"position 1 1", "contract 1 is not listed"},
		{"options SYNQ", "SYNQ is not a listed stock"},
		{"options SYNA x", `parsing "x"`},
		{"account", "account needs 1 arguments"},
	} {
		if _, err := control(sim, strings.Fields(tc.args), now); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want %q", tc.args, err, tc.want)
		}
	}
	for _, args := range []string{"position SYNA 7 12.5", "cash eur 1234.5", "options SYNA 40 45", "fault reject 201 0 no margin", "frames 999999", "orders", "churn 1", "tick", "endday"} {
		if _, err := control(sim, strings.Fields(args), now); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
	if got := sim.Book().Cash("EUR"); got != 1234.5 {
		t.Errorf("cash EUR = %v", got)
	}
	f, err := control(sim, strings.Fields("fault partial 0 2 half of it"), now)
	if want := (twssim.Fault{Kind: "partial", Quantity: 2, Message: "half of it"}); err != nil || f != want {
		t.Errorf("fault = %+v, %v, want %+v", f, err, want)
	}
}
