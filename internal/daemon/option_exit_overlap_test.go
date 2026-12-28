// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// timedEvidenceSource answers each broker read after its own delay, or fails
// it then. A read is named by its contract id, a currency by its code. Every
// receipt carries the moment the test began, so two collections differ in
// nothing but which read finished first.
type timedEvidenceSource struct {
	*optionEvidenceFixture
	delay func(read string) time.Duration
	fails map[string]bool

	mu              sync.Mutex
	open, most      int
	begun, finished []string
}

func (s *timedEvidenceSource) wait(ctx context.Context, read string) error {
	s.mu.Lock()
	s.begun = append(s.begun, read)
	s.open++
	s.most = max(s.most, s.open)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.open--
		s.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.delay(read)):
	}
	if s.fails[read] {
		return errors.New("synthetic read failure")
	}
	s.mu.Lock()
	s.finished = append(s.finished, read)
	s.mu.Unlock()
	return nil
}

func (s *timedEvidenceSource) option(ctx context.Context, c rpc.ContractParams) (*ibkr.OptionRiskMeasurement, error) {
	if err := s.wait(ctx, fmt.Sprint(c.ConID)); err != nil {
		return nil, err
	}
	return s.optionEvidenceFixture.option(ctx, c)
}

func (s *timedEvidenceSource) quote(ctx context.Context, c rpc.ContractParams) (rpc.OrderQuoteSnapshot, error) {
	if err := s.wait(ctx, fmt.Sprint(c.ConID)); err != nil {
		return rpc.OrderQuoteSnapshot{}, err
	}
	return s.optionEvidenceFixture.quote(ctx, c)
}

func (s *timedEvidenceSource) fx(ctx context.Context, currency, base string) (orderNotionalAuthority, error) {
	if currency != base {
		if err := s.wait(ctx, currency); err != nil {
			return orderNotionalAuthority{}, err
		}
	}
	return s.optionEvidenceFixture.fx(ctx, currency, base)
}

// timedBook is the evidence fixture's one put behind the given stock lines,
// each at a price of its own. Lines from euroFrom on are held in euros.
func timedBook(t *testing.T, stocks, euroFrom int, delay func(string) time.Duration, fails ...string) (*timedEvidenceSource, *rpc.PositionsResult, func() time.Time) {
	t.Helper()
	f, pos, now := newOptionEvidenceFixture()
	put, putRaw := pos.Options, f.scope.Positions[1]
	pos.Stocks, f.scope.Positions = nil, nil
	f.prices = map[int]rpc.OrderQuoteSnapshot{}
	for i := range stocks {
		row := rpc.PositionView{ConID: timedStock + i, Symbol: fmt.Sprintf("SYN%d", i), SecType: "STK", Exchange: "SMART", Currency: "USD", Quantity: 10, AvgCost: 100}
		if i >= euroFrom {
			row.Exchange, row.Currency = "IBIS", "EUR"
		}
		c, _ := optionexit.ExactContract(row)
		pos.Stocks = append(pos.Stocks, row)
		f.scope.Positions = append(f.scope.Positions, &ibkr.RawPosition{Account: f.scope.Scope.Account, Contract: *previewIBKRContract(c), Position: row.Quantity, AverageCost: row.AvgCost})
		price := 100 + float64(i)
		f.prices[row.ConID] = rpc.OrderQuoteSnapshot{Bid: &price, Ask: &price, DataType: rpc.MarketDataLive, PriceAt: now}
	}
	pos.Options = put
	f.scope.Positions = append(f.scope.Positions, putRaw)
	fx, err := newCrossCurrencyOrderNotionalAuthority(1, "EUR", "USD", 1.1, now, rpc.MarketDataLive)
	if err != nil {
		t.Fatal(err)
	}
	f.fxEvidence = fx
	src := &timedEvidenceSource{optionEvidenceFixture: f, delay: delay, fails: map[string]bool{}}
	for _, read := range fails {
		src.fails[read] = true
	}
	// The bubble's clock starts in 2000; the book is read on an open session.
	began := time.Now()
	return src, pos, func() time.Time { return now.Add(time.Since(began)) }
}

const timedStock = 910000

func sameDelay(d time.Duration) func(string) time.Duration {
	return func(string) time.Duration { return d }
}

// A quote takes about half a second, because a line called live can still be
// corrected. A book of sixty lines is measured inside the evidence lifetime,
// which still counts from before the first read; a book too large for it is
// not measured, however many of its lines answered.
func TestOptionExitMeasuresASixtyLineBookInsideTheEvidenceLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src, pos, clock := timedBook(t, 59, 40, sameDelay(600*time.Millisecond))
		started := clock()
		ev := collectOptionExitEvidence(t.Context(), src, pos, risk.DefaultRulebookPolicy(), started, clock)
		if ev.Failure != "" || ev.Fingerprint == "" || len(ev.Underlyings) != 1 {
			t.Fatalf("a book of 60 lines was not measured: failure %q after %s", ev.Failure, clock().Sub(started))
		}
		if !ev.AsOf.Equal(started) {
			t.Fatalf("evidence dated %s, want the moment before the first read %s", ev.AsOf, started)
		}
		if len(src.begun) != 61 || src.most > optionExitReadSlots {
			t.Fatalf("%d reads, %d at once: want each line and the euro read once, at most %d at once", len(src.begun), src.most, optionExitReadSlots)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		src, pos, clock := timedBook(t, 200, 200, sameDelay(600*time.Millisecond))
		started := clock()
		ev := collectOptionExitEvidence(t.Context(), src, pos, risk.DefaultRulebookPolicy(), started, clock)
		if ev.Failure != "portfolio_price_unavailable" || ev.Fingerprint != "" || clock().Sub(started) != optionexit.EvidenceBudget {
			t.Fatalf("a book too large for the lifetime: failure %q, fingerprint %q after %s", ev.Failure, ev.Fingerprint, clock().Sub(started))
		}
	})
}

// The fingerprint names what was measured, not which line answered first.
func TestOptionExitFingerprintDoesNotDependOnWhichReadFinishesFirst(t *testing.T) {
	order := []string{"910000", "910001", "EUR", "910002", "910003", "42"}
	measure := func(delay func(string) time.Duration) (ev optionexit.Evidence, finished []string) {
		synctest.Test(t, func(t *testing.T) {
			src, pos, clock := timedBook(t, 4, 2, delay)
			ev = collectOptionExitEvidence(t.Context(), src, pos, risk.DefaultRulebookPolicy(), clock(), clock)
			finished = src.finished
		})
		if ev.Failure != "" || ev.Fingerprint == "" {
			t.Fatalf("the book was not measured: %q", ev.Failure)
		}
		return ev, finished
	}
	step := func(rank func(i int) int) func(string) time.Duration {
		return func(read string) time.Duration {
			return time.Duration(1+rank(slices.Index(order, read))) * 100 * time.Millisecond
		}
	}
	first, inOrder := measure(step(func(i int) int { return i }))
	second, reversed := measure(step(func(i int) int { return len(order) - i }))
	if slices.Equal(inOrder, reversed) {
		t.Fatalf("both collections finished in the order %v: nothing was compared", inOrder)
	}
	if first.Fingerprint != second.Fingerprint {
		t.Fatalf("finishing as %v and as %v gave two fingerprints", inOrder, reversed)
	}
}

// The reported failure is the first by book order. A later line that fails
// sooner neither hides an earlier failure nor makes one of an earlier line
// that still answers; it ends the reads behind it.
func TestOptionExitReportsTheFirstFailureByBookOrder(t *testing.T) {
	slowStocks := func(read string) time.Duration {
		if read == "EUR" || read == "42" {
			return 100 * time.Millisecond
		}
		return 900 * time.Millisecond
	}
	for _, tc := range []struct {
		name             string
		stocks, euroFrom int
		delay            func(string) time.Duration
		fails            []string
		want             string
		took             time.Duration
	}{
		{"an earlier line fails later", 2, 2, slowStocks, []string{"910001", "42"}, "portfolio_price_unavailable", 900 * time.Millisecond},
		{"an earlier line still answers", 2, 2, slowStocks, []string{"42"}, "exact_model_unavailable", 900 * time.Millisecond},
		{"a currency fails before its line", 2, 1, slowStocks, []string{"EUR", "910001", "42"}, "currency_data_unavailable", 900 * time.Millisecond},
		{"the lines behind it are given up", 60, 60, func(read string) time.Duration {
			if read == "910000" {
				return 100 * time.Millisecond
			}
			return 900 * time.Millisecond
		}, []string{"910000"}, "portfolio_price_unavailable", 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				src, pos, clock := timedBook(t, tc.stocks, tc.euroFrom, tc.delay, tc.fails...)
				started := clock()
				ev := collectOptionExitEvidence(t.Context(), src, pos, risk.DefaultRulebookPolicy(), started, clock)
				if ev.Failure != tc.want || ev.Fingerprint != "" {
					t.Fatalf("failure %q, want %q", ev.Failure, tc.want)
				}
				if took := clock().Sub(started); took != tc.took || len(src.begun) > optionExitReadSlots+1 {
					t.Fatalf("answered after %s and %d reads, want %s and none begun behind the failure", took, len(src.begun), tc.took)
				}
			})
		})
	}
}

// The reads run beside each other, each on its own goroutine, where a panic
// would end the daemon. One in a read is that read's failure, by the code an
// unusable answer has, and the log keeps where it came from.
func TestOptionExitAPanickingReadIsThatReadsFailure(t *testing.T) {
	f, pos, now := newOptionEvidenceFixture()
	var log bytes.Buffer
	f.scope.warnf = NewLogger(&log, "info").Warnf
	f.onRead = func() { panic("synthetic read defect") }
	ev := collectOptionExitEvidence(t.Context(), f, pos, risk.DefaultRulebookPolicy(), now, func() time.Time { return now })
	if ev.Failure != "exact_model_unavailable" || ev.Fingerprint != "" {
		t.Fatalf("a panicking model read: %+v, want the model unavailable", ev)
	}
	if said := log.String(); !strings.Contains(said, "synthetic read defect") || !strings.Contains(said, "readOptionExitLine") {
		t.Fatalf("the log does not name the panic and its stack: %q", said)
	}
}
