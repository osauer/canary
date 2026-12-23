// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func day(value string) time.Time {
	parsed, err := ParseDate(value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func filing(form, filed, report, accepted, accession string) Filing {
	return Filing{Form: form, Filed: filed, Report: report, Accepted: accepted, Accession: accession}
}

func TestReleasesPairOneEightKWithEachReport(t *testing.T) {
	filings := []Filing{
		// Q1: the release, then a second 2.02 before the report (a revision);
		// the last one before the report is the period's release.
		filing(Form8K, "2026-04-28", "2026-04-28", "2026-04-28T20:05:00Z", "q1-first"),
		filing(Form8K, "2026-05-05", "2026-05-05", "2026-05-05T12:00:00Z", "q1-second"),
		filing(Form10Q, "2026-05-06", "2026-03-31", "2026-05-06T10:00:00Z", "q1-report"),
		// Q2: no 2.02 before the report; the first within three days after
		// pairs, and its report date two days before filing is the date.
		filing(Form10Q, "2026-08-04", "2026-06-30", "2026-08-04T10:00:00Z", "q2-report"),
		filing(Form8K, "2026-08-06", "2026-08-04", "2026-08-06T11:00:00Z", "q2-release"),
		filing(Form8K, "2026-08-20", "2026-08-20", "2026-08-20T11:00:00Z", "q2-unrelated"),
		// Q3: a report with no 2.02 at all has no release.
		filing(Form10Q, "2026-11-04", "2026-09-30", "2026-11-04T10:00:00Z", "q3-report"),
		// An amendment of the Q1 report repeats its period and is ignored.
		filing(Form10Q, "2026-09-01", "2026-03-31", "2026-09-01T10:00:00Z", "q1-again"),
	}
	got := Releases(filings)
	if len(got) != 2 {
		t.Fatalf("releases = %+v, want Q1 and Q2", got)
	}
	if got[0].Accession != "q1-second" || !got[0].Date.Equal(day("2026-05-05")) || !got[0].ReportFiled.Equal(day("2026-05-06")) {
		t.Fatalf("Q1 = %+v, want the last 2.02 before the report", got[0])
	}
	if got[1].Accession != "q2-release" || !got[1].Date.Equal(day("2026-08-04")) {
		t.Fatalf("Q2 = %+v, want the first 2.02 after the report, dated by its report date", got[1])
	}
}

func TestTimeOfDayFollowsNewYorkAcrossDaylightSaving(t *testing.T) {
	for _, tc := range []struct{ accepted, want string }{
		{"2026-07-30T20:30:28Z", "amc"}, // 16:30 EDT
		{"2026-01-29T21:30:00Z", "amc"}, // 16:30 EST
		{"2026-01-29T20:30:00Z", ""},    // 15:30 EST, during the session
		{"2026-07-30T11:00:00Z", "bmo"}, // 07:00 EDT
		{"", ""},
	} {
		if got := timeOfDay(tc.accepted); got != tc.want {
			t.Errorf("timeOfDay(%q) = %q, want %q", tc.accepted, got, tc.want)
		}
	}
}

func TestWindowAroundLastYearsRelease(t *testing.T) {
	lastYear := Release{PeriodEnd: day("2025-12-31"), Date: day("2026-01-22"), ReportForm: Form10K}
	window := NewWindow(lastYear, "Large accelerated filer", Weekdays)
	if !window.Estimate.Equal(day("2027-01-21")) || window.Estimate.Weekday() != lastYear.Date.Weekday() {
		t.Fatalf("estimate = %s, want 364 days on, same weekday", window.Estimate.Format(time.DateOnly))
	}
	if !window.Opens.Equal(day("2027-01-07")) {
		t.Fatalf("opens = %s, want ten weekdays before", window.Opens.Format(time.DateOnly))
	}
	// The 10-K deadline, 60 days after the predicted year end, is later than
	// ten sessions after the estimate, so it ends the window.
	if !window.Deadline.Equal(day("2027-03-01")) || !window.Ends.Equal(window.Deadline) {
		t.Fatalf("deadline = %s, ends = %s, want both on 2027-03-01", window.Deadline.Format(time.DateOnly), window.Ends.Format(time.DateOnly))
	}

	quarter := Release{PeriodEnd: day("2025-09-27"), Date: day("2025-10-30"), ReportForm: Form10Q}
	window = NewWindow(quarter, "Large accelerated filer", Weekdays)
	if want := AddSessions(window.Estimate, Guard, Weekdays); !window.Ends.Equal(want) {
		t.Fatalf("ends = %s, want ten sessions after the estimate when the deadline is earlier", window.Ends.Format(time.DateOnly))
	}
	if !window.Deadline.Equal(day("2026-11-05")) {
		t.Fatalf("deadline = %s, want 40 days after a 52-week quarter end", window.Deadline.Format(time.DateOnly))
	}
}

func TestDeadlineDaysByFilerCategory(t *testing.T) {
	for _, tc := range []struct {
		form, category string
		want           int
	}{
		{Form10K, "Large accelerated filer", 60},
		{Form10K, "Accelerated filer", 75},
		{Form10K, "Non-accelerated filer<br>Smaller reporting company", 90},
		{Form10Q, "Accelerated filer<br>Smaller reporting company", 40},
		{Form10Q, "Non-accelerated filer", 45},
	} {
		if got := DeadlineDays(tc.form, tc.category); got != tc.want {
			t.Errorf("DeadlineDays(%s, %q) = %d, want %d", tc.form, tc.category, got, tc.want)
		}
	}
}

func TestSessionsAreSigned(t *testing.T) {
	if got := SessionsBetween(day("2026-12-18"), day("2026-12-21"), Weekdays); got != 1 {
		t.Fatalf("Friday to Monday = %d sessions, want 1", got)
	}
	if got := SessionsBetween(day("2026-12-21"), day("2026-12-18"), Weekdays); got != -1 {
		t.Fatalf("Monday back to Friday = %d sessions, want -1", got)
	}
}

func TestLastYearMatchesTheSameFiscalQuarter(t *testing.T) {
	history := []Release{
		{PeriodEnd: day("2025-06-28"), Date: day("2025-07-31")},
		{PeriodEnd: day("2025-09-27"), Date: day("2025-10-30")},
	}
	got, ok := LastYear(history, day("2026-09-26"))
	if !ok || !got.PeriodEnd.Equal(day("2025-09-27")) {
		t.Fatalf("LastYear = %+v, %v", got, ok)
	}
	if _, ok := LastYear(history, day("2026-12-26")); ok {
		t.Fatal("no release a year before the period end must give none")
	}
}

func TestMeasuredNeedsEightRecentEstimatesInsideTheGuard(t *testing.T) {
	inside := []int{0, 1, -2, 5, 10, -10, 3, 0}
	if !Measured(inside) {
		t.Fatal("eight misses within the guard must count as measured")
	}
	if Measured(inside[1:]) {
		t.Fatal("seven are not enough")
	}
	if Measured(append([]int{40}, inside...)) != true {
		t.Fatal("a miss older than the last eight must not count")
	}
	if Measured(append(inside, 11)) {
		t.Fatal("one recent miss outside the guard must remove the company")
	}
}

func TestReleaseIsPublishedAsAnArray(t *testing.T) {
	in := Release{PeriodEnd: day("2026-09-27"), Date: day("2026-10-30"), TimeOfDay: "amc", ReportForm: Form10K, Accession: "0000320193-26-000024"}
	encoded, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != `["2026-09-27","2026-10-30","amc","10-K","0000320193-26-000024"]` {
		t.Fatalf("encoded = %s", encoded)
	}
	var out Release
	if err := json.Unmarshal(encoded, &out); err != nil || !out.same(in) {
		t.Fatalf("round trip = %+v, %v", out, err)
	}
	for _, bad := range []string{`["2026-09-27","2026-10-30"]`, `["2026-09-27","soon","","10-Q","a"]`} {
		if err := json.Unmarshal([]byte(bad), &out); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

func TestScoresJudgeEachReleaseAgainstLastYear(t *testing.T) {
	releases := []Release{
		{PeriodEnd: day("2025-03-31"), Date: day("2025-04-24"), ReportForm: Form10Q},
		{PeriodEnd: day("2025-06-30"), Date: day("2025-07-24"), ReportForm: Form10Q},
		{PeriodEnd: day("2026-03-31"), Date: day("2026-04-24"), ReportForm: Form10Q},
	}
	scores := Scores(releases, "Large accelerated filer", Weekdays)
	if len(scores) != 1 || scores[0].Release.PeriodEnd != day("2026-03-31") {
		t.Fatalf("scores = %+v, want only the quarter with a release a year before", scores)
	}
	// 364 days after 2025-04-24 is 2026-04-23; the release came a session later.
	if scores[0].Miss != 1 || !scores[0].Window.Estimate.Equal(day("2026-04-23")) {
		t.Fatalf("score = %+v, want a one-session miss against 2026-04-23", scores[0])
	}
}

func TestKeptForms(t *testing.T) {
	if !Kept(Form8K, []string{"2.02", "9.01"}) || Kept(Form8K, []string{"7.01"}) || Kept("8-K/A", []string{"2.02"}) {
		t.Fatal("only an 8-K with item 2.02 is a release")
	}
	if !Kept(FormNTK, nil) || Kept("4", nil) {
		t.Fatal("late notices are kept, other forms are not")
	}
}

func release(periodEnd, date, accession string) Release {
	return Release{PeriodEnd: day(periodEnd), Date: day(date), ReportForm: Form10Q, Accession: accession}
}

func testList() *List {
	return &List{
		SchemaVersion:  SchemaVersion,
		BuiltAt:        day("2026-12-19"),
		FilingsThrough: "2026-12-18",
		Companies: []Company{
			{CIK: 1, Symbols: []string{"A"}, Releases: []Release{release("2026-06-30", "2026-08-01", "a1"), release("2026-09-30", "2026-11-02", "a2")}},
			{CIK: 2, Symbols: []string{"B"}, Releases: []Release{release("2026-09-30", "2026-11-02", "b1")}},
		},
	}
}

func TestCheckRefusesAListThatCannotBeRead(t *testing.T) {
	now := day("2026-12-19").Add(12 * time.Hour)
	if err := testList().Check(now); err != nil {
		t.Fatalf("a good list is refused: %v", err)
	}
	for name, spoil := range map[string]func(*List){
		"another schema":        func(l *List) { l.SchemaVersion = 2 },
		"built in the future":   func(l *List) { l.BuiltAt = now.Add(48 * time.Hour) },
		"companies unordered":   func(l *List) { l.Companies[0].CIK = 3 },
		"release after through": func(l *List) { l.Companies[1].Releases[0].Date = day("2026-12-20") },
		"releases unordered":    func(l *List) { l.Companies[0].Releases[1].PeriodEnd = day("2026-06-30") },
		"no accession":          func(l *List) { l.Companies[1].Releases[0].Accession = "" },
		"no report form":        func(l *List) { l.Companies[1].Releases[0].ReportForm = Form8K },
		"unknown time of day":   func(l *List) { l.Companies[1].Releases[0].TimeOfDay = "noon" },
		"too many releases": func(l *List) {
			for i := range PublishedReleases {
				l.Companies[1].Releases = append(l.Companies[1].Releases, release(fmt.Sprintf("2027-%02d-28", i+1), "2026-12-01", "more"))
			}
		},
		"no symbol": func(l *List) { l.Companies[1].Symbols = nil },
	} {
		list := testList()
		spoil(list)
		if err := list.Check(now); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCompareCountsWhatTheNewListLost(t *testing.T) {
	previous := testList()
	next := testList()
	next.Companies[0].Releases = next.Companies[0].Releases[1:]
	next.Companies[1].Releases[0].Date = day("2026-11-01")
	got := Compare(previous, next)
	if got != (Comparison{Previous: 2, Remaining: 2, LostRelease: 2, Dropped: 2}) {
		t.Fatalf("comparison = %+v: a missing and a changed release both count", got)
	}
	if err := got.Acceptable(); err == nil {
		t.Fatal("every company losing a release must be refused")
	}

	next = testList()
	next.Companies = next.Companies[:1]
	if err := Compare(previous, next).Acceptable(); err == nil {
		t.Fatal("half the companies gone must be refused")
	}
}

func TestCompareLetsANewReleasePushTheOldestOut(t *testing.T) {
	quarters := []string{"2025-06-30", "2025-09-30", "2025-12-31", "2026-03-31", "2026-06-30", "2026-09-30"}
	full := func(from int) []Release {
		var out []Release
		for i, end := range quarters[from : from+PublishedReleases] {
			out = append(out, release(end, end, fmt.Sprint(from+i)))
		}
		return out
	}
	previous, next := testList(), testList()
	previous.Companies[0].Releases = full(0)
	next.Companies[0].Releases = full(1)
	if got := Compare(previous, next); got.Dropped != 0 {
		t.Fatalf("the oldest release leaving a full list is not lost: %+v", got)
	}
	// Four left: nothing pushed the two oldest out, so both count as lost.
	next.Companies[0].Releases = full(1)[1:]
	if got := Compare(previous, next); got.Dropped != 2 {
		t.Fatalf("a list short of %d releases cannot have pushed one out: %+v", PublishedReleases, got)
	}
}
