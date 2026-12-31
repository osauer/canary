// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// A sort that carries the payloads spills to a temporary file, on every read
// of a long history. Only the sequence numbers may be sorted.
func TestEventRowsAreSortedWithoutTheirPayloads(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	for name, query := range map[string]EventQuery{
		"one type":         {ScopeKey: "daemon", Type: "outcome"},
		"type and time":    {ScopeKey: "daemon", Type: "outcome", FromAtMS: 1, ToAtMS: 2},
		"one scope":        {ScopeKey: "daemon"},
		"later page":       {ScopeKey: "daemon", Type: "outcome", AfterEventSeq: 5},
		"every scope":      {},
		"time in no scope": {FromAtMS: 1},
	} {
		statement, args := eventRowsSQL(query, 10)
		rows, err := s.db.QueryContext(t.Context(), "EXPLAIN "+statement, args...)
		if err != nil {
			t.Fatal(name, err)
		}
		for rows.Next() {
			var addr, p1, p2, p3, p5 int
			var opcode string
			var p4, comment any
			if err := rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment); err != nil {
				t.Fatal(name, err)
			}
			// P2 is the number of columns a sorter or a temporary table holds.
			if (opcode == "SorterOpen" || opcode == "OpenEphemeral") && p2 > 3 {
				t.Errorf("%s: the sort holds %d columns, want the sequence number alone", name, p2)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(name, err)
		}
		_ = rows.Close()
	}
}

func TestLoadEventsKeepsSequenceOrderAcrossPages(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	start := time.Now().UTC().Truncate(time.Second)
	var want []string
	for i := range 30 {
		// Later events carry earlier times, so the time index is no help.
		input := EventInput{ScopeKey: "daemon", EventKey: fmt.Sprintf("k%02d", i), Type: []string{"outcome", "other"}[i%2],
			Action: "record", Origin: "daemon", OccurredAt: start.Add(-time.Duration(i) * time.Minute), PayloadJSON: fmt.Appendf(nil, `{"n":%d}`, i)}
		if _, err := s.AppendEvents(t.Context(), []EventInput{input}); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			want = append(want, input.EventKey+string(input.PayloadJSON))
		}
	}
	var got []string
	query := EventQuery{ScopeKey: "daemon", Type: "outcome", Limit: 4}
	for {
		page, err := s.LoadEvents(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range page {
			got = append(got, event.EventKey+string(event.PayloadJSON))
			query.AfterEventSeq = event.EventSeq
		}
		if len(page) < query.Limit {
			break
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pages gave %v, want %v", got, want)
	}
	if none, err := s.LoadEvents(t.Context(), EventQuery{ScopeKey: "elsewhere", Type: "outcome"}); err != nil || len(none) != 0 {
		t.Fatalf("another scope gave %d events, err %v", len(none), err)
	}
}
