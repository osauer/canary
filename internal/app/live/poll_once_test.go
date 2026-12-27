// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package live

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/app/daemonclient"
	"github.com/osauer/canary/v5/internal/rpc"
)

// refreshClient answers every read of one refresh the same way (a value, a
// missing value, or an error) and records the order of the reads.
type refreshClient struct {
	daemonclient.Client
	answer    string
	stressErr error
	calls     []string
}

func refreshAnswer[T any](c *refreshClient, name string, value *T) (*T, error) {
	c.calls = append(c.calls, name)
	switch c.answer {
	case "error":
		return nil, errors.New("fixture")
	case "missing":
		return nil, nil
	}
	return value, nil
}

func (c *refreshClient) Status(context.Context) (*rpc.HealthResult, error) {
	return refreshAnswer(c, "status", &rpc.HealthResult{})
}
func (c *refreshClient) MarketCalendar(context.Context) (*rpc.MarketCalendarResult, error) {
	return refreshAnswer(c, "calendar", &rpc.MarketCalendarResult{})
}
func (c *refreshClient) Account(context.Context) (*rpc.AccountResult, error) {
	return refreshAnswer(c, "account", &rpc.AccountResult{})
}
func (c *refreshClient) Positions(context.Context) (*rpc.PositionsResult, error) {
	return refreshAnswer(c, "positions", &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "SYNA", SecType: "STK", Quantity: 1}}})
}
func (c *refreshClient) MarketEvents(context.Context, rpc.MarketEventsParams) (*rpc.MarketEventsResult, error) {
	return refreshAnswer(c, "market_events", &rpc.MarketEventsResult{})
}
func (c *refreshClient) Quote(_ context.Context, contract rpc.ContractParams) (*rpc.Quote, error) {
	if c.answer == "value" {
		return &rpc.Quote{Symbol: contract.Symbol, Price: new(100.0)}, nil
	}
	return nil, errors.New("fixture")
}
func (c *refreshClient) TradingStatus(context.Context) (*rpc.TradingStatus, error) {
	return refreshAnswer(c, "trading", &rpc.TradingStatus{})
}
func (c *refreshClient) AutoTradeStatus(context.Context) (*rpc.AutoTradeStatus, error) {
	return refreshAnswer(c, "auto_trade", &rpc.AutoTradeStatus{})
}
func (c *refreshClient) TradeProposalsSnapshot(context.Context, rpc.TradeProposalSnapshotParams) (*rpc.TradeProposalSnapshot, error) {
	return refreshAnswer(c, "proposals", &rpc.TradeProposalSnapshot{})
}
func (c *refreshClient) OpportunitiesSnapshot(context.Context, rpc.OpportunitySnapshotParams) (*rpc.OpportunitySnapshot, error) {
	return refreshAnswer(c, "opportunities", &rpc.OpportunitySnapshot{})
}
func (c *refreshClient) Settings(context.Context) (*rpc.PlatformSettings, error) {
	return refreshAnswer(c, "settings", &rpc.PlatformSettings{})
}
func (c *refreshClient) NudgesSnapshot(context.Context) (*rpc.NudgesSnapshotResult, error) {
	return refreshAnswer(c, "nudges", &rpc.NudgesSnapshotResult{})
}
func (c *refreshClient) StressWithRegime(context.Context) (*rpc.StressResult, *rpc.RegimeMonitorResult, error) {
	c.calls = append(c.calls, "stress")
	if c.stressErr != nil {
		return nil, nil, c.stressErr
	}
	if c.answer == "missing" {
		return nil, nil, nil
	}
	return &rpc.StressResult{}, &rpc.RegimeMonitorResult{}, nil
}
func (c *refreshClient) Rules(context.Context) (*rpc.RulesResult, error) {
	return refreshAnswer(c, "rules", &rpc.RulesResult{})
}
func (c *refreshClient) OrdersOpen(context.Context, rpc.OrdersOpenParams) (*rpc.OrdersOpenResult, error) {
	return refreshAnswer(c, "orders_open", &rpc.OrdersOpenResult{})
}
func (c *refreshClient) AlertCandidates(context.Context) (*rpc.AlertCandidateSnapshot, error) {
	return refreshAnswer[rpc.AlertCandidateSnapshot](c, "alert_candidates", nil)
}
func (c *refreshClient) Brief(context.Context) (*rpc.BriefResult, error) {
	return refreshAnswer(c, "brief", &rpc.BriefResult{})
}

// PollOnce is one refresh and a copy of the snapshot it left.
func (s *Service) PollOnce(ctx context.Context) Snapshot {
	s.Refresh(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneSnapshot(s.snapshot)
}

// One refresh reads its sources in a fixed order (rules and open orders ahead
// of the alert candidates composed from them), reports each failed source once
// and in that order, keeps the last good value beside the failure, and
// publishes the broker state before the slower market reads.
func TestPollOnceReadsAndReportsSourcesInOrder(t *testing.T) {
	const allReads = "status calendar account positions market_events trading auto_trade proposals opportunities settings nudges stress rules orders_open alert_candidates brief"
	now := time.Date(2026, 9, 24, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, answer string
		stressErr    error
		// held keeps the value of a first good refresh.
		held                                  bool
		reads, errorSources, events, producer string
	}{
		{name: "current", answer: "value", reads: allReads,
			errorSources: "alert_candidates",
			events:       "status market_calendar account positions snapshot market_events market_quotes trading auto_trade proposals opportunities settings nudges regime stress rules brief snapshot"},
		{name: "missing", answer: "missing", held: true,
			reads:        allReads,
			errorSources: "account positions market_quotes stress regime rules alert_candidates brief",
			events:       "status market_calendar snapshot market_events market_quotes trading auto_trade proposals opportunities settings snapshot",
			producer:     "account positions"},
		{name: "failed", answer: "error", stressErr: errors.New("regime: fixture"), held: true,
			reads:        allReads,
			errorSources: "status calendar account positions market_events market_quotes trading auto_trade proposals opportunities settings stress regime rules alert_candidates brief",
			events:       "market_quotes snapshot"},
		{name: "failed before any good refresh", answer: "error", stressErr: errors.New("stress: fixture"),
			reads:        strings.Replace(allReads, "market_events ", "", 1),
			errorSources: "status calendar account positions market_quotes trading auto_trade proposals opportunities settings stress rules alert_candidates brief",
			events:       "market_quotes snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &refreshClient{answer: "value"}
			s := New(client, time.Second, time.Minute)
			at := now
			s.now = func() time.Time { return at }
			if tc.held {
				s.PollOnce(t.Context())
				at = now.Add(2 * time.Minute)
			}
			client.answer, client.stressErr, client.calls = tc.answer, tc.stressErr, nil
			events, release := s.Subscribe()
			defer release()
			snap := s.PollOnce(t.Context())

			if got := strings.Join(client.calls, " "); got != tc.reads {
				t.Errorf("reads\n got %s\nwant %s", got, tc.reads)
			}
			var failed, published, producer []string
			for _, e := range snap.Errors {
				failed = append(failed, e.Source)
			}
			if got := strings.Join(failed, " "); got != tc.errorSources {
				t.Errorf("errors\n got %s\nwant %s", got, tc.errorSources)
			}
			for len(events) > 0 {
				published = append(published, (<-events).Type)
			}
			if got := strings.Join(published, " "); got != tc.events {
				t.Errorf("events\n got %s\nwant %s", got, tc.events)
			}
			for _, source := range slices.Sorted(maps.Keys(snap.Sources)) {
				meta := snap.Sources[source]
				if meta.Reason == SourceReasonProducerUnavailable {
					producer = append(producer, source)
				}
				if tc.answer == "error" {
					if meta.State != SourceStateUnavailable || !meta.UpdatedAt.Equal(at) {
						t.Errorf("%s = %+v, want unavailable at this refresh", source, meta)
					}
					if tc.held && source != "alert_candidates" && !meta.LastSuccessAt.Equal(now) {
						t.Errorf("%s lost its last success: %+v", source, meta)
					}
				}
			}
			if got := strings.Join(producer, " "); got != tc.producer {
				t.Errorf("producer-unavailable sources: got %q, want %q", got, tc.producer)
			}
			if tc.held && (snap.Account == nil || snap.Positions == nil || snap.Stress == nil || snap.Regime == nil || snap.Rules == nil || snap.Brief == nil || snap.Nudges == nil) {
				t.Errorf("a failed refresh dropped the last good value: %+v", snap)
			}
			if want := at.Add(50 * time.Second); !s.nextStress.Equal(want) || !s.nextNudges.Equal(want) {
				t.Errorf("next slow reads at %v and %v, want %v", s.nextStress, s.nextNudges, want)
			}
			client.calls = nil
			s.PollOnce(t.Context())
			if slices.Contains(client.calls, "stress") || slices.Contains(client.calls, "nudges") {
				t.Errorf("slow sources read again within their minute: %v", client.calls)
			}
		})
	}
}
