// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// contractKey identifies one routed stock contract for the purpose of
// remembering the broker's business classification of it.
type contractKey struct {
	Symbol, SecType, Currency, Exchange, PrimaryExch string
}

func contractKeyOf(c ibkrlib.Contract) contractKey {
	return contractKey{
		Symbol: strings.ToUpper(c.Symbol), SecType: strings.ToUpper(c.SecType), Currency: strings.ToUpper(c.Currency),
		Exchange: strings.ToUpper(c.Exchange), PrimaryExch: strings.ToUpper(c.PrimaryExch),
	}
}

// ClassificationCache remembers broker classifications for exactly one connector session. A different binding empties it: contract details are
// stable within a session, and re-resolving them on every snapshot is what
// bounded the old lookup to twelve names. Confirmed-empty answers are cached
// too; transport failures and timeouts are not stored, so the next call
// tries again. The binding type is a parameter so tests can drive session
// changes without a live connector.
type ClassificationCache[B comparable] struct {
	mu      sync.Mutex
	binding B
	entries map[contractKey]ibkrlib.MarketClassification
}

// NewClassificationCache is an empty cache.
func NewClassificationCache[B comparable]() *ClassificationCache[B] {
	return &ClassificationCache[B]{entries: map[contractKey]ibkrlib.MarketClassification{}}
}

func (c *ClassificationCache[B]) rebind(binding B) {
	if c.binding != binding {
		c.binding = binding
		c.entries = map[contractKey]ibkrlib.MarketClassification{}
	}
}

func (c *ClassificationCache[B]) get(binding B, key contractKey) (ibkrlib.MarketClassification, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rebind(binding)
	mc, ok := c.entries[key]
	return mc, ok
}

func (c *ClassificationCache[B]) put(binding B, key contractKey, mc ibkrlib.MarketClassification) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rebind(binding)
	c.entries[key] = mc
}

// ClassificationResolver answers the broker's classification for one routed contract, or false
// when the answer is unavailable this call.
type ClassificationResolver func(ctx context.Context, contract ibkrlib.Contract) (ibkrlib.MarketClassification, bool)

// Lookup bounds. Four workers keep the contract-details lane shared with
// interactive calls; the phase deadline keeps a large book inside the RPC
// budget on its first, uncached snapshot. Names left unresolved by the
// deadline are unclassified for this call and resolve on the next one.
const (
	classificationWorkers  = 4
	classificationDeadline = 20 * time.Second
)

// ClassifyUnderlyings classifies every underlying group in the book. The free sources decide S&P names and the embedded funds; the
// resolver is asked only where they are silent and the group is unambiguous
// and expected to quote; route names the contract it is asked for.
func ClassifyUnderlyings(ctx context.Context, p *rpc.PositionsResult, route func(rpc.ContractParams) (ibkrlib.Contract, error), resolve ClassificationResolver) map[string]Classification {
	broker := map[string]ibkrlib.MarketClassification{}
	var mu sync.Mutex
	if resolve != nil {
		phase, cancel := context.WithTimeout(ctx, classificationDeadline)
		defer cancel()
		var wg sync.WaitGroup
		sem := make(chan struct{}, classificationWorkers)
		for _, g := range p.ByUnderlying {
			if classificationSettledWithoutBroker(g.Underlying) || !classificationUnambiguous(g.Underlying, p) {
				continue
			}
			contract, ok := rpc.UnderlyingMarketContract(g)
			if !ok || !rpc.ExpectsMarketDataGroup(g) {
				continue
			}
			wg.Go(func() {
				select {
				case sem <- struct{}{}:
				case <-phase.Done():
					return
				}
				defer func() { <-sem }()
				routed, err := route(contract)
				if err != nil {
					return
				}
				mc, ok := resolve(phase, routed)
				if !ok {
					return
				}
				mu.Lock()
				broker[strings.ToUpper(g.Underlying)] = mc
				mu.Unlock()
			})
		}
		wg.Wait()
	}
	classes := make(map[string]Classification, len(p.ByUnderlying))
	for _, g := range p.ByUnderlying {
		key := strings.ToUpper(g.Underlying)
		classes[key] = classifyUnderlying(key, broker[key])
	}
	return classes
}

// CachedClassifications answers from the cache for the given session binding and asks lookup otherwise. A confirmed answer, including
// an empty one, is remembered for the session; an error is not, except the
// broker's own verdict that it has no definition for the contract, which a
// delisted holding would otherwise draw on every snapshot.
func CachedClassifications[B comparable](cache *ClassificationCache[B], binding B, lookup func(context.Context, ibkrlib.Contract) (ibkrlib.MarketClassification, error), warnf func(format string, args ...any)) ClassificationResolver {
	return func(ctx context.Context, contract ibkrlib.Contract) (ibkrlib.MarketClassification, bool) {
		key := contractKeyOf(contract)
		if mc, ok := cache.get(binding, key); ok {
			return mc, true
		}
		mc, err := lookup(ctx, contract)
		if errors.Is(err, ibkrlib.ErrContractNoDefinition) {
			cache.put(binding, key, ibkrlib.MarketClassification{})
			return ibkrlib.MarketClassification{}, true
		}
		if err != nil {
			return ibkrlib.MarketClassification{}, false
		}
		if _, mapped := gicsFromIBKR(mc.Industry, mc.Category); !mapped && !isFundStockType(mc.StockType) && mc.Industry != "" {
			// A broker pairing the map does not know is worth a line: it is
			// how the map grows. No symbol: the pairing is not a holding.
			warnf("portfolio classification: broker industry %q category %q stock type %q has no GICS sector", mc.Industry, mc.Category, mc.StockType)
		}
		cache.put(binding, key, mc)
		return mc, true
	}
}

// Do not spread one exact listing's classification across ambiguous inventory.
func classificationUnambiguous(symbol string, p *rpc.PositionsResult) bool {
	stockIDs := map[int]bool{}
	currencies := map[string]bool{}
	for _, row := range append(append([]rpc.PositionView{}, p.Stocks...), p.Options...) {
		if !strings.EqualFold(row.Symbol, symbol) {
			continue
		}
		if row.Currency == "" {
			return false
		}
		currencies[row.Currency] = true
		if row.SecType == "STOCK" || row.SecType == "STK" {
			if row.ConID <= 0 {
				return false
			}
			stockIDs[row.ConID] = true
		}
	}
	return len(currencies) == 1 && len(stockIDs) <= 1
}
