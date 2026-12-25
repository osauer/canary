// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import "time"

// Seams for tests in other packages. Production code never calls them.

// Test helpers on Cache.
func (c *Cache) SetClockForTest(clock func() time.Time) {
	c.mu.Lock()
	c.clock = clock
	c.mu.Unlock()
}

func (c *Cache) SetFetchURLForTest(u string) {
	c.mu.Lock()
	c.fetchURL = u
	c.mu.Unlock()
}

func (c *Cache) SetSymbolStateForTest(sym string, state SymbolState) {
	c.mu.Lock()
	c.symbols[sym] = state
	c.mu.Unlock()
}

func (c *Cache) SymbolStateForTest(sym string) (SymbolState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.symbols[sym]
	return st, ok
}

func (c *Cache) SetEventsForTest(sym string, evs []Event) {
	c.mu.Lock()
	c.events[sym] = evs
	c.mu.Unlock()
}

// NewTerminalStoreForTest constructs an in-memory TerminalStore seeded with records.
func NewTerminalStoreForTest(revision int64, reviewedAt time.Time, records ...TerminalRecord) *TerminalStore {
	byConID := make(map[int]earningsTerminalStored, len(records))
	for _, r := range records {
		byConID[r.Contract.ConID] = earningsTerminalStored{
			record:      r,
			fingerprint: terminalRecordFingerprint(r),
		}
	}
	return &TerminalStore{
		revision:   revision,
		reviewedAt: reviewedAt,
		byConID:    byConID,
	}
}

func (s *TerminalStore) DeleteConIDForTest(conID int) {
	s.mu.Lock()
	delete(s.byConID, conID)
	s.mu.Unlock()
}

func (s *TerminalStore) ClearRecordsForTest() map[int]TerminalRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := make(map[int]TerminalRecord, len(s.byConID))
	for id, st := range s.byConID {
		prev[id] = st.record
	}
	s.byConID = nil
	return prev
}

func (s *TerminalStore) RestoreRecordsForTest(records map[int]TerminalRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byConID = make(map[int]earningsTerminalStored, len(records))
	for id, r := range records {
		s.byConID[id] = earningsTerminalStored{
			record:      r,
			fingerprint: terminalRecordFingerprint(r),
		}
	}
}

func (s *TerminalStore) BumpRevisionForTest() {
	s.mu.Lock()
	s.revision++
	s.mu.Unlock()
}
