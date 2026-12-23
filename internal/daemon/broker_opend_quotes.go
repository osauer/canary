// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/futu"
)

// opendRegimeCodes are the names the regime and the brief read every minute, after
// the book's. An input Futu does not list is simply not streamed.
var opendRegimeCodes = []string{"US.SPY", "US.QQQ", "US.HYG"}

// opendLineBudget is which names hold a streaming line. There is no number here to
// configure: the book comes first and the regime after it, recomputed from the
// current book on every refresh, and OpenD's own quota says how far that reaches.
type opendLineBudget struct {
	// refresh admits one refreshLines at a time; see lockRefresh.
	refreshOnce sync.Once
	refresh     chan struct{}

	mu     sync.Mutex
	wanted map[string]bool
	// reason is why the last refresh could not give a wanted name its line.
	reason string
	// quotes and snapshots count the last positions read's marks.
	quotes, snapshots int
	// refusedMarkets are the markets that read was refused for want of a right.
	refusedMarkets []string
}

// lockRefresh waits for the line refresh in progress, or for the caller's own
// deadline: a request to OpenD ends only with its context, so a waiter must not
// inherit the holder's. The returned func ends the refresh.
func (b *opendLineBudget) lockRefresh(ctx context.Context) (func(), error) {
	b.refreshOnce.Do(func() { b.refresh = make(chan struct{}, 1) })
	select {
	case b.refresh <- struct{}{}:
		return func() { <-b.refresh }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// allowed reports whether an ad hoc stream may take a line for the code.
func (b *opendLineBudget) allowed(code string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.wanted[code]
}

func (b *opendLineBudget) record(wanted []string, reason string) {
	set := make(map[string]bool, len(wanted))
	for _, code := range wanted {
		set[code] = true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.wanted, b.reason = set, reason
}

// recordRefusedRights keeps the markets a mark read was refused for, by right.
func (b *opendLineBudget) recordRefusedRights(err error) {
	var markets []string
	for _, one := range refusedQuoteRights(err) {
		markets = append(markets, one.Market)
	}
	slices.Sort(markets)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refusedMarkets = slices.Compact(markets)
}

// refusedQuoteRights is every missing right an error carries; a read of several
// markets joins one refusal per market.
func refusedQuoteRights(err error) []*futu.QuoteRightError {
	if one, ok := err.(*futu.QuoteRightError); ok {
		return []*futu.QuoteRightError{one}
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}
	var out []*futu.QuoteRightError
	for _, each := range joined.Unwrap() {
		out = append(out, refusedQuoteRights(each)...)
	}
	return out
}

func (b *opendLineBudget) recordMarks(quotes, snapshots int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.quotes, b.snapshots = quotes, snapshots
}

// lineSession is the OpenD session a refresh moves lines on.
type lineSession interface {
	RefreshLoad(ctx context.Context) (futu.Load, error)
	Lines() map[string]time.Time
	Subscribe(ctx context.Context, codes ...string) (futu.SessionBinding, error)
	Unsubscribe(ctx context.Context, codes ...string) error
}

// orderedLineWants is the book first, the regime after it, each name once.
func orderedLineWants(held []string) []string {
	out := make([]string, 0, len(held)+len(opendRegimeCodes))
	for _, code := range append(slices.Clone(held), opendRegimeCodes...) {
		if !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	return out
}

// refreshOpenDLines moves this daemon's lines toward the book.
func (s *Server) refreshOpenDLines(ctx context.Context, held []string) {
	s.opendBroker.opendBudget.refreshLines(ctx, s.opendBroker.opend.Connector(), held, s.logger)
}

// refreshLines moves the session's lines toward the book. OpenD's quota says
// how many lines it can hold, counting what this session already has, since another
// client on the same OpenD spends the same quota. A line outside the reach is
// released, and one still inside its minimum hold waits for the next refresh, so a
// new holding always takes a line within a minute of arriving. A refused subscribe
// is the name's snapshot delivery, not a failure.
//
// Refreshes run one at a time. Each plans from the lines it read, so with two at
// once the older plan could retake a line the newer one had just released, and
// spend the quota the new holding needed.
func (b *opendLineBudget) refreshLines(ctx context.Context, conn lineSession, held []string, logger *Logger) {
	done, err := b.lockRefresh(ctx)
	if err != nil {
		return
	}
	defer done()
	load, err := conn.RefreshLoad(ctx)
	if err != nil {
		return
	}
	lines := conn.Lines()
	capacity := len(lines) + load.SubscriptionsRemaining
	wants := orderedLineWants(held)
	reach := wants[:min(len(wants), max(capacity, 0))]
	for code := range lines {
		if !slices.Contains(reach, code) {
			if err := conn.Unsubscribe(ctx, code); err != nil && !errors.Is(err, futu.ErrSubscriptionHeld) {
				logger.Debugf("opend: release %s: %v", code, err)
			}
		}
	}
	reason := ""
	if len(reach) < len(wants) {
		reason = "subscription quota"
	}
	for _, code := range reach {
		if _, ok := lines[code]; ok {
			continue
		}
		if _, err := conn.Subscribe(ctx, code); err != nil {
			if errors.Is(err, futu.ErrQuotaExhausted) {
				reason = "subscription quota"
				break
			}
			if !errors.Is(err, futu.ErrPaced) {
				logger.Debugf("opend: line for %s: %v", code, err)
			}
		}
	}
	b.record(reach, reason)
}

// opendMarks prices held names: a streaming line where one exists, else one
// snapshot batch. The second return is the codes that came from the batch.
func (s *Server) opendMarks(ctx context.Context, codes []string) (map[string]*broker.Quote, map[string]bool) {
	marks := s.opendBroker.opend.Snapshot()
	var missing []string
	for _, code := range codes {
		if marks[code] == nil || marks[code].Last <= 0 {
			missing = append(missing, code)
		}
	}
	fromBatch := map[string]bool{}
	if len(missing) == 0 {
		s.opendBroker.opendBudget.recordRefusedRights(nil)
		return marks, fromBatch
	}
	batch, err := s.opendBroker.opend.ReadSnapshots(ctx, missing)
	if err != nil {
		s.logger.Debugf("opend: snapshot batch: %v", err)
	}
	s.opendBroker.opendBudget.recordRefusedRights(err)
	for code, quote := range batch {
		marks[code] = quote
		fromBatch[code] = true
	}
	return marks, fromBatch
}

// opendQuoteSentence is the brief's line on the split, empty when every quote
// streams and nothing was refused.
func (s *Server) opendQuoteSentence() string {
	load := s.opendBroker.opend.Connector().Load()
	s.opendBroker.opendBudget.mu.Lock()
	quotes, snapshots := s.opendBroker.opendBudget.quotes, s.opendBroker.opendBudget.snapshots
	refused := s.opendBroker.opendBudget.refusedMarkets
	s.opendBroker.opendBudget.mu.Unlock()
	sentence := ""
	if snapshots > 0 && quotes > 0 {
		sentence = fmt.Sprintf("%d of %d quotes are snapshots", snapshots, quotes)
		if load.SubscriptionQuota > 0 {
			sentence += fmt.Sprintf("; %d of %d subscriptions in use", load.SubscriptionsUsed, load.SubscriptionQuota)
		}
	}
	if len(refused) > 0 {
		missing := fmt.Sprintf("this OpenD login has no %[1]s quote right, so %[1]s holdings show the price OpenD reports with the holding, not a market quote", strings.Join(refused, ", "))
		if sentence != "" {
			return sentence + "; " + missing
		}
		return missing
	}
	return sentence
}

// quoteDeliveryOf is the wire's delivery word for a seam quote.
func quoteDeliveryOf(q *broker.Quote) string {
	if q == nil {
		return ""
	}
	return q.Delivery
}

// errStreamingNotAvailable answers a stream request for a name without a line.
var errStreamingNotAvailable = &rpc.Error{Code: rpc.CodeNotApplicable, Message: "OpenD streams the held and regime names; read this name as one quote"}
