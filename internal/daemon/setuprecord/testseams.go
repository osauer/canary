// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

// HeldRow is one cached baseline: the latest session it served and the
// dates it holds.
type HeldRow struct {
	Session string
	Dates   []string
}

// OnGateWaitForTest calls fn when a request finds the gate busy.
func (p *Bars) OnGateWaitForTest(fn func()) { p.waitForTest = fn }

// OnCurrentWaitForTest calls fn when a request waits for another's read.
func (p *Bars) OnCurrentWaitForTest(fn func()) { p.currentWaitForTest = fn }

// ForgetBaselinesForTest drops every baseline, as evictions would.
func (p *Bars) ForgetBaselinesForTest() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rows = nil
}

// HeldForTest is every cached baseline by its key.
func (p *Bars) HeldForTest() map[string]HeldRow {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]HeldRow{}
	for key, row := range p.rows {
		held := HeldRow{Session: row.session}
		for date := range row.sessions {
			held.Dates = append(held.Dates, date)
		}
		out[key] = held
	}
	return out
}

// IdleForTest reports that no write is running or owed.
func (c *Coverage) IdleForTest() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.flushing && len(c.dirty) == 0
}

// InMemoryForTest counts the sessions memory holds.
func (c *Coverage) InMemoryForTest() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sessions)
}
