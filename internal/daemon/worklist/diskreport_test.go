// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// diskReport writes a report in the system's layout: a head of "Key: value"
// lines, the event among them.
func diskReport(t *testing.T, dir, name, command, event string, end time.Time, megabytes float64, seconds int) {
	t.Helper()
	body := fmt.Sprintf("Date/Time:        %s\nEnd time:         %s\nOS Version:       synthetic\n\nCommand:          %s\nPath:             /Users/USER/*/%s\nPID:              1\n\nEvent:            %s\nAction taken:     none\nWrites:           %.2f MB of file backed memory dirtied over %d seconds (1.00 KB per second average), exceeding limit of 24.86 KB per second over %d seconds\nWrites limit:     2147.48 MB\n",
		end.Add(-time.Minute).Format("2006-01-02 15:04:05.000 -0700"), end.Format("2006-01-02 15:04:05.000 -0700"), command, command, event, megabytes, seconds, int((24*time.Hour)/time.Second))
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The newest disk-write report about this program inside the last 24 hours is
// found; another program's report, another kind of report, an older one and a
// file that is no report are passed over.
func TestLatestDiskWriteReportIsThisProgramsNewestOfTheDay(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	diskReport(t, dir, "canary_2026-09-05-080000_host.diag", "canary", "disk writes", now.Add(-50*time.Hour), 2147.49, 20)
	diskReport(t, dir, "canary_2026-09-07-030000_host.diag", "canary", "disk writes", now.Add(-9*time.Hour), 2147.48, 43059)
	diskReport(t, dir, "canary_2026-09-07-100000_host.diag", "canary", "cpu usage", now.Add(-2*time.Hour), 1, 1)
	diskReport(t, dir, "canary-sim_2026-09-07-110000_host.diag", "canary-sim", "disk writes", now.Add(-time.Hour), 2147.5, 30)
	if err := os.WriteFile(filepath.Join(dir, "canary_2026-09-07-113000_host.diag"), []byte("not a report"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := latestDiskWriteReport(dir, "canary", now.Add(-diskReportWindow))
	want := rpc.DiskWriteReport{At: now.Add(-9 * time.Hour), Megabytes: 2147.48, Seconds: 43059}
	if got == nil || !got.At.Equal(want.At) || got.Megabytes != want.Megabytes || got.Seconds != want.Seconds {
		t.Fatalf("report = %+v, want %+v", got, want)
	}
	if got := latestDiskWriteReport(dir, "canary", now.Add(-time.Hour)); got != nil {
		t.Fatalf("a report from before the window was found: %+v", got)
	}
	if got := latestDiskWriteReport("", "canary", time.Time{}); got != nil {
		t.Fatalf("a system that files no reports gave one: %+v", got)
	}
}

// A reading finds the report and sets Canary's own count and its largest
// stored type beside it; the status reads it without touching a file, and it
// is gone once it is older than a day.
func TestAReadingCarriesTheSystemsDiskWriteReport(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	f := &fakeStore{store: "a", documents: map[string][3]int64{"proposals": {1, 0, 1000}, "quiet": {1, 7, 100}}}
	l := f.open(t, filepath.Join(t.TempDir(), "work.jsonl"), start)
	l.WatchDiskReports(dir, "canary")
	take(t, l, start, false, true)
	if l.DiskWrites(start) != nil {
		t.Fatal("a report without a file")
	}
	diskReport(t, dir, "canary_2026-09-07-003000_host.diag", "canary", "disk writes", start.Add(30*time.Minute), 2147.49, 1800)
	f.commits, f.documents["proposals"] = 50, [3]int64{1, 50, 1000}
	list := take(t, l, start.Add(time.Hour), false, true)
	got := l.DiskWrites(start.Add(time.Hour))
	if got == nil || list.DiskWrites == nil || got.TopSource != "proposals" || got.DayBytes != 50*1000 || got.Seconds != 1800 {
		t.Fatalf("report = %+v, list carries %+v", got, list.DiskWrites)
	}
	if err := os.Remove(filepath.Join(dir, "canary_2026-09-07-003000_host.diag")); err != nil {
		t.Fatal(err)
	}
	if l.DiskWrites(start.Add(2*time.Hour)) == nil {
		t.Fatal("the status read the folder: the report is gone without a new reading")
	}
	if l.DiskWrites(start.Add(26*time.Hour)) != nil {
		t.Fatal("a report older than a day still stands")
	}
}
