// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Only a person's word on an unchanged book releases a refused exercise. The
// release survives a restart, answers a repeat, and frees that request alone.
func TestARefusedExerciseIsReleasedOnlyOnAnUnchangedBook(t *testing.T) {
	held := func(option, shares float64) func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
		return func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
			return []*ibkrlib.RawPosition{{Account: "DU1234567", Contract: ibkrlib.Contract{ConID: 101}, Position: option}, {Account: "DU1234567", Contract: ibkrlib.Contract{ConID: 102}, Position: shares}}, nil
		}
	}
	for name, tc := range map[string]struct {
		change  func(*Server, *rpc.ExerciseReconcileParams)
		release bool
	}{
		"as it was sent":        {release: true},
		"an agent":              {change: func(_ *Server, p *rpc.ExerciseReconcileParams) { p.Origin = rpc.OrderOriginAgent }},
		"no statement":          {change: func(_ *Server, p *rpc.ExerciseReconcileParams) { p.ConfirmRefused = false }},
		"also called complete":  {change: func(_ *Server, p *rpc.ExerciseReconcileParams) { p.ConfirmComplete = true }},
		"with evidence":         {change: func(_ *Server, p *rpc.ExerciseReconcileParams) { p.EvidenceID = "evidence" }},
		"another revision":      {change: func(_ *Server, p *rpc.ExerciseReconcileParams) { p.Revision = "changed" }},
		"the exercise went out": {change: func(s *Server, _ *rpc.ExerciseReconcileParams) { s.testSeams.reduceFillSnapshotForTest = held(0, 0) }},
		"shares sold since":     {change: func(s *Server, _ *rpc.ExerciseReconcileParams) { s.testSeams.reduceFillSnapshotForTest = held(1, 50) }},
		"the broker has changed": {change: func(s *Server, _ *rpc.ExerciseReconcileParams) {
			s.testSeams.stableBrokerEvidenceForTest = func(daemonBrokerEvidenceBinding, func() error) (bool, error) { return false, nil }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, p, e := exerciseReconcileFixture(t)
			s.testSeams.reduceFillSnapshotForTest = held(1, 100)
			p.EvidenceID, p.ConfirmComplete, p.ConfirmRefused = "", false, true
			if tc.change != nil {
				tc.change(s, &p)
			}
			res, err := reconcileExerciseForTest(t, s, p)
			if released := err == nil && res.Accepted && res.Released; released != tc.release {
				t.Fatalf("release = %+v, %v; want released %t", res, err, tc.release)
			}
			restarted := &Server{coreStore: s.coreStore, orders: orderRuntime{orderJournal: s.orders.orderJournal}}
			pending, err := restarted.pendingExercises(t.Context(), s.currentBrokerStateScope())
			if err != nil || (len(pending) == 0) != tc.release {
				t.Fatalf("pending after a restart: %+v, %v", pending, err)
			}
			if !tc.release {
				return
			}
			if res, err := reconcileExerciseForTest(t, s, p); err != nil || !res.Replay {
				t.Fatalf("the same release again: %+v, %v", res, err)
			}
			e.PreviewTokenID, e.OrderRef, e.AttemptID = "second-token", "second-request", "second-attempt"
			said := e
			said.Type, said.ErrorCode, said.Message, said.ExerciseReservation = orderbook.OrderJournalEventBrokerError, 201, "synthetic refusal", nil
			if err := s.orders.orderJournal.AppendAll([]orderbook.OrderJournalEvent{e, said}); err != nil {
				t.Fatal(err)
			}
			list, err := s.handleOpportunitiesExercises(t.Context())
			if err != nil || len(list.Requests) != 1 || list.Requests[0].RequestRef != "second-request" || list.Requests[0].BrokerCode != 201 || list.Requests[0].BrokerMessage != "synthetic refusal" {
				t.Fatalf("the next exercise: %+v, %v", list, err)
			}
		})
	}
}
