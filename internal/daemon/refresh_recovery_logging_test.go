// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A broker-state feed that warned about a blocked streak warns when the
// streak ends, so the daemon's log (warn level) shows both ends of the
// episode. A streak that stayed in debug because the Gateway outage owns it
// closes without a warning. Written at info, the recovery lines never reached
// the log.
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
			s.gateway.gatewayLog.Observe(at)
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

// A blocked refresh drops the engine lock while it asks whether the Gateway
// outage owns the symptom. A concurrent refresh that lands in that gap
// closes the streak and logs its recovery; the blocked attempt must then
// stay quiet, not warn after the recovery and leave the streak marked as
// warned, which made a later, unrelated streak close with a warning it never
// opened. The backend-link probe inside logGatewayDependency stands in for
// the concurrent caller, so the interleaving is deterministic.
func TestBlockedRefreshWarnSkipsAStreakClosedWhileUnlocked(t *testing.T) {
	gatewayOnly := []rpc.TradingBlocker{{Code: "account_unavailable"}}
	type feed struct {
		note   func(blockers []rpc.TradingBlocker)
		warned func() bool
	}
	build := func(s *Server, now func() time.Time) []feed {
		pe := &proposalEngine{server: s, now: now}
		oe := &opportunityEngine{server: s, now: now}
		return []feed{
			{func(b []rpc.TradingBlocker) {
				pe.noteRefreshOutcome(rpc.TradeProposalSnapshot{AsOf: now(), Blockers: b}, nil)
			}, func() bool { pe.mu.Lock(); defer pe.mu.Unlock(); return pe.refreshFailWarned }},
			{func(b []rpc.TradingBlocker) {
				oe.noteRefreshOutcome(rpc.OpportunitySnapshot{AsOf: now(), Blockers: b}, nil)
			}, func() bool { oe.mu.Lock(); defer oe.mu.Unlock(); return oe.refreshFailWarned }},
		}
	}
	for i, name := range []string{"proposals", "opportunities"} {
		t.Run(name, func(t *testing.T) {
			at := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
			now := func() time.Time { return at }
			var buf bytes.Buffer
			s := &Server{logger: NewLogger(&buf, "warn"), now: now}
			f := build(s, now)[i]

			// The probe runs inside logGatewayDependency with the engine
			// unlocked: on the first call, a concurrent refresh succeeds.
			interleave, linkDown := true, false
			s.testSeams.backendLink = func() ibkrlib.BackendLinkReport {
				if interleave {
					interleave = false
					f.note(nil)
				}
				return ibkrlib.BackendLinkReport{Down: linkDown}
			}
			for range proposalRefreshWarnStreak {
				f.note(gatewayOnly)
				at = at.Add(time.Minute)
			}
			if strings.Contains(buf.String(), "refresh blocked") {
				t.Fatalf("a streak closed while unlocked still warned after its recovery:\n%s", buf.String())
			}
			if f.warned() {
				t.Fatal("a closed streak left the engine marked as warned")
			}

			// A later streak the Gateway outage owns stays in debug and so
			// must close without a warning.
			linkDown = true
			for range proposalRefreshWarnStreak {
				f.note(gatewayOnly)
				at = at.Add(time.Minute)
			}
			f.note(nil)
			if buf.Len() != 0 {
				t.Fatalf("an unwarned streak closed with a warning:\n%s", buf.String())
			}
		})
	}
}
