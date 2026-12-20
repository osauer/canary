// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// A broker-state feed that warned about a blocked streak warns when the
// streak ends, so the daemon's log (warn level) shows both ends of the
// episode. A streak that stayed in debug because the Gateway outage owns it
// closes without a warning. Owner, 2026-12-20 08:04 CET: "Fix it" (the
// recovery lines were written at info and never reached the log).
func TestBlockedRefreshStreakEndIsLoggedAtTheLevelItStarted(t *testing.T) {
	blocked := []rpc.TradingBlocker{{Code: "positions_unavailable"}}
	gatewayOnly := []rpc.TradingBlocker{{Code: "account_unavailable"}}
	feeds := []struct {
		name   string
		prefix string
		note   func(s *Server, now func() time.Time, blockers []rpc.TradingBlocker)
	}{
		{"proposals", "trade proposals: refresh recovered after", func() func(*Server, func() time.Time, []rpc.TradingBlocker) {
			var e *proposalEngine
			return func(s *Server, now func() time.Time, blockers []rpc.TradingBlocker) {
				if e == nil || e.server != s {
					e = &proposalEngine{server: s, now: now}
				}
				e.noteRefreshOutcome(rpc.TradeProposalSnapshot{AsOf: now(), Blockers: blockers}, nil)
			}
		}()},
		{"opportunities", "opportunities: refresh recovered after", func() func(*Server, func() time.Time, []rpc.TradingBlocker) {
			var e *opportunityEngine
			return func(s *Server, now func() time.Time, blockers []rpc.TradingBlocker) {
				if e == nil || e.server != s {
					e = &opportunityEngine{server: s, now: now}
				}
				e.noteRefreshOutcome(rpc.OpportunitySnapshot{AsOf: now(), Blockers: blockers}, nil)
			}
		}()},
	}
	for _, feed := range feeds {
		t.Run(feed.name, func(t *testing.T) {
			at := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
			now := func() time.Time { return at }

			var buf bytes.Buffer
			s := &Server{logger: NewLogger(&buf, "warn"), now: now}
			for range proposalRefreshWarnStreak {
				feed.note(s, now, blocked)
				at = at.Add(time.Minute)
			}
			if !strings.Contains(buf.String(), "refresh blocked") {
				t.Fatalf("a blocked streak did not warn:\n%s", buf.String())
			}
			feed.note(s, now, nil)
			if !strings.Contains(buf.String(), feed.prefix+" 3 blocked attempts over 3m0s") {
				t.Fatalf("the end of a warned streak is missing from a warn-level log:\n%s", buf.String())
			}

			buf.Reset()
			s = &Server{logger: NewLogger(&buf, "warn"), now: now}
			s.gatewayLog.Observe(at)
			for range proposalRefreshWarnStreak {
				feed.note(s, now, gatewayOnly)
				at = at.Add(time.Minute)
			}
			feed.note(s, now, nil)
			if buf.Len() != 0 {
				t.Fatalf("a streak the Gateway outage owns logged at warn:\n%s", buf.String())
			}
		})
	}
}
