// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The broker's cash interest rates (rpc.CashInterestRates), kept per broker
// scope for an hour or until a Flex fetch brings a new statement. Reading the
// statements takes the retained-statement lock, so the account read never
// waits for it: a cold or expired cache is refreshed in the background and,
// until the first read completes, the rates report that the statements have
// not been read yet.

const (
	cashInterestRatesTTL       = time.Hour
	cashInterestRefreshTimeout = 2 * time.Minute
)

// cashInterestTiersCache keeps the parsed tiers for one broker scope.
type cashInterestTiersCache struct {
	mu          sync.Mutex
	scope       stateio.BrokerScope
	at          time.Time
	stale, busy bool
	rows        []cashplan.InterestTierRow
	sectionSeen bool
	reason      string
	// statements replaces the retained-statement read in tests.
	statements func(ctx context.Context) ([]flexstmt.Statement, error)
}

// invalidate marks the cache for a re-read: a Flex fetch brought a new
// statement. The rows it holds stay served meanwhile; their value dates
// carry the clock.
func (c *cashInterestTiersCache) invalidate() {
	c.mu.Lock()
	c.stale = true
	c.mu.Unlock()
}

// cashInterestTiers returns the cached tiers for the current scope and
// starts a background read when the cache is cold, expired, stale or for
// another scope. readAt is when the rows were read; a zero readAt with a
// reason means nothing has been read for this scope yet.
func (s *Server) cashInterestTiers(now time.Time) (rows []cashplan.InterestTierRow, sectionSeen bool, reason string, readAt time.Time) {
	c := &s.flex.cashInterest
	scope := s.currentBrokerStateScope()
	c.mu.Lock()
	defer c.mu.Unlock()
	same := !c.at.IsZero() && sameBrokerScope(c.scope, scope)
	fresh := same && !c.stale && now.Sub(c.at) >= 0 && now.Sub(c.at) < cashInterestRatesTTL
	if !fresh && !c.busy {
		c.busy = true
		go s.refreshCashInterestTiers(scope)
	}
	if !same {
		return nil, false, "the broker's statements have not been read for the rates yet", time.Time{}
	}
	return c.rows, c.sectionSeen, c.reason, c.at
}

func (s *Server) refreshCashInterestTiers(scope stateio.BrokerScope) {
	parent := context.Background()
	s.mu.Lock()
	if s.serverCtx != nil {
		parent = s.serverCtx
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, cashInterestRefreshTimeout)
	defer cancel()
	s.readCashInterestTiers(ctx, scope)
}

// readCashInterestTiers reads the retained statements for scope now and
// replaces the cache; tests call it directly.
func (s *Server) readCashInterestTiers(ctx context.Context, scope stateio.BrokerScope) {
	c := &s.flex.cashInterest
	c.mu.Lock()
	read := c.statements
	c.mu.Unlock()
	if read == nil {
		read = s.fxStatements
	}
	var rows []cashplan.InterestTierRow
	seen, reason := false, ""
	if statements, err := read(ctx); err != nil {
		reason = "the broker's statements are unavailable (" + err.Error() + ")"
	} else {
		rows, seen = cashplan.InterestTiersFrom(statements)
	}
	c.mu.Lock()
	c.scope, c.at, c.rows, c.sectionSeen, c.reason = scope, s.nowUTC(), rows, seen, reason
	c.stale, c.busy = false, false
	c.mu.Unlock()
}

// annotateCashInterest attaches the broker's rates to every currency row of
// an account read, for the ledger's observed cash.
func (s *Server) annotateCashInterest(res *rpc.AccountResult) {
	if s == nil || res == nil {
		return
	}
	now := s.nowUTC()
	rows, seen, reason, readAt := s.cashInterestTiers(now)
	cashplan.AnnotateInterest(res, rows, seen, reason, readAt, now)
}
