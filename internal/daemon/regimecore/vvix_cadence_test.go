// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestVVIXHolidayCadence(t *testing.T) {
	for _, tc := range []struct {
		name, now, date, status, want string
		value                         float64
	}{
		{"Labor Day preopen", "2026-09-08T07:00:00Z", "2026-09-04", "ok", "not_due", 84},
		{"Labor Day intraday", "2026-09-08T18:00:00Z", "2026-09-04", "ok", "not_due", 84},
		// Tuesday's close is due at 09:30 New York on Wednesday (volOfVolDue):
		// Tuesday evening still holds Friday's close, as Monday evening does.
		{"Tuesday evening after Labor Day", "2026-09-08T22:00:00Z", "2026-09-04", "ok", "not_due", 84},
		{"missed Tuesday close", "2026-09-09T14:00:00Z", "2026-09-04", "ok", "overdue", 84},
		{"missing Friday", "2026-09-08T07:00:00Z", "2026-09-03", "ok", "overdue", 84},
		{"ordinary budget", "2026-09-05T07:00:00Z", "2026-09-04", "ok", "fresh", 84},
		{"holiday", "2026-09-07T18:00:00Z", "2026-09-04", "ok", "fresh", 84},
		{"unknown calendar", "2029-09-04T07:00:00Z", "2029-08-31", "ok", "overdue", 84},
		{"future date", "2026-09-08T07:00:00Z", "2026-09-09", "ok", "overdue", 84},
		{"invalid date", "2026-09-08T07:00:00Z", "invalid", "ok", "overdue", 84},
		{"failed source", "2026-09-08T07:00:00Z", "2026-09-04", "error", "overdue", 84},
		{"zero", "2026-09-08T07:00:00Z", "2026-09-04", "ok", "overdue", 0},
		{"nan", "2026-09-08T07:00:00Z", "2026-09-04", "ok", "overdue", math.NaN()},
		{"infinite", "2026-09-08T07:00:00Z", "2026-09-04", "ok", "overdue", math.Inf(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			res := &rpc.RegimeSnapshotResult{VolOfVol: rpc.RegimeVolOfVol{Status: tc.status, AsOfDate: tc.date, Last: &tc.value}}
			if got := VolOfVolCadenceClass(res, now); got != tc.want {
				t.Fatalf("cadence=%s, want %s", got, tc.want)
			}
		})
	}
}
