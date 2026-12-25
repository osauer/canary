// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The lane belongs to one request until its report has been judged or kept.
func TestFlexLaneServesOneRequestAtATime(t *testing.T) {
	t.Parallel()
	var lane flexLane
	var inside atomic.Int32
	enter := func() {
		if inside.Add(1) != 1 {
			t.Error("two requests share the lane")
		}
		time.Sleep(time.Millisecond)
		inside.Add(-1)
	}
	refused := errors.New("refused")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			err := lane.report(t.Context(), flexQuery{Broker: func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
				enter()
				if i%4 == 0 {
					return nil, refused // a failed request leaves the lane too
				}
				return []byte("report"), nil
			}}, func(raw []byte) error {
				enter()
				if string(raw) != "report" {
					t.Errorf("report = %q", raw)
				}
				return nil
			})
			if failed := err != nil; failed != (i%4 == 0) {
				t.Errorf("request %d: %v", i, err)
			}
		})
	}
	wg.Wait()
}

func TestFXSharedPacingCancelsBeforeSending(t *testing.T) {
	lane := flexLane{next: time.Now().Add(time.Hour)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := lane.next
	if err := lane.paceLocked(ctx); err != context.Canceled {
		t.Fatal("pacing ignored lifecycle cancellation", err)
	}
	if lane.next != before {
		t.Fatal("cancelled request consumed quota")
	}
	lane.next = time.Time{}
	start := time.Now()
	if err := lane.paceLocked(t.Context()); err != nil {
		t.Fatal(err)
	}
	if lane.next.Before(start.Add(10 * time.Second)) {
		t.Fatal("shared lane permits more than six requests per minute")
	}
}
