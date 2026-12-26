// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"sync"
	"time"
)

// Market-data feed modes a test or canary-sim's ctl feed command sets per
// contract.
// Live is the default: a live, two-sided quote. Delayed answers with
// IBKR's delayed market-data type (3) and the same ticks, so a client that
// needs live data refuses it. None answers nothing at all, as a line whose
// data never arrives. OneSided sends the bid alone. NoGreeks sends the
// quote without option computations, so an option's delta is unknown.
// CorrectedFrozen first calls the line live and sends the quote, then calls it
// frozen (type 2) 200 ms later, as the gateway does on a closed market.
const (
	FeedLive            = "live"
	FeedDelayed         = "delayed"
	FeedNone            = "none"
	FeedOneSided        = "one-sided"
	FeedNoGreeks        = "no-greeks"
	FeedCorrectedFrozen = "corrected-frozen"
)

// frozenCorrection is how long after the quote a FeedCorrectedFrozen line is
// called frozen.
const frozenCorrection = 200 * time.Millisecond

// quoteFeeds holds the per-contract feed modes and spread overrides.
type quoteFeeds struct {
	mu     sync.Mutex
	mode   map[int]string
	spread map[int]float64
	touch  map[int][2]float64
	mid    map[int]bool
}

// SetTouch quotes a contract at exactly bid and ask from now on; zeros
// restore its own quote.
func (s *Server) SetTouch(conID int, bid, ask float64) error {
	if bid < 0 || ask < 0 || ask > 0 && ask < bid {
		return fmt.Errorf("twssim: touch %g/%g is not a market", bid, ask)
	}
	if _, ok := s.book.instrument(conID); !ok {
		return fmt.Errorf("twssim: contract %d is not listed", conID)
	}
	s.feeds.mu.Lock()
	if s.feeds.touch == nil {
		s.feeds.touch = map[int][2]float64{}
	}
	if bid == 0 && ask == 0 {
		delete(s.feeds.touch, conID)
	} else {
		s.feeds.touch[conID] = [2]float64{bid, ask}
	}
	s.feeds.mu.Unlock()
	s.workStops()
	return nil
}

// SetMidFill makes a contract's limit orders at or through the midpoint,
// to the tick, fill at their limit, as a market with buyers inside the spread
// does; off (the default) they rest until they reach the touch.
func (s *Server) SetMidFill(conID int, on bool) {
	s.feeds.mu.Lock()
	defer s.feeds.mu.Unlock()
	if s.feeds.mid == nil {
		s.feeds.mid = map[int]bool{}
	}
	s.feeds.mid[conID] = on
}

func (s *Server) midFills(conID int) bool {
	s.feeds.mu.Lock()
	defer s.feeds.mu.Unlock()
	return s.feeds.mid[conID]
}

// SetFeed sets how a contract's market data is answered from now on.
func (s *Server) SetFeed(conID int, mode string) error {
	switch mode {
	case FeedLive, FeedDelayed, FeedNone, FeedOneSided, FeedNoGreeks, FeedCorrectedFrozen:
	default:
		return fmt.Errorf("twssim: feed %q: live, delayed, none, one-sided, no-greeks or corrected-frozen", mode)
	}
	if _, ok := s.book.instrument(conID); !ok {
		return fmt.Errorf("twssim: contract %d is not listed", conID)
	}
	s.feeds.mu.Lock()
	defer s.feeds.mu.Unlock()
	if s.feeds.mode == nil {
		s.feeds.mode = map[int]string{}
	}
	if mode == FeedLive {
		delete(s.feeds.mode, conID)
		return nil
	}
	s.feeds.mode[conID] = mode
	return nil
}

// SetSpread quotes a contract pct percent of its price wide, around its
// price, from now on (an option's price still follows its underlying);
// zero restores the book's own spread.
func (s *Server) SetSpread(conID int, pct float64) error {
	if pct < 0 || pct >= 200 {
		return fmt.Errorf("twssim: spread %g%% of the price is out of range", pct)
	}
	if _, ok := s.book.instrument(conID); !ok {
		return fmt.Errorf("twssim: contract %d is not listed", conID)
	}
	s.feeds.mu.Lock()
	if s.feeds.spread == nil {
		s.feeds.spread = map[int]float64{}
	}
	if pct == 0 {
		delete(s.feeds.spread, conID)
	} else {
		s.feeds.spread[conID] = pct
	}
	s.feeds.mu.Unlock()
	s.workStops()
	return nil
}

// feedFor applies a contract's feed mode and spread override to its quote.
func (s *Server) feedFor(in Instrument, q quote) (quote, string) {
	s.feeds.mu.Lock()
	mode, pct := s.feeds.mode[in.ConID], s.feeds.spread[in.ConID]
	touch, fixed := s.feeds.touch[in.ConID]
	s.feeds.mu.Unlock()
	if pct > 0 && in.Price > 0 {
		q.bid = roundTo(in.Price*(1-pct/200), in.MinTick)
		q.ask = roundTo(in.Price*(1+pct/200), in.MinTick)
	}
	if fixed {
		q.bid, q.ask = touch[0], touch[1]
	}
	if mode == FeedOneSided {
		q.ask = 0
	}
	if mode == "" {
		mode = FeedLive
	}
	return q, mode
}
