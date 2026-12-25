// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/quoterow"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func (s *Server) handleAddMarket(ctx context.Context, req *rpc.Request) (*rpc.AddMarketResult, error) {
	var p rpc.AddMarketParams
	if err := decodeFor(api.AddMarket, req.Params, &p); err != nil {
		return nil, err
	}
	if err := validateAddMarketUnderlying(p); err != nil {
		return nil, err
	}
	u := p.Underlying
	side := s.addSide(p.Right)
	if err := validateAddMarketPicks(p, side); err != nil {
		return nil, err
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil, s.gatewayUnavailableError()
	}
	binding, ok := c.CaptureHistoricalSession()
	if !ok {
		return nil, s.gatewayUnavailableError()
	}
	authority := s.setupQuoteAuthority(c, binding)
	if authority == nil {
		return nil, s.gatewayUnavailableError()
	}
	timing := newAddMarketTiming()
	exact, err := s.addMarketUnderlying(ctx, c, binding, u)
	timing.lap("underlying")
	if err != nil {
		return nil, err
	}
	now := s.orderNow()
	session := addOptionsCalendar(now)
	class := &addClassSession{calendar: session, now: now}
	// Keep the exact underlying's shared read subscription alive while metadata
	// loads and TWS computes option models. The snapshot below consumes this same
	// cache; a private exact-session quote line would leave it waiting on a second
	// subscription. Option quote/model evidence remains independently session-bound.
	if session.mode != "unavailable" && (p.Discover || p.Selected != nil || len(p.Refresh) > 0 || p.Ladder != nil) {
		_, release, err := s.marketCaches.subs.HoldContract(ctx, exact.Contract)
		if err != nil {
			return nil, err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			release(cleanup)
		}()
	}
	lotMin, lotIncrement := exact.StockLot()
	underlying := rpc.AddUnderlying{ContractParams: setupOptionContract(exact.Contract), MinSize: lotMin, SizeIncrement: lotIncrement}
	out := &rpc.AddMarketResult{Version: 1, Underlying: underlying, OptionsSession: session.current, OptionsLastSession: session.last, OptionMode: session.mode, OptionCap: s.addOptionCap()}
	out.PriceIncrements = addPriceRules(ctx, c, binding, exact)
	timing.lap("rules")
	var expiries []rpc.SetupOptionExpiry
	var listing map[string][]ibkr.ExpiryClassedStrikes
	if (p.Discover || p.Ladder != nil) && session.mode != "unavailable" {
		listing, err = s.addOptionChain(ctx, c, binding, exact.Contract, 10*time.Second)
		if err != nil {
			return nil, err
		}
		expiries, _ = setupOptionExpiries(listing, time.Now())
	}
	timing.lap("listing")
	// Read after metadata so callbacks received during those broker round trips
	// reach strike ranking instead of retaining an earlier empty snapshot.
	raw, _ := json.Marshal(rpc.QuoteSnapshotParams{Contract: out.Underlying.ContractParams, TimeoutMs: 3000})
	out.Quote, err = s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
	timing.lap("spot")
	if err != nil {
		return nil, err
	}
	m := addMarketRead{side: side, c: c, binding: binding, under: exact.Contract, listing: listing, class: class, mode: session.mode}
	if p.Selected != nil {
		row, err := s.addSelectedRow(ctx, m, *p.Selected)
		if err != nil {
			return nil, err
		}
		out.Selected = row
	}
	if p.Ladder != nil && session.mode != "unavailable" {
		out.Ladder = s.addLadder(ctx, m.side, m.c, m.binding, m.under, listing, *p.Ladder, class)
	}
	var rows []rpc.AddCallCandidate
	if len(p.Refresh) > 0 {
		rows = s.addRefreshRows(ctx, m, p.Refresh)
	}
	if p.Discover {
		var spent []string
		rows, spent = s.addDiscoveryRows(ctx, m, expiries, out.Quote)
		timing.lap("horizons")
		s.warnAddMarketSlow(u.Symbol, session.mode, timing, spent)
	}
	if side.right == "P" {
		if len(rows) > 0 {
			out.Puts = rows
		}
		s.addPutCoverRead(ctx, out)
	} else if len(rows) > 0 {
		out.Calls = rows
	}
	if !c.HistoricalSessionCurrent(binding) || !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return nil, fmt.Errorf("broker session changed during Add discovery")
	}
	settled := class.result()
	out.OptionsSession, out.OptionsLastSession, out.OptionMode = settled.current, settled.last, settled.mode
	out.AsOf = time.Now()
	return out, nil
}

// validateAddMarketUnderlying requires an exact stock with its trading
// currency, on SMART when it trades in dollars, and a right of C, P or none.
func validateAddMarketUnderlying(p rpc.AddMarketParams) error {
	u := p.Underlying
	currencyValid := len(u.Currency) == 3 && strings.IndexFunc(u.Currency, func(r rune) bool { return r < 'A' || r > 'Z' }) < 0
	if u.Symbol == "" || len(u.Symbol) > 32 || u.SecType != "STK" || !currencyValid || u.Exchange == "" || (u.Exchange != "SMART" && u.Currency == "USD") || u.ConID < 0 || u.Expiry != "" || u.Strike != 0 || u.Right != "" {
		return errBadRequest("Add requires an exact stock underlying and trading currency, on SMART for a US dollar stock")
	}
	if p.Right != "" && p.Right != "C" && p.Right != "P" {
		return errBadRequest("Choose right C or P")
	}
	return nil
}

// validateAddMarketPicks checks what the request asks of the option picker:
// dollar options only, one kind of read at a time, and contracts that are
// exact picks of the side's own horizons.
func validateAddMarketPicks(p rpc.AddMarketParams, side addSide) error {
	u := p.Underlying
	if u.Currency != "USD" && (p.Discover || p.Selected != nil || len(p.Refresh) > 0) {
		return errBadRequest("The " + side.noun() + " picker supports standard USD " + side.noun() + "s")
	}
	if l := p.Ladder; l != nil {
		at, err := time.Parse("20060102", l.Expiry)
		if p.Discover || p.Selected != nil || len(p.Refresh) > 0 || err != nil || at.Before(time.Now().Add(7*24*time.Hour)) || !positiveFinite(l.Around) {
			return errBadRequest("Ask for one expiry's strikes alone, with an expiry at least a week out and a strike to centre on")
		}
	}
	if len(p.Refresh) > len(side.horizons) || p.Discover && len(p.Refresh) > 0 {
		return errBadRequest(fmt.Sprintf("Choose discovery or at most %d exact %s refreshes", len(side.horizons), side.noun()))
	}
	seen := map[int]bool{}
	for _, item := range p.Refresh {
		if !slices.Contains(side.horizonDays(), item.Horizon) || seen[item.Horizon] || !validAddCallSelection(side, item.Contract, u.Symbol) {
			return errBadRequest("Invalid " + side.noun() + " horizon or identity")
		}
		seen[item.Horizon] = true
	}
	return nil
}

// addMarketUnderlying resolves the stock at the broker, and refuses one that
// is not the stock asked for.
func (s *Server) addMarketUnderlying(ctx context.Context, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, u rpc.ContractParams) (ibkr.ResolvedOrderContract, error) {
	exact, err := s.addResolveContract(ctx, c, binding, ibkr.Contract{ConID: u.ConID, Symbol: u.Symbol, SecType: "STK", Currency: u.Currency, Exchange: u.Exchange}, 8*time.Second)
	if err != nil {
		return ibkr.ResolvedOrderContract{}, err
	}
	if exact.Contract.Symbol != u.Symbol || exact.Contract.SecType != "STK" || exact.Contract.Currency != u.Currency || u.ConID > 0 && exact.Contract.ConID != u.ConID {
		return ibkr.ResolvedOrderContract{}, errBadRequest("underlying identity changed")
	}
	return exact, nil
}

// addMarketTiming says where a read's time went, for the one log line a slow
// discovery writes.
type addMarketTiming struct {
	started time.Time
	mark    time.Time
	phase   map[string]time.Duration
}

func newAddMarketTiming() *addMarketTiming {
	return &addMarketTiming{started: time.Now(), mark: time.Now(), phase: map[string]time.Duration{}}
}

func (t *addMarketTiming) lap(name string) { t.phase[name], t.mark = time.Since(t.mark), time.Now() }

// warnAddMarketSlow logs a discovery past its budget. The default log keeps
// warnings only, and this is one: rows in 3 s while the options session is
// open, 1.5 s on planning prices while it is closed.
func (s *Server) warnAddMarketSlow(symbol, mode string, t *addMarketTiming, spent []string) {
	budget := 3 * time.Second
	if mode != "live" {
		budget = 1500 * time.Millisecond
	}
	if time.Since(t.started) > budget {
		s.warnf("add.slow symbol=%s underlying_ms=%d rules_ms=%d listing_ms=%d spot_ms=%d horizons_ms=%d %s total_ms=%d", symbol, t.phase["underlying"].Milliseconds(), t.phase["rules"].Milliseconds(), t.phase["listing"].Milliseconds(), t.phase["spot"].Milliseconds(), t.phase["horizons"].Milliseconds(), strings.Join(spent, " "), time.Since(t.started).Milliseconds())
	}
}

// addMarketRead is what every option row of one request is read from: the
// bound broker session, the exact underlying, its listed strikes and the
// options session the rows are priced in.
type addMarketRead struct {
	side    addSide
	c       *ibkr.Connector
	binding ibkr.ConnectorSessionBinding
	under   ibkr.Contract
	listing map[string][]ibkr.ExpiryClassedStrikes
	class   *addClassSession
	mode    string
}

// addSelectedRow reads the one contract the request selected, and refuses it
// when the broker resolves another.
func (s *Server) addSelectedRow(ctx context.Context, m addMarketRead, requested rpc.ContractParams) (*rpc.AddCallCandidate, error) {
	if !validAddCallSelection(m.side, requested, m.under.Symbol) {
		return nil, errBadRequest("choose an exact standard " + m.side.noun())
	}
	row := s.addCallMarket(ctx, m.side, m.c, m.binding, m.under, requested.Expiry, requested.Strike, m.class)
	if row.Contract != nil && !sameAddCall(*row.Contract, requested) {
		return nil, errBadRequest("selected " + m.side.noun() + " identity changed")
	}
	return &row, nil
}

// addRefreshRows reads the exact contracts a caller already shows, in its
// order. A contract the broker no longer resolves to the same option answers
// as unavailable.
func (s *Server) addRefreshRows(ctx context.Context, m addMarketRead, refresh []rpc.AddCallSelection) []rpc.AddCallCandidate {
	rows := make([]rpc.AddCallCandidate, len(refresh))
	addParallel(len(refresh), addHorizonSlots, func(i int) {
		item := refresh[i]
		row := s.addCallMarket(ctx, m.side, m.c, m.binding, m.under, item.Contract.Expiry, item.Contract.Strike, m.class)
		if row.Contract != nil && !sameAddCall(*row.Contract, item.Contract) {
			row = rpc.AddCallCandidate{Unavailable: m.side.Noun() + " identity changed"}
		}
		row.Horizon = item.Horizon
		_, row.DTE = addHorizonExpiry([]rpc.SetupOptionExpiry{{Date: item.Contract.Expiry}}, item.Horizon, 8, 400, time.Now())
		row.DeltaBand = m.side.bandFor(&item.Contract).rpc()
		rows[i] = row
	})
	return rows
}

// addDiscoveryRows finds one contract per horizon of the side, nearest its
// target delta, reading the horizons in parallel. spent is each horizon's own
// account of its time.
func (s *Server) addDiscoveryRows(ctx context.Context, m addMarketRead, expiries []rpc.SetupOptionExpiry, underlying *rpc.Quote) (rows []rpc.AddCallCandidate, spent []string) {
	spot, _ := quoterow.CurrentPrice(underlying)
	// The stock's implied volatility aims capped horizons straight at their
	// target delta; the live option delta still decides.
	stockIV := 0.0
	if q := underlying; q != nil && q.IV != nil && positiveFinite(*q.IV) {
		stockIV = *q.IV
	}
	rows = make([]rpc.AddCallCandidate, len(m.side.horizons))
	spent = make([]string, len(m.side.horizons))
	addParallel(len(m.side.horizons), addHorizonSlots, func(i int) {
		rows[i], spent[i] = s.addHorizonRow(ctx, m, m.side.horizons[i], expiries, spot, stockIV)
	})
	return rows, spent
}

// addHorizonRow finds one horizon's contract. A horizon without an eligible
// expiry, or whose inventory could not be read, answers with why.
func (s *Server) addHorizonRow(ctx context.Context, m addMarketRead, h policyfiles.AddHorizon, expiries []rpc.SetupOptionExpiry, spot *float64, stockIV float64) (row rpc.AddCallCandidate, timing string) {
	target := h.Days
	date, dte := addHorizonExpiry(expiries, target, h.DTE[0], h.DTE[1], time.Now())
	row = rpc.AddCallCandidate{Horizon: target, DTE: dte, Unavailable: "No eligible " + m.side.noun()}
	if m.mode == "unavailable" {
		row.Unavailable = "Options calendar unavailable"
	}
	if date != "" && spot != nil && *spot > 0 {
		started := time.Now()
		near := func(ref float64) ([]ibkr.ResolvedOrderContract, error) {
			if calls := s.addNearestExpiryCalls(ctx, m.side, m.c, m.binding, m.under, m.listing, date, ref); len(calls) >= 3 {
				return calls, nil
			}
			// Too few listed strikes resolved for this expiry: take the
			// broker's complete inventory, slower but exhaustive.
			return m.c.FetchSetupExpiryOptions(ctx, m.binding, m.under, date, m.side.right, 30*time.Second)
		}
		quote := func(round context.Context, call ibkr.ResolvedOrderContract) rpc.AddCallCandidate {
			return s.addResolvedCallForSession(round, m.side, m.c, m.binding, m.under, call, m.class.of(call))
		}
		var spent string
		var err error
		row, spent, err = selectAddCallAimed(ctx, m.side, *spot, stockIV, dte, quote, near)
		timing = fmt.Sprintf("%d:%s", target, spent)
		// A failed inventory still answers for its horizon.
		row.Horizon, row.DTE = target, dte
		if err != nil {
			s.warnAddInventoryFailure(m.under.Symbol, date, target, time.Since(started), err)
			row.Unavailable = m.side.Noun() + " contracts unavailable"
		}
	}
	if dte > 0 {
		row.DeltaBand = m.side.bandForDTE(dte).rpc()
	}
	return row, timing
}

// addPutCoverRead reads how much cover the account still lacks. Discovery
// can take several broker round trips, so it is read after them: earlier
// capacity is not returned as current.
func (s *Server) addPutCoverRead(ctx context.Context, out *rpc.AddMarketResult) {
	if s.rulebookPolicy().IsHedgeSymbol(out.Underlying.Symbol) {
		spot, _ := quoterow.CurrentPrice(out.Quote)
		n := s.readAddIndexProtection(ctx, rpc.ContractParams{Symbol: out.Underlying.Symbol, SecType: "OPT", Currency: out.Underlying.Currency, Right: "P", Multiplier: 100})
		rows := make([]*rpc.AddCallCandidate, 0, len(out.Puts)+1)
		for i := range out.Puts {
			rows = append(rows, &out.Puts[i])
		}
		if out.Selected != nil {
			rows = append(rows, out.Selected)
		}
		out.PutCover = addIndexPutCover(n, rows, spot, out.OptionCap)
	} else {
		out.PutCover = s.readAddPutCover(ctx, out.Underlying.ContractParams)
	}
}

func (s *Server) warnAddInventoryFailure(symbol, expiry string, horizon int, elapsed time.Duration, err error) {
	s.warnf("add.inventory symbol=%s expiry=%s horizon=%d elapsed_ms=%d reason=%s", symbol, expiry, horizon, elapsed.Milliseconds(), addInventoryFailureReason(err))
}

// Inventory failures contain both typed errors and fixed local error strings.
// Only this closed vocabulary reaches the normal log, never arbitrary error or
// broker text. Keep unknown or changed formats unclassified rather than echoing.
func addInventoryFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, ibkr.ErrContractDetailsTimeout):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ibkr.ErrContractNoDefinition):
		return "no_definition"
	case errors.Is(err, ibkr.ErrIBKRUnavailable):
		return "session_unavailable"
	}
	if rejected, ok := errors.AsType[*ibkr.ContractDetailsRejection](err); ok && rejected.Code > 0 {
		return "broker_" + strconv.Itoa(rejected.Code)
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		switch cause.Error() {
		case "expiry call inventory contains a mismatched contract":
			return "identity_mismatch"
		case "expiry call inventory contains conflicting identities":
			return "identity_conflict"
		case "expiry call inventory exceeds 2048 responses":
			return "response_limit"
		case "broker session changed during expiry call discovery":
			return "session_changed"
		case "exact US stock session and expiry required":
			return "invalid_session_or_identity"
		case "rate limiter stopped":
			return "limiter_stopped"
		}
		// Ordinary contract-details rejections currently expose only this fixed
		// numeric format; the text-bearing typed rejection is bond-specific.
		if codeText, ok := strings.CutPrefix(cause.Error(), "contract details request failed (IBKR "); ok {
			if codeText, ok = strings.CutSuffix(codeText, ")"); ok {
				if code, err := strconv.Atoi(codeText); err == nil && code > 0 && strconv.Itoa(code) == codeText {
					return "broker_" + codeText
				}
			}
		}
	}
	return "read_failed"
}

// addQuote reads one candidate's quote within ctx, which a round ends early
// (selectAddCallNear).
type addQuote func(context.Context, ibkr.ResolvedOrderContract) rpc.AddCallCandidate

// addUsableCall reports whether a candidate could stand as its row: a live
// in-range call, or a priced planning call. An answer outside the delta band
// does not end its round's wait for the others.
func addUsableCall(side addSide, row rpc.AddCallCandidate) bool {
	return eligibleAddCall(side, row, time.Now()) || selectableAddPlanningCall(row) && row.Planning.Price != nil
}

// addRoundGrace is how long a round's other quotes may run on once one of
// them has answered as a usable call (addUsableCall). Without it a strike the broker never quotes held its
// whole round, and so its horizon and the whole discovery, for the full
// quote budget, as one of four strikes once did before the open. A quote
// that answers inside the grace still competes; one that does not is a
// missing quote. Until the first answer the full budget stands, since a
// frozen quote after a daemon restart has taken longer than 1.5 s.
const addRoundGrace = time.Second

// selectAddCallNear quotes the three actual contracts nearest ref at once and
// keeps the best of them (pickAddCall). Once one has answered as a usable
// call, the others get addRoundGrace. It also returns an implied volatility it
// observed, to aim a further round.
func selectAddCallNear(ctx context.Context, side addSide, calls []ibkr.ResolvedOrderContract, ref float64, quote addQuote) (rpc.AddCallCandidate, float64) {
	calls = slices.Clone(calls)
	slices.SortFunc(calls, func(a, b ibkr.ResolvedOrderContract) int {
		return compareDistance(a.Contract.Strike, b.Contract.Strike, ref)
	})
	candidates := make([]rpc.AddCallCandidate, min(3, len(calls)))
	round, end := context.WithCancel(ctx)
	defer end()
	var answered sync.Once
	var graceEnded atomic.Bool
	cut := make([]bool, len(candidates))
	var wg sync.WaitGroup
	for i := range candidates {
		wg.Go(func() {
			candidates[i] = quote(round, calls[i])
			if addUsableCall(side, candidates[i]) {
				answered.Do(func() { time.AfterFunc(addRoundGrace, func() { graceEnded.Store(true); end() }) })
			} else if graceEnded.Load() && ctx.Err() == nil {
				cut[i] = true
			}
		})
	}
	wg.Wait()
	iv := 0.0
	for _, c := range candidates {
		if q := c.Quote; iv == 0 && q != nil && q.IV != nil && positiveFinite(*q.IV) {
			iv = *q.IV
		}
	}
	row := pickAddCall(side, candidates...)
	if row.Contract != nil {
		// Say on the row which strikes it was chosen without: a late quote
		// is never silently passed over.
		for i, c := range calls[:len(candidates)] {
			if cut[i] {
				row.UnansweredStrikes = append(row.UnansweredStrikes, c.Contract.Strike)
			}
		}
	}
	return row, iv
}

// pickAddCall keeps, in order: a live in-range option nearest its band's
// target, a closed-market option whose last delta was in range, then a
// closed-market option without a delta. Earlier candidates win ties.
func pickAddCall(side addSide, candidates ...rpc.AddCallCandidate) rpc.AddCallCandidate {
	var best, unqualified *rpc.AddCallCandidate
	closer := func(a, b *rpc.AddCallCandidate) bool {
		target := side.bandFor(a.Contract).Target
		return b == nil || math.Abs(side.size(*a.Quote.Delta)-target) < math.Abs(side.size(*b.Quote.Delta)-target)
	}
	for i := range candidates {
		c := &candidates[i]
		switch {
		case eligibleAddCall(side, *c, time.Now()):
			if best == nil || best.Planning != nil || closer(c, best) {
				best = c
			}
		case selectableAddPlanningCall(*c) && c.Planning.DeltaStatus == "in_range":
			if best == nil || best.Planning != nil && closer(c, best) {
				best = c
			}
		case selectableAddPlanningCall(*c) && unqualified == nil:
			unqualified = c
		}
	}
	if best == nil {
		best = unqualified
	}
	if best == nil {
		return rpc.AddCallCandidate{Unavailable: "No eligible " + side.noun()}
	}
	return *best
}

// selectAddCallAimed searches one expiry in at most two rounds. The first
// starts at spot, or for a capped range at the strike the stock's implied
// volatility puts at the target delta. Without a live in-range call, a
// second round aims with the volatility the options themselves showed, or
// repeats the first when no quote returned one (a missed quote window). The
// better call of the two rounds is kept, so a miss in one cannot empty the
// row. It also says what each round took, in milliseconds.
func selectAddCallAimed(ctx context.Context, side addSide, spot, stockIV float64, dte int, quote addQuote, near func(float64) ([]ibkr.ResolvedOrderContract, error)) (rpc.AddCallCandidate, string, error) {
	band := side.bandForDTE(dte)
	// The aim formula solves for a call's delta; a put of delta -d sits
	// where the call's delta is 1-d.
	aim := band.Target
	if side.right == "P" {
		aim = 1 - band.Target
	}
	notes := []string{}
	round := func(ref float64) (rpc.AddCallCandidate, float64, error) {
		started := time.Now()
		calls, err := near(ref)
		looked := time.Since(started)
		if err != nil {
			return rpc.AddCallCandidate{}, 0, err
		}
		started = time.Now()
		row, iv := selectAddCallNear(ctx, side, calls, ref, quote)
		notes = append(notes, fmt.Sprintf("resolve=%d,quote=%d", looked.Milliseconds(), time.Since(started).Milliseconds()))
		return row, iv, nil
	}
	ref := spot
	if band.Target < .5 && stockIV > 0 {
		ref = addAimStrike(spot, stockIV, dte, aim)
	}
	first, iv, err := round(ref)
	// A closed market has no live call; its planning row stands as found.
	if err != nil || eligibleAddCall(side, first, time.Now()) || selectableAddPlanningCall(first) {
		return first, strings.Join(notes, "+"), err
	}
	if iv > 0 {
		ref = addAimStrike(spot, iv, dte, aim)
	}
	second, _, err := round(ref)
	if err != nil {
		return first, strings.Join(notes, "+"), nil
	}
	return pickAddCall(side, first, second), strings.Join(notes, "+"), nil
}

// addDeltaBand is one horizon's delta range and the delta selection aims
// at, as the opportunity policy's [add] table sets them (addSide); a put's
// is written without its sign.
type addDeltaBand struct{ Min, Max, Target float64 }

func (b addDeltaBand) holds(delta float64) bool { return delta >= b.Min && delta <= b.Max }

func (b addDeltaBand) rpc() *rpc.AddDeltaBand {
	return &rpc.AddDeltaBand{Min: b.Min, Max: b.Max, Target: b.Target}
}

// addAimStrike estimates the strike whose call delta is the target, from
// Black-Scholes with zero rates: delta = N(d1).
func addAimStrike(spot, iv float64, dte int, delta float64) float64 {
	t := float64(max(dte, 1)) / 365
	d1 := math.Sqrt2 * math.Erfinv(2*delta-1)
	return spot * math.Exp(-d1*iv*math.Sqrt(t)+iv*iv*t/2)
}

func compareDistance(a, b, spot float64) int {
	da, db := math.Abs(a-spot), math.Abs(b-spot)
	if da < db || da == db && a < b {
		return -1
	}
	if da > db || a > b {
		return 1
	}
	return 0
}
func addHorizonExpiry(expiries []rpc.SetupOptionExpiry, target, minDTE, maxDTE int, now time.Time) (string, int) {
	loc := marketcal.NewYork()
	day := now.In(loc).Format("20060102")
	today, _ := time.Parse("20060102", day)
	best, dte, distance := "", 0, 10000
	for _, e := range expiries {
		date, err := time.Parse("20060102", e.Date)
		if err != nil {
			continue
		}
		n := int(date.Sub(today).Hours() / 24)
		delta := int(math.Abs(float64(n - target)))
		if n >= minDTE && n <= maxDTE && (delta < distance || delta == distance && e.Date < best) {
			best, dte, distance = e.Date, n, delta
		}
	}
	return best, dte
}
func addPriceRules(ctx context.Context, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, exact ibkr.ResolvedOrderContract) []rpc.SetupOptionPriceIncrement {
	rules, err := c.OrderPriceIncrements(ctx, binding, exact)
	if err != nil {
		return nil
	}
	out := make([]rpc.SetupOptionPriceIncrement, 0, len(rules))
	for _, r := range rules {
		out = append(out, rpc.SetupOptionPriceIncrement{LowEdge: r.LowEdge, Increment: r.Increment})
	}
	return out
}
func (s *Server) addCallMarket(ctx context.Context, side addSide, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, expiry string, strike float64, class *addClassSession) rpc.AddCallCandidate {
	row := rpc.AddCallCandidate{Unavailable: "Exact " + side.noun() + " evidence unavailable"}
	if class.calendar.mode == "unavailable" {
		return rpc.AddCallCandidate{Unavailable: "Options calendar unavailable"}
	}
	parsed, err := time.Parse("20060102", expiry)
	if err != nil || parsed.Before(time.Now().Add(7*24*time.Hour)) || !positiveFinite(strike) {
		return row
	}
	requested := ibkr.Contract{Symbol: under.Symbol, SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: expiry, Strike: strike, Right: side.right, Multiplier: 100, TradingClass: under.Symbol}
	exact, err := s.addResolveContract(ctx, c, binding, requested, 5*time.Second)
	if err != nil || ibkr.ValidateSetupOptionResolution(exact, under, expiry, strike, side.right) != nil {
		return row
	}
	// The owner's pick stands outside the delta range too, open or closed:
	// the range steers the suggestion only (opportunity-policy.toml [add]).
	return s.addResolvedCallForSession(ctx, side, c, binding, under, exact, class.of(exact))
}

func (s *Server) addResolvedCallMarket(ctx context.Context, side addSide, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, exact ibkr.ResolvedOrderContract) rpc.AddCallCandidate {
	row := rpc.AddCallCandidate{Unavailable: "Exact " + side.noun() + " evidence unavailable"}
	call := exact.Contract
	parsed, err := time.Parse("20060102", call.Expiry)
	if err != nil || parsed.Before(time.Now().Add(7*24*time.Hour)) || !positiveFinite(call.Strike) || !c.SessionCurrent(binding) || ibkr.ValidateSetupOptionResolution(exact, under, call.Expiry, call.Strike, side.right) != nil {
		return row
	}
	contract := setupOptionContract(exact.Contract)
	contract.MinTick = exact.MinTick
	row.Contract = &contract
	row.PriceIncrements = addPriceRules(ctx, c, binding, exact)
	row.Quote = s.setupCallQuote(ctx, c, binding, contract)
	if liveAddCallEvidence(side, row, time.Now()) {
		row.Unavailable = ""
	}
	return row
}

// eligibleAddCall is a call Add may suggest: live evidence and a delta
// inside its expiry's range. Discovery ranks with it.
func eligibleAddCall(side addSide, row rpc.AddCallCandidate, now time.Time) bool {
	return liveAddCallEvidence(side, row, now) && side.holds(row.Contract, *row.Quote.Delta)
}

// liveAddCallEvidence is a call whose quote and model are live, fresh and
// exact, with its price grid and a delta of the right's sign (a put's at or
// below zero, a call's at or above): what any pick needs, the owner's own
// outside the delta range included. It is never loosened for a pick.
func liveAddCallEvidence(side addSide, row rpc.AddCallCandidate, now time.Time) bool {
	q := row.Quote
	return row.Planning == nil && row.Contract != nil && len(row.PriceIncrements) > 0 && q != nil && q.Status == rpc.SetupQuoteQuoted && q.DataType == rpc.MarketDataLive && q.ModelDataType == rpc.MarketDataLive && q.Delta != nil && (side.right == "P" && *q.Delta <= 0 || side.right != "P" && *q.Delta >= 0) && q.IV != nil && *q.IV > 0 && !q.AsOf.IsZero() && !q.ModelAsOf.IsZero() && !q.AsOf.After(now.Add(time.Second)) && !q.ModelAsOf.After(now.Add(time.Second)) && now.Sub(q.AsOf) <= 15*time.Second && now.Sub(q.ModelAsOf) <= 15*time.Second
}

type addOptionsCalendarState struct {
	current rpc.MarketSession
	last    *rpc.MarketSession
	mode    string
}

func addOptionsCalendar(now time.Time) addOptionsCalendarState {
	completed, current, completedKnown := marketcal.LastCompletedSession(now, marketcal.MarketUSOptions)
	out := addOptionsCalendarState{current: quoterow.SessionRow(current), mode: "unavailable"}
	if current.Market != marketcal.MarketUSOptions || current.State == marketcal.StateUnknown {
		return out
	}
	out.mode = "planning"
	if current.IsOpen {
		out.mode = "live"
	}
	if completedKnown {
		last := quoterow.SessionRow(completed)
		out.last = &last
	}
	return out
}

// addClassSession settles one Add read's options session from the first
// resolved call, so every row and the reported session share one class close.
type addClassSession struct {
	calendar addOptionsCalendarState
	now      time.Time
	once     sync.Once
	settled  *addOptionsCalendarState
}

func (a *addClassSession) of(call ibkr.ResolvedOrderContract) addOptionsCalendarState {
	a.once.Do(func() {
		windows, ok := call.SessionWindows()
		settled := addClassOptionsCalendar(a.calendar, windows, ok, a.now)
		a.settled = &settled
	})
	return *a.settled
}

// result is read after every row has finished; a read without a resolved
// call reports the calendar.
func (a *addClassSession) result() addOptionsCalendarState {
	if a.settled == nil {
		return a.calendar
	}
	return *a.settled
}

// addClassOptionsCalendar narrows the calendar's open options session to one
// option class's close. The calendar closes at the late 16:15 New York close
// of SPY-style classes, while single-stock options close with the stock
// market. The class's broker hours decide, never later than the calendar;
// without a broker window for the session, the stock market's close does.
func addClassOptionsCalendar(calendar addOptionsCalendarState, windows []ibkr.TradingWindow, hoursOK bool, now time.Time) addOptionsCalendarState {
	if calendar.mode != "live" {
		return calendar
	}
	session := calendar.current
	closeAt, found := time.Time{}, false
	for _, w := range windows {
		if hoursOK && w.Open.Before(session.Close) && w.Close.After(session.Open) && (!found || w.Close.After(closeAt)) {
			closeAt, found = w.Close, true
		}
	}
	if !found {
		closeAt = session.Close.Add(-15 * time.Minute)
		if stock, err := marketcal.NewWithClock(func() time.Time { return now }).SessionAt(marketcal.MarketUSEquity, now); err == nil && stock.Date == session.Date && !stock.Close.IsZero() && !stock.Close.After(session.Close) {
			closeAt = stock.Close
		}
	}
	if closeAt.After(session.Close) {
		return calendar
	}
	if now.Before(closeAt) {
		calendar.current = addSessionClosingAt(session, closeAt)
		return calendar
	}
	// Read the calendar as it stands after the latest class close: the session
	// is complete and reopens at the next one; only its close is the class's.
	closed := addOptionsCalendar(session.Close)
	if closed.mode != "planning" || closed.current.Date != session.Date || closed.last == nil || closed.last.Date != session.Date {
		return addOptionsCalendarState{current: calendar.current, mode: "unavailable"}
	}
	closed.current = addSessionClosingAt(closed.current, closeAt)
	last := addSessionClosingAt(*closed.last, closeAt)
	closed.last = &last
	return closed
}

func addSessionClosingAt(session rpc.MarketSession, closeAt time.Time) rpc.MarketSession {
	session.Close = closeAt
	windows := make([]rpc.MarketWindow, 0, len(session.Windows))
	for _, w := range session.Windows {
		if w.Open.Before(closeAt) {
			if w.Close.After(closeAt) {
				w.Close = closeAt
			}
			windows = append(windows, w)
		}
	}
	session.Windows = windows
	return session
}

// A missing delta retains a provisional near-ATM planning row. A known delta
// outside the owner's range is never a suggested contract, even while closed.
func selectableAddPlanningCall(row rpc.AddCallCandidate) bool {
	return row.Contract != nil && row.Planning != nil && (row.Planning.DeltaStatus == "in_range" || row.Planning.DeltaStatus == "unavailable")
}

func addPlanningObservation(side addSide, q *rpc.SetupOptionQuote, call *rpc.ContractParams) *rpc.AddCallPlanning {
	p := &rpc.AddCallPlanning{DeltaStatus: "unavailable"}
	if q == nil {
		return p
	}
	if q.Delta != nil {
		p.DeltaStatus = "out_of_range"
		if side.holds(call, *q.Delta) {
			p.DeltaStatus = "in_range"
		}
	}
	if q.Status == rpc.SetupQuoteQuoted && q.Bid != nil && q.Ask != nil && positiveFinite(*q.Bid) && positiveFinite(*q.Ask) && *q.Bid <= *q.Ask {
		p.Price, p.PriceSource, p.ObservedAt = new((*q.Bid+*q.Ask)/2), "broker_midpoint", q.AsOf
	}
	return p
}

func (s *Server) addResolvedCallForSession(ctx context.Context, side addSide, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, exact ibkr.ResolvedOrderContract, session addOptionsCalendarState) rpc.AddCallCandidate {
	if session.mode == "live" {
		return s.addResolvedCallMarket(ctx, side, c, binding, under, exact)
	}
	call := exact.Contract
	date, err := time.Parse("20060102", call.Expiry)
	if session.mode != "planning" || err != nil || date.Before(time.Now().Add(7*24*time.Hour)) || !c.SessionCurrent(binding) || ibkr.ValidateSetupOptionResolution(exact, under, call.Expiry, call.Strike, side.right) != nil {
		return rpc.AddCallCandidate{Unavailable: "Exact " + side.noun() + " evidence unavailable"}
	}
	contract := setupOptionContract(call)
	contract.MinTick = exact.MinTick
	row := rpc.AddCallCandidate{Contract: &contract, PriceIncrements: addPriceRules(ctx, c, binding, exact)}
	row.Quote = s.addPlanningCallQuote(ctx, c, binding, contract)
	row.Planning = addPlanningObservation(side, row.Quote, row.Contract)
	if row.Planning.Price == nil {
		row.Unavailable = "Planning price unavailable"
	}
	return row
}

// The broker's frozen closing quote is the only closed-session price: it
// has returned no option daily bars, and after a daemon restart its
// frozen quote took longer than 1.5 s, so this read gets the setup budget.
// It does not wait for displayed sizes: a frozen quote carries none (both
// sides and the model, no sizes), and waiting for them spent
// the whole budget on every closed-session quote.
func (s *Server) addPlanningCallQuote(ctx context.Context, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, call rpc.ContractParams) *rpc.SetupOptionQuote {
	authority := s.setupQuoteAuthority(c, binding)
	if authority == nil {
		return &rpc.SetupOptionQuote{Status: rpc.SetupQuoteMissing}
	}
	snap, evidence, err := s.exactSessionContractQuoteModel(ctx, authority, call, setupQuoteBudget, true, false, true)
	if err != nil {
		return &rpc.SetupOptionQuote{Status: rpc.SetupQuoteMissing}
	}
	// The read stamps the snapshot with the server clock; judge it on that clock.
	quote, _ := setupOptionQuote(snap, s.orderNow())
	if quote.Status == rpc.SetupQuoteQuoted {
		quote.BidSize, quote.AskSize = evidence.Bid, evidence.Ask
		if m := evidence.Model; m != nil && m.Contract.ConID == call.ConID && !m.ReceivedAt.Before(m.RequestedAt) && !m.ReceivedAt.After(time.Now()) && time.Since(m.ReceivedAt) <= setupQuoteMaxAge {
			quote.IV, quote.Delta, quote.ModelAsOf, quote.ModelDataType = m.IV, m.Delta, m.ReceivedAt, ibkrpoll.DataTypeName(m.DataType)
		}
	}
	return &quote
}

const (
	// All four horizons run at once: with three quotes each, discovery holds at
	// most twelve option lines, well inside the broker's market-data allowance.
	addHorizonSlots = 4
	// Listed strikes resolved per expiry. SecDef pools strikes across expiries,
	// so some nearest listed strikes do not exist for this one; eight leaves
	// room for those and still yields the three quote candidates.
	addResolveWidth = 8
	// Batches before the complete expiry inventory becomes the fallback.
	addResolveBatches = 4
)

func addParallel(n, slots int, read func(int)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, slots)
	for i := range n {
		wg.Go(func() { sem <- struct{}{}; defer func() { <-sem }(); read(i) })
	}
	wg.Wait()
}

// addNearestExpiryCalls resolves the listed strikes nearest spot as fully
// specified contracts, as TWS does, instead of waiting for the broker to list
// every call in the expiry. Only broker-resolved contracts are returned.
func (s *Server) addNearestExpiryCalls(ctx context.Context, side addSide, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, listing map[string][]ibkr.ExpiryClassedStrikes, expiry string, spot float64) []ibkr.ResolvedOrderContract {
	listed, err := setupListedStrikes(listing, under.Symbol, expiry)
	if err != nil {
		return nil
	}
	return nearestResolvedCalls(listed, spot, 3, func(k float64) (ibkr.ResolvedOrderContract, error) {
		requested := ibkr.Contract{Symbol: under.Symbol, SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: expiry, Strike: k, Right: side.right, Multiplier: 100, TradingClass: under.Symbol}
		exact, err := s.addResolveContract(ctx, c, binding, requested, 5*time.Second)
		if err == nil {
			err = ibkr.ValidateSetupOptionResolution(exact, under, expiry, k, side.right)
		}
		return exact, err
	})
}

// nearestResolvedCalls resolves listed strikes nearest spot in parallel
// batches of addResolveWidth and returns those that exist, nearest first. A
// phantom strike fails its own lookup and never takes a quote slot. SecDef
// mixes every expiry's strike spacing (1, 2.5 and 5 USD for one stock), so a batch
// can hold fewer than three real strikes; the next batch then continues
// outward, up to addResolveBatches.
func nearestResolvedCalls(listed []float64, spot float64, want int, resolve func(float64) (ibkr.ResolvedOrderContract, error)) []ibkr.ResolvedOrderContract {
	strikes := slices.Clone(listed)
	slices.SortFunc(strikes, func(a, b float64) int { return compareDistance(a, b, spot) })
	out := []ibkr.ResolvedOrderContract{}
	for start := 0; start < len(strikes) && start < addResolveWidth*addResolveBatches && len(out) < want; start += addResolveWidth {
		batch := strikes[start:min(start+addResolveWidth, len(strikes))]
		found := make([]*ibkr.ResolvedOrderContract, len(batch))
		var wg sync.WaitGroup
		for i, k := range batch {
			wg.Go(func() {
				if exact, err := resolve(k); err == nil {
					found[i] = &exact
				}
			})
		}
		wg.Wait()
		for _, r := range found {
			if r != nil {
				out = append(out, *r)
			}
		}
	}
	return out
}
func validAddCallSelection(side addSide, c rpc.ContractParams, symbol string) bool {
	return c.Symbol == symbol && c.SecType == "OPT" && c.Right == side.right && c.Multiplier == 100 && c.ConID > 0 && c.Currency == "USD" && c.Exchange == "SMART" && c.TradingClass != "" && positiveFinite(c.Strike)
}
func sameAddCall(a, b rpc.ContractParams) bool {
	return a.ConID == b.ConID && a.Symbol == b.Symbol && a.SecType == b.SecType && a.Expiry == b.Expiry && a.Strike == b.Strike && a.Right == b.Right && a.TradingClass == b.TradingClass && a.Multiplier == b.Multiplier && a.Currency == b.Currency && a.Exchange == b.Exchange
}
