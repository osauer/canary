// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package macrosource

import (
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// A restored batch with several defects is refused for the first one in the
// order it is checked, listed here.
func TestValidateBatchReportsTheFirstDefect(t *testing.T) {
	now := time.Date(2026, 9, 24, 13, 0, 0, 0, time.UTC)
	type subject struct {
		spec  Spec
		batch Batch
		// identify gives the first record the identity of its content, as a
		// source that really published the defect would.
		identify bool
	}
	type defect struct {
		name  string
		spoil func(*subject)
		want  string
	}
	check := func(t *testing.T, fixture func() subject, defects []defect) {
		t.Helper()
		validate := func(spoil ...func(*subject)) string {
			s := fixture()
			s.identify = true
			for _, f := range spoil {
				f(&s)
			}
			if s.identify && len(s.batch.Events) > 0 {
				s.batch.Events[0].ID = eventID(s.spec, s.batch.Events[0])
			}
			if s.identify && len(s.batch.Publications) > 0 {
				s.batch.Publications[0].ID = publicationID(s.spec, s.batch.Publications[0])
			}
			if err := ValidateBatch(s.spec, s.batch, now); err != nil {
				return err.Error()
			}
			return ""
		}
		if got := validate(); got != "" {
			t.Fatalf("valid batch rejected: %s", got)
		}
		for i, first := range defects {
			if got := validate(first.spoil); got != first.want {
				t.Errorf("%s: %q, want %q", first.name, got, first.want)
			}
			for _, second := range defects[i+1:] {
				if got := validate(first.spoil, second.spoil); got != first.want {
					t.Errorf("%s with %s: %q, want %q", first.name, second.name, got, first.want)
				}
			}
		}
	}
	forge := func(s *subject) { s.identify = false }

	t.Run("calendar", func(t *testing.T) {
		spec := sourceSpec(t, "bea-calendar")
		fixture := func() subject {
			batch, err := Parse(spec, []byte(`{"Synthetic release":{"release_dates":["2026-09-25T12:30:00Z"]}}`), now)
			if err != nil {
				t.Fatal(err)
			}
			return subject{spec: spec, batch: batch}
		}
		event := func(s *subject) *rpc.MacroEvent { return &s.batch.Events[0] }
		check(t, fixture, []defect{
			{"spec", func(s *subject) { s.spec.Freshness = 0 }, "invalid public source specification"},
			{"cache validator", func(s *subject) { s.batch.ETag = "raw" }, "public source cache validator invalid"},
			{"kind", func(s *subject) { s.batch.Publications = make([]rpc.MacroPublication, 1) }, "public source record kind invalid"},
			{"skipped", func(s *subject) { s.batch.SkippedItems = 1 }, "public source skipped-item count invalid"},
			{"window", func(s *subject) { s.batch.WindowEnd = "2026-09-30" }, "unexpected calendar coverage interval"},
			{"provenance", func(s *subject) { event(s).SourceID = "other" }, "calendar provenance invalid"},
			{"date", func(s *subject) { event(s).Date = "Friday" }, "calendar date invalid"},
			{"precision", func(s *subject) { event(s).TimePrecision = "guess" }, "calendar time precision invalid"},
			{"identity", func(s *subject) { forge(s); event(s).ID = "forged" }, "calendar record identity invalid"},
			{"repeated", func(s *subject) { s.batch.Events = append(s.batch.Events, s.batch.Events[0]) }, "calendar record identity invalid"},
		})
		for _, tc := range []defect{
			{"empty", func(s *subject) { s.batch.Events = nil }, "public source record count invalid"},
			{"instant date", func(s *subject) { event(s).Date = "2026-09-26" }, "calendar instant and source date disagree"},
			{"instant as date", func(s *subject) { event(s).TimePrecision = "date" }, "calendar date precision invalid"},
			{"label without text", func(s *subject) {
				event(s).TimePrecision, event(s).TimeLabel, event(s).ScheduledAt = "source_label", "", time.Time{}
			}, "calendar source time invalid"},
		} {
			check(t, fixture, []defect{tc})
		}
	})

	t.Run("New York Fed", func(t *testing.T) {
		spec := Spec{}
		for _, s := range Specs() {
			if s.Kind == "nyfed" {
				spec = s
			}
		}
		fixture := func() subject {
			return subject{spec: spec, batch: Batch{WindowStart: "2026-09-01", WindowEnd: "2026-09-30", Events: []rpc.MacroEvent{{
				SourceID: spec.ID, SourceURL: "https://www.newyorkfed.org/research/calendars/i-sep26.html", Timezone: spec.Timezone, Title: "Synthetic release", Date: "2026-09-25", TimePrecision: "date", RetrievedAt: now}}}}
		}
		check(t, fixture, []defect{
			{"window", func(s *subject) { s.batch.WindowStart = "2026-09-02" }, "calendar coverage interval invalid"},
			{"outside", func(s *subject) { s.batch.Events[0].Date = "2026-10-01" }, "calendar event outside published coverage"},
			{"precision", func(s *subject) { s.batch.Events[0].TimeLabel = "10:00" }, "calendar date precision invalid"},
		})
		check(t, fixture, []defect{
			{"month", func(s *subject) {
				s.batch.Events[0].SourceURL = "https://www.newyorkfed.org/research/calendars/i-oct26.html"
			}, "calendar event source month disagrees"},
			{"precision", func(s *subject) { s.batch.Events[0].TimeLabel = "10:00" }, "calendar date precision invalid"},
		})
	})

	t.Run("news", func(t *testing.T) {
		spec := sourceSpec(t, "bea-news")
		fixture := func() subject {
			batch, err := Parse(spec, rssFeed(rssItem{"Synthetic trade release", "https://www.bea.gov/news/2026/synthetic-trade", syntheticBEADate}), now)
			if err != nil {
				t.Fatal(err)
			}
			return subject{spec: spec, batch: batch}
		}
		check(t, fixture, []defect{
			{"kind", func(s *subject) { s.batch.Events = make([]rpc.MacroEvent, 1) }, "public source record kind invalid"},
			{"skipped", func(s *subject) { s.batch.SkippedItems = -1 }, "public source skipped-item count invalid"},
			{"provenance", func(s *subject) { s.batch.Publications[0].Title = "" }, "publication provenance invalid"},
			{"identity", func(s *subject) { forge(s); s.batch.Publications[0].ID = "forged" }, "publication record identity invalid"},
			{"repeated", func(s *subject) { s.batch.Publications = append(s.batch.Publications, s.batch.Publications[0]) }, "publication record identity invalid"},
		})
	})
}
