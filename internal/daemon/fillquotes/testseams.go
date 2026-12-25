// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import "github.com/osauer/canary/v5/internal/rpc"

// NewForTest is a store in memory, without daemon.db behind it.
func NewForTest[A comparable]() *Store[A] {
	return &Store[A]{records: map[string]storedFill{}, claimed: map[string]bool{}}
}

// RetainForTest puts a record in memory as if it had been captured.
func (rt *Store[A]) RetainForTest(account string, rec rpc.FillQuoteRecord) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.records[rec.ExecID] = storedFill{Account: account, Record: rec}
}

// PendingForTest counts the captures whose durable write is not confirmed.
func (rt *Store[A]) PendingForTest() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.pending)
}
