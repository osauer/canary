// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/broker"
	brokerIBKR "github.com/osauer/canary/v3/internal/broker/ibkr"
	"github.com/osauer/canary/v3/pkg/ibkr/twssim"
)

// briefQuoteLines are the request IDs of the quote lines the client opened
// for symbol, and those it cancelled, as the broker read them.
func (d *simDesk) briefQuoteLines(symbol string) (opened, cancelled []string) {
	var all []string
	for _, f := range d.sim.Recorder().Frames() {
		switch {
		case f.Name == "reqMktData" && len(f.Fields) > 3 && f.Fields[3] == symbol:
			opened = append(opened, f.Fields[1])
		case f.Name == "cancelMktData" && len(f.Fields) > 1:
			all = append(all, f.Fields[1])
		}
	}
	for _, id := range all {
		if slices.Contains(opened, id) {
			cancelled = append(cancelled, id)
		}
	}
	return opened, cancelled
}

// Brief quote reads open and cancel only their own line. Beside a stream
// they share its line and never cancel it on the wire, also while the
// stream leaves and rejoins between them.
func TestSimulatedTWSBriefQuotesNeverCancelAHeldStream(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	c := d.srv.gatewayConnectorForTest()
	const symbol = "SYNB"
	lookAt := func(symbol string) {
		_, _ = brokerIBKR.BriefQuote(t.Context(), c, symbol, nil, 2*time.Second, func(q broker.BriefQuote) bool { return q.Bid > 0 })
	}
	look := func() { lookAt(symbol) }
	// fence is a lone read of a symbol nothing else reads (SYNX is not held
	// in the default book): once the cancel of the line it opened has
	// reached the broker, every cancel sent before it has too.
	fence := func() {
		before, _ := d.briefQuoteLines("SYNX")
		lookAt("SYNX")
		d.waitFor("the fence read's cancel", 10*time.Second, func() bool {
			opened, cancelled := d.briefQuoteLines("SYNX")
			for _, id := range opened {
				if !slices.Contains(before, id) {
					return slices.Contains(cancelled, id)
				}
			}
			return false
		})
	}

	// Alone: the read opens a line and cancels it.
	look()
	d.waitFor("the lone read's cancel", 10*time.Second, func() bool {
		_, cancelled := d.briefQuoteLines(symbol)
		return len(cancelled) > 0
	})
	opened, cancelled := d.briefQuoteLines(symbol)
	if len(opened) != 1 || !slices.Equal(opened, cancelled) {
		t.Fatalf("a lone brief read: opened %v, cancelled %v; want its one line opened and cancelled", opened, cancelled)
	}
	if _, ok := c.MarketDataForSymbol(symbol); ok {
		t.Fatal("a lone brief read left its line in the cache")
	}

	// Beside a stream: reads share the stream's line.
	if err := c.SubscribeMarketData(t.Context(), symbol, nil); err != nil {
		t.Fatalf("stream subscribe: %v", err)
	}
	d.waitFor("the stream's line on the wire", 10*time.Second, func() bool {
		opened, _ := d.briefQuoteLines(symbol)
		return len(opened) == 2
	})
	opened, _ = d.briefQuoteLines(symbol)
	stream := opened[len(opened)-1]
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 5 {
				look()
			}
		})
	}
	wg.Wait()
	fence()
	opened, cancelled = d.briefQuoteLines(symbol)
	if opened[len(opened)-1] != stream || slices.Contains(cancelled, stream) {
		t.Fatalf("brief reads beside a stream: opened %v, cancelled %v; the stream's line %s must stay the only open one", opened, cancelled, stream)
	}

	// The stream leaves and rejoins while reads come and go: once it holds
	// the symbol again, its line is open on the wire.
	for range 8 {
		wg.Go(func() {
			for range 5 {
				look()
			}
		})
	}
	wg.Go(func() {
		for range 10 {
			_ = c.UnsubscribeMarketData(symbol)
			if err := c.SubscribeMarketData(t.Context(), symbol, nil); err != nil {
				t.Errorf("stream resubscribe: %v", err)
				return
			}
		}
	})
	wg.Wait()
	fence()
	if _, ok := c.MarketDataForSymbol(symbol); !ok {
		t.Fatal("the stream holds the symbol, but its line left the cache")
	}
	opened, cancelled = d.briefQuoteLines(symbol)
	if live := opened[len(opened)-1]; slices.Contains(cancelled, live) {
		t.Fatalf("the stream holds the symbol, but its line %s was cancelled on the wire (opened %v, cancelled %v)", live, opened, cancelled)
	}
}
