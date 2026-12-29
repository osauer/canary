// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestRunningRequestsAreWaitedForWithinTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var quick, stuck, idle runningRequests
		if left := idle.stopAndWait(time.Second); left != nil || idle.begin("a") {
			t.Fatalf("an idle stop left %v or admitted a request", left)
		}

		quick.begin("a")
		quick.begin("a")
		quick.begin("b")
		began := time.Now()
		for i, method := range []string{"a", "b", "a"} {
			time.AfterFunc(time.Duration(i+1)*100*time.Millisecond, func() { quick.end(method) })
		}
		if left := quick.stopAndWait(time.Second); left != nil || time.Since(began) != 300*time.Millisecond {
			t.Fatalf("left %v after %s", left, time.Since(began))
		}

		// A request that never ends holds the stop for the limit once, not
		// again for a second stop.
		stuck.begin("b")
		stuck.begin("a")
		began = time.Now()
		for range 2 {
			if left := stuck.stopAndWait(time.Second); !slices.Equal(left, []string{"a", "b"}) || time.Since(began) != time.Second {
				t.Fatalf("left %v after %s", left, time.Since(began))
			}
		}
		stuck.end("a")
		stuck.end("b")
	})
}
