// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package worklist

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// list builds the work list at the current reading from the readings kept.
// The caller holds l.mu.
func (l *Log) list(current reading, cpuKnown bool) rpc.WorkList {
	out := rpc.WorkList{AsOf: current.At, DatabaseBytes: current.DatabaseBytes}
	if len(l.readings) == 0 {
		return out
	}
	types := map[string]*rpc.WorkType{}
	out.Day = l.window(current, 24*time.Hour, cpuKnown, types, func(t *rpc.WorkType) *rpc.WorkAmount { return &t.Day })
	out.Week = l.window(current, 7*24*time.Hour, cpuKnown, types, func(t *rpc.WorkType) *rpc.WorkAmount { return &t.Week })
	for _, t := range types {
		if t.Day.Count > 0 || t.Week.Count > 0 {
			out.Types = append(out.Types, *t)
		}
	}
	slices.SortFunc(out.Types, func(a, b rpc.WorkType) int {
		return cmp.Or(cmp.Compare(b.Day.Count, a.Day.Count), cmp.Compare(b.Week.Count, a.Week.Count), cmp.Compare(a.Source, b.Source), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// window sums what happened between the newest reading at least span old (or
// the oldest kept, when none is that old) and the current one, one pair of
// neighbouring readings at a time. A pair counts as market closed when the
// market was closed at both of its readings.
func (l *Log) window(current reading, span time.Duration, cpuKnown bool, types map[string]*rpc.WorkType, amount func(*rpc.WorkType) *rpc.WorkAmount) *rpc.WorkWindow {
	first := 0
	for i, r := range l.readings {
		if current.At.Sub(r.At) >= span {
			first = i
		}
	}
	chain := append(slices.Clone(l.readings[first:]), current)
	base := chain[0]
	out := &rpc.WorkWindow{Since: base.At, Seconds: int64(current.At.Sub(base.At) / time.Second), DatabaseGrowthBytes: current.DatabaseBytes - base.DatabaseBytes}
	if cpuKnown {
		out.CPUSeconds = new(current.CPUSeconds - base.CPUSeconds)
	}
	add := func(c *rpc.WorkCount, n int64, closed bool) {
		c.Count += n
		if closed {
			c.Closed += n
		}
	}
	for i := 1; i < len(chain); i++ {
		a, b := chain[i-1], chain[i]
		closed := !a.MarketOpen && !b.MarketOpen
		add(&out.Commits, b.Commits-a.Commits, closed)
		add(&out.StatementFiles, max(0, b.StatementFiles-a.StatementFiles), closed)
		for kind, now := range b.Documents {
			// A deleted document takes its saves with it: never below zero.
			saves := max(0, now[1]-a.Documents[kind][1])
			if saves == 0 {
				continue
			}
			var bytes int64
			if now[0] > 0 {
				bytes = saves * now[2] / now[0]
			}
			count(types, rpc.WorkSourceDocument, kind, amount, saves, bytes, closed)
			add(&out.Bytes, bytes, closed)
		}
		for key, now := range b.Rows {
			rows, bytes := now[0]-a.Rows[key][0], now[1]-a.Rows[key][1]
			if rows <= 0 {
				continue
			}
			source, name, _ := strings.Cut(key, "/")
			count(types, source, name, amount, rows, bytes, closed)
			add(&out.Bytes, bytes, closed)
			switch {
			case source == rpc.WorkSourceEvent && name == l.activity.OrdersSentEvent:
				add(&out.OrdersSent, rows, closed)
			case source == rpc.WorkSourceObservation && name == l.activity.FillObservation:
				add(&out.Fills, rows, closed)
			}
		}
	}
	return out
}

func count(types map[string]*rpc.WorkType, source, name string, amount func(*rpc.WorkType) *rpc.WorkAmount, n, bytes int64, closed bool) {
	key := source + "/" + name
	t := types[key]
	if t == nil {
		t = &rpc.WorkType{Source: source, Name: name}
		types[key] = t
	}
	a := amount(t)
	a.Count += n
	a.Bytes += bytes
	if closed {
		a.Closed += n
	}
}
