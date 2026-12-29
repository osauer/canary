// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The summary names the day's saves, the three types saved most and the
// command that shows the rest; without a window there is nothing to say.
func TestSummaryNamesTheMostSavedTypesAndWhereToLook(t *testing.T) {
	if got := Summary(rpc.WorkList{}); got != "" {
		t.Fatalf("a list without a window gave %q", got)
	}
	amount := func(n int64) rpc.WorkAmount { return rpc.WorkAmount{Count: n} }
	list := rpc.WorkList{
		DatabaseBytes: 600 << 20,
		Day: &rpc.WorkWindow{Seconds: 24 * 3600, Commits: rpc.WorkCount{Count: 5604, Closed: 4271}, Bytes: rpc.WorkCount{Count: 510 << 20},
			OrdersSent: rpc.WorkCount{Count: 1}, Fills: rpc.WorkCount{Count: 2}, CPUSeconds: new(3974.4)},
		Types: []rpc.WorkType{
			{Name: "synthetic_a.current.v1", Day: amount(3312)}, {Name: "synthetic_b", Day: amount(1776)},
			{Name: "synthetic_c.current.v1", Day: amount(432)}, {Name: "synthetic_d", Day: amount(14)},
			{Name: "only_in_the_week"},
		},
	}
	want := "saved to disk, daily summary: window_hours=24.0 saves=5604 saves_us_closed=4271 est_bytes=534773760 orders_sent=1 fills=2 cpu_pct=4.6 database_bytes=629145600" +
		" top1=synthetic_a.current.v1 top1_saves=3312 top2=synthetic_b top2_saves=1776 top3=synthetic_c.current.v1 top3_saves=432" +
		" · all stored types: canary status --details --json"
	if got := Summary(list); got != want {
		t.Fatalf("summary\n got %s\nwant %s", got, want)
	}
	list.DiskWrites = &rpc.DiskWriteReport{}
	list.Types = list.Types[4:]
	if got := Summary(list); got != "saved to disk, daily summary: window_hours=24.0 saves=5604 saves_us_closed=4271 est_bytes=534773760 orders_sent=1 fills=2 cpu_pct=4.6 database_bytes=629145600 system_disk_write_report=yes · all stored types: canary status --details --json" {
		t.Fatalf("summary with a system report and no type saved in the day: %s", got)
	}
}
