// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"strings"
	"testing"
)

// An order looked up by its reference alone is found in every broker scope, in
// sequence order: a strategy's order placed before a change of client ID still
// counts. Each of an order's keys is read from its index.
func TestOrderEventsAreFoundByKeyInEveryScopeThroughAnIndex(t *testing.T) {
	t.Parallel()
	store, _ := openTestStore(t)
	first, second := testScope("lookup-a"), testScope("lookup-b")
	second.ClientID++
	event := func(scope BrokerScope, key, ref string) OrderEventRecord {
		e := orderEvent(scope, key, "", 0)
		e.OrderRef = ref
		return e
	}
	if _, err := store.AppendOrderEvents(t.Context(), []OrderEventRecord{
		event(first, "a1", "wanted"), event(first, "a2", "other"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendOrderEvents(t.Context(), []OrderEventRecord{event(second, "b1", "wanted")}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendOrderEvents(t.Context(), []OrderEventRecord{event(first, "a3", "wanted")}); err != nil {
		t.Fatal(err)
	}
	keys := func(query OrderQuery) string {
		events, err := store.LoadOrderEvents(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range events {
			out = append(out, e.EventKey)
		}
		return strings.Join(out, " ")
	}
	if got := keys(OrderQuery{OrderRef: "wanted"}); got != "a1 b1 a3" {
		t.Errorf("by reference: %q, want a1 b1 a3", got)
	}
	if got := keys(OrderQuery{ScopeKey: second.ScopeKey, OrderRef: "wanted"}); got != "b1" {
		t.Errorf("by reference in one scope: %q, want b1", got)
	}
	if got := keys(OrderQuery{OrderRef: "absent"}); got != "" {
		t.Errorf("an unknown reference found %q", got)
	}

	for index, query := range map[string]OrderQuery{
		"order_events_ref":      {OrderRef: "wanted"},
		"order_events_reserved": {ReservedOrderID: new(int64(7))},
		"order_events_perm":     {PermID: new(int64(7))},
		"order_events_token":    {PreviewTokenID: "token"},
	} {
		statement, args := orderEventsSQL(query, 100)
		rows, err := store.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		if text := strings.Join(plan, "\n"); !strings.Contains(text, index) || strings.Contains(text, "SCAN oe") {
			t.Errorf("%s is not used:\n%s", index, text)
		}
	}
}
