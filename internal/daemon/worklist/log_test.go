// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// fakeStore stands in for the store's counters: a test moves them between
// readings.
type fakeStore struct {
	store     string
	commits   int64
	documents map[string][3]int64
	events    []corestore.RowWork
	fills     int64
	files     int64
	seq       int64
	cpu       float64
	calls     int
}

func (f *fakeStore) counts(_ context.Context, after *corestore.WorkCursor) (corestore.WorkCounts, error) {
	f.calls++
	out := corestore.WorkCounts{Store: f.store, Commits: f.commits, StatementFiles: f.files, DatabaseBytes: 1000 + f.commits, Cursor: corestore.WorkCursor{EventSeq: f.seq}}
	for kind, d := range f.documents {
		out.Documents = append(out.Documents, corestore.DocumentWork{Kind: kind, Documents: d[0], Saves: d[1], Bytes: d[2]})
	}
	if after != nil {
		out.Events, f.events = f.events, nil
		if f.fills > 0 {
			out.Observations = []corestore.RowWork{{Type: "fill", Rows: f.fills, Bytes: 10 * f.fills}}
			f.fills = 0
		}
	}
	return out, nil
}

func (f *fakeStore) usage() (float64, int64, bool) { return f.cpu, 5 << 20, true }

func (f *fakeStore) open(t *testing.T, path string, now time.Time) *Log {
	t.Helper()
	return open(path, f.counts, f.usage, Activity{OrdersSentEvent: "sent", FillObservation: "fill"}, now)
}

func take(t *testing.T, l *Log, at time.Time, marketOpen, record bool) rpc.WorkList {
	t.Helper()
	list, err := l.Take(t.Context(), at, "v0.0.0-test", marketOpen, record)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func typeOf(list rpc.WorkList, source, name string) rpc.WorkType {
	for _, t := range list.Types {
		if t.Source == source && t.Name == name {
			return t
		}
	}
	return rpc.WorkType{}
}

// The list counts each type's saves over the last 24 hours and the last 7
// days, says which part fell with the market closed, and sets them beside
// the orders sent and the fills.
func TestListCountsSavesByTypeBesideActivity(t *testing.T) {
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	f := &fakeStore{store: "a", documents: map[string][3]int64{"proposals": {1, 0, 0}, "quiet": {1, 7, 100}}}
	l := f.open(t, filepath.Join(t.TempDir(), "work.jsonl"), start)
	take(t, l, start, false, true)
	// 30 hours: proposals saved 10 times an hour, 200 bytes each. The market
	// is open from hour 14 to hour 20; one order is sent and filled at 15.
	for hour := 1; hour <= 30; hour++ {
		f.commits += 10
		f.documents["proposals"] = [3]int64{1, int64(hour * 10), 200}
		f.cpu += 36 // 1% of a core
		if hour == 15 {
			f.seq++
			f.events = []corestore.RowWork{{Type: "sent", Rows: 1, Bytes: 50}}
			f.fills = 2
		}
		take(t, l, start.Add(time.Duration(hour)*time.Hour), hour >= 14 && hour <= 20, true)
	}
	list := take(t, l, start.Add(30*time.Hour), false, false)

	day, week := list.Day, list.Week
	if day == nil || week == nil {
		t.Fatalf("windows missing: %+v", list)
	}
	if day.Seconds != 24*3600 || week.Seconds != 30*3600 {
		t.Fatalf("windows span %ds and %ds, want 24h and the 30h the log holds", day.Seconds, week.Seconds)
	}
	// Hours 7..30 are in the day; the pairs ending at 14..21 touch an open
	// market, so 16 of the 24 hours count as closed.
	if day.Commits != (rpc.WorkCount{Count: 240, Closed: 160}) || week.Commits.Count != 300 {
		t.Fatalf("commits: day %+v week %+v", day.Commits, week.Commits)
	}
	if day.OrdersSent.Count != 1 || day.OrdersSent.Closed != 0 || day.Fills.Count != 2 {
		t.Fatalf("activity: orders %+v fills %+v", day.OrdersSent, day.Fills)
	}
	if day.CPUSeconds == nil || *day.CPUSeconds != 24*36 {
		t.Fatalf("processor seconds = %v, want %d", day.CPUSeconds, 24*36)
	}
	if got := typeOf(list, rpc.WorkSourceDocument, "proposals"); got.Day != (rpc.WorkAmount{Count: 240, Closed: 160, Bytes: 240 * 200}) || got.Week.Count != 300 {
		t.Fatalf("proposals = %+v", got)
	}
	if got := typeOf(list, rpc.WorkSourceEvent, "sent"); got.Day.Count != 1 || got.Day.Bytes != 50 {
		t.Fatalf("sent events = %+v", got)
	}
	if got := typeOf(list, rpc.WorkSourceDocument, "quiet"); got.Name != "" {
		t.Fatalf("a type nothing saved is listed: %+v", got)
	}
	if list.Types[0].Name != "proposals" {
		t.Fatalf("most saved type first, got %+v", list.Types[0])
	}
	if day.Bytes.Count != 240*200+50+20 || day.DatabaseGrowthBytes != 240 {
		t.Fatalf("bytes %+v growth %d", day.Bytes, day.DatabaseGrowthBytes)
	}
}

// A restart keeps the windows: the next process reads the file and goes on
// from the last reading, rows and processor time included.
func TestListSurvivesARestart(t *testing.T) {
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "work.jsonl")
	f := &fakeStore{store: "a", documents: map[string][3]int64{"proposals": {1, 0, 0}}}
	l := f.open(t, path, start)
	take(t, l, start, false, true)
	f.commits, f.cpu, f.seq = 5, 10, 1
	f.events = []corestore.RowWork{{Type: "sent", Rows: 1, Bytes: 50}}
	take(t, l, start.Add(time.Hour), false, true)

	// A new process: its own processor time starts at zero again.
	f.cpu = 3
	f.commits = 9
	l = f.open(t, path, start.Add(2*time.Hour))
	list := take(t, l, start.Add(2*time.Hour), false, false)
	if list.Day == nil || list.Day.Seconds != 2*3600 || list.Day.Commits.Count != 9 || list.Day.OrdersSent.Count != 1 {
		t.Fatalf("after a restart the day is %+v", list.Day)
	}
	if *list.Day.CPUSeconds != 13 {
		t.Fatalf("processor seconds = %v, want the 10 before and the 3 after the restart", *list.Day.CPUSeconds)
	}
}

// A request reads; only the hourly reading is kept. However often the list is
// asked for, the file does not change.
func TestARequestKeepsNoReading(t *testing.T) {
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "work.jsonl")
	f := &fakeStore{store: "a"}
	l := f.open(t, path, start)
	take(t, l, start, false, true)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		take(t, l, start.Add(time.Duration(i)*time.Minute), false, false)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("asking for the list changed the file")
	}
}

// Counters of another database, or counters that went back, are not
// subtracted from: the windows start again.
func TestListStartsAgainOnAnotherDatabase(t *testing.T) {
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "work.jsonl")
	f := &fakeStore{store: "a", commits: 500}
	l := f.open(t, path, start)
	take(t, l, start, false, true)
	f.commits = 600
	take(t, l, start.Add(time.Hour), false, true)

	f.store, f.commits = "b", 40
	list := take(t, l, start.Add(2*time.Hour), false, true)
	if list.Day != nil {
		t.Fatalf("a window across two databases: %+v", list.Day)
	}
	f.commits = 45
	list = take(t, l, start.Add(3*time.Hour), false, false)
	if list.Day == nil || list.Day.Commits.Count != 5 || list.Day.Seconds != 3600 {
		t.Fatalf("after the change the day is %+v", list.Day)
	}
}

// A deleted document takes its saves with it. The count never goes below
// zero, and the saves of the hours around it still count.
func TestDeletedDocumentsNeverCountBelowZero(t *testing.T) {
	start := time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC)
	f := &fakeStore{store: "a", documents: map[string][3]int64{"prepared": {4, 40, 400}}}
	l := f.open(t, filepath.Join(t.TempDir(), "work.jsonl"), start)
	take(t, l, start, false, true)
	f.documents["prepared"] = [3]int64{5, 46, 500}
	take(t, l, start.Add(time.Hour), false, true)
	f.documents["prepared"] = [3]int64{1, 6, 100}
	list := take(t, l, start.Add(2*time.Hour), false, false)
	if got := typeOf(list, rpc.WorkSourceDocument, "prepared"); got.Day.Count != 6 {
		t.Fatalf("saves = %d, want the 6 of the first hour", got.Day.Count)
	}
}

// The file holds eight days of readings and is written anew about once a day,
// so it does not grow without bound. Lines it cannot read are skipped.
func TestTheFileKeepsEightDays(t *testing.T) {
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "work.jsonl")
	f := &fakeStore{store: "a"}
	l := f.open(t, path, start)
	for hour := 0; hour <= 10*24; hour++ {
		f.commits++
		take(t, l, start.Add(time.Duration(hour)*time.Hour), false, true)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Count(raw, []byte("\n")); lines < 8*24 || lines > 8*24+rewriteAfter+1 {
		t.Fatalf("the file holds %d readings, want eight days of them", lines)
	}
	if err := os.WriteFile(path, append([]byte("not a reading\n{\"v\":99}\n"), raw...), 0o600); err != nil {
		t.Fatal(err)
	}
	end := start.Add(10 * 24 * time.Hour)
	list := take(t, f.open(t, path, end), end, false, false)
	if list.Week == nil || list.Week.Seconds != 7*24*3600 || list.Week.Commits.Count != 7*24 {
		t.Fatalf("the week after reopening is %+v", list.Week)
	}
}
