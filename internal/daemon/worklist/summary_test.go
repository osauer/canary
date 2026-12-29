// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"log/slog"
	"maps"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The summary gives each of the day's figures a field of its own and the three
// types saved most in one; a figure that is not known has no field, and
// without a window there is nothing to say.
func TestSummaryGivesEachFigureAField(t *testing.T) {
	if got := Summary(rpc.WorkList{}); len(got) != 0 {
		t.Fatalf("a list without a window gave %v", got)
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
	want := map[string]string{
		"window_hours": "24", "saves": "5604", "saves_us_closed": "4271", "est_bytes": "534773760",
		"orders_sent": "1", "fills": "2", "cpu_pct": "4.6", "database_bytes": "629145600",
		"top": "synthetic_a.current.v1:3312,synthetic_b:1776,synthetic_c.current.v1:432",
	}
	if got := fields(t, Summary(list)); !maps.Equal(got, want) {
		t.Fatalf("summary\n got %v\nwant %v", got, want)
	}

	// A system report, processor time not known and no type saved in the day.
	list.DiskWrites = &rpc.DiskWriteReport{}
	list.Day.CPUSeconds = nil
	list.Types = list.Types[4:]
	want["system_disk_write_report"] = "yes"
	delete(want, "cpu_pct")
	delete(want, "top")
	if got := fields(t, Summary(list)); !maps.Equal(got, want) {
		t.Fatalf("summary with a system report\n got %v\nwant %v", got, want)
	}
}

func fields(t *testing.T, attrs []slog.Attr) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, a := range attrs {
		if _, dup := out[a.Key]; dup {
			t.Fatalf("field %s is given twice", a.Key)
		}
		out[a.Key] = a.Value.String()
	}
	return out
}
