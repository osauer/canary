// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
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
	session := optionchain.SessionAt(now)
	class := optionchain.NewClassSession(session, now)
	// Keep the exact underlying's shared read subscription alive while metadata
	// loads and TWS computes option models. The snapshot below consumes this same
	// cache; a private exact-session quote line would leave it waiting on a second
	// subscription. Option quote/model evidence remains independently session-bound.
	if session.Mode != "unavailable" && (p.Discover || p.Selected != nil || len(p.Refresh) > 0 || p.Ladder != nil) {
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
	out := &rpc.AddMarketResult{Version: 1, Underlying: underlying, OptionsSession: session.Current, OptionsLastSession: session.Last, OptionMode: session.Mode, OptionCap: s.addOptionCap()}
	out.PriceIncrements = addPriceRules(ctx, c, binding, exact)
	timing.lap("rules")
	var expiries []rpc.SetupOptionExpiry
	var listing map[string][]ibkr.ExpiryClassedStrikes
	if (p.Discover || p.Ladder != nil) && session.Mode != "unavailable" {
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
	m := addMarketRead{side: side, c: c, binding: binding, under: exact.Contract, listing: listing, class: class, mode: session.Mode}
	if p.Selected != nil {
		row, err := s.addSelectedRow(ctx, m, *p.Selected)
		if err != nil {
			return nil, err
		}
		out.Selected = row
	}
	if p.Ladder != nil && session.Mode != "unavailable" {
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
		s.warnAddMarketSlow(u.Symbol, session.Mode, timing, spent)
	}
	if side.Right == "P" {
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
	settled := class.Result()
	out.OptionsSession, out.OptionsLastSession, out.OptionMode = settled.Current, settled.Last, settled.Mode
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
func validateAddMarketPicks(p rpc.AddMarketParams, side optionchain.Side) error {
	u := p.Underlying
	if u.Currency != "USD" && (p.Discover || p.Selected != nil || len(p.Refresh) > 0) {
		return errBadRequest("The " + side.Word() + " picker supports standard USD " + side.Word() + "s")
	}
	if l := p.Ladder; l != nil {
		at, err := time.Parse("20060102", l.Expiry)
		if p.Discover || p.Selected != nil || len(p.Refresh) > 0 || err != nil || at.Before(time.Now().Add(7*24*time.Hour)) || !positiveFinite(l.Around) {
			return errBadRequest("Ask for one expiry's strikes alone, with an expiry at least a week out and a strike to centre on")
		}
	}
	if len(p.Refresh) > len(side.Horizons) || p.Discover && len(p.Refresh) > 0 {
		return errBadRequest(fmt.Sprintf("Choose discovery or at most %d exact %s refreshes", len(side.Horizons), side.Word()))
	}
	seen := map[int]bool{}
	for _, item := range p.Refresh {
		if !slices.Contains(side.HorizonDays(), item.Horizon) || seen[item.Horizon] || !validAddCallSelection(side, item.Contract, u.Symbol) {
			return errBadRequest("Invalid " + side.Word() + " horizon or identity")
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
	side    optionchain.Side
	c       *ibkr.Connector
	binding ibkr.ConnectorSessionBinding
	under   ibkr.Contract
	listing map[string][]ibkr.ExpiryClassedStrikes
	class   *optionchain.ClassSession
	mode    string
}

// addSelectedRow reads the one contract the request selected, and refuses it
// when the broker resolves another.
func (s *Server) addSelectedRow(ctx context.Context, m addMarketRead, requested rpc.ContractParams) (*rpc.AddCallCandidate, error) {
	if !validAddCallSelection(m.side, requested, m.under.Symbol) {
		return nil, errBadRequest("choose an exact standard " + m.side.Word())
	}
	row := s.addCallMarket(ctx, m.side, m.c, m.binding, m.under, requested.Expiry, requested.Strike, m.class)
	if row.Contract != nil && !sameAddCall(*row.Contract, requested) {
		return nil, errBadRequest("selected " + m.side.Word() + " identity changed")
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
			row = rpc.AddCallCandidate{Unavailable: m.side.Title() + " identity changed"}
		}
		row.Horizon = item.Horizon
		_, row.DTE = optionchain.HorizonExpiry([]rpc.SetupOptionExpiry{{Date: item.Contract.Expiry}}, item.Horizon, 8, 400, time.Now())
		row.DeltaBand = m.side.BandFor(&item.Contract).RPC()
		rows[i] = row
	})
	return rows
}

// addDiscoveryRows finds one contract per horizon of the side, nearest its
// target delta, reading the horizons in parallel. spent is each horizon's own
// account of its time.
func (s *Server) addDiscoveryRows(ctx context.Context, m addMarketRead, expiries []rpc.SetupOptionExpiry, underlying *rpc.Quote) (rows []rpc.AddCallCandidate, spent []string) {
	spot, _ := quotes.CurrentPrice(underlying)
	// The stock's implied volatility aims capped horizons straight at their
	// target delta; the live option delta still decides.
	stockIV := 0.0
	if q := underlying; q != nil && q.IV != nil && positiveFinite(*q.IV) {
		stockIV = *q.IV
	}
	rows = make([]rpc.AddCallCandidate, len(m.side.Horizons))
	spent = make([]string, len(m.side.Horizons))
	addParallel(len(m.side.Horizons), addHorizonSlots, func(i int) {
		rows[i], spent[i] = s.addHorizonRow(ctx, m, m.side.Horizons[i], expiries, spot, stockIV)
	})
	return rows, spent
}

const addInventoryReadTimeout = 30 * time.Second

// addHorizonRow finds one horizon's contract. A horizon without an eligible
// expiry, or whose inventory could not be read, answers with why.
func (s *Server) addHorizonRow(ctx context.Context, m addMarketRead, h policyfiles.AddHorizon, expiries []rpc.SetupOptionExpiry, spot *float64, stockIV float64) (row rpc.AddCallCandidate, timing string) {
	target := h.Days
	date, dte := optionchain.HorizonExpiry(expiries, target, h.DTE[0], h.DTE[1], time.Now())
	row = rpc.AddCallCandidate{Horizon: target, DTE: dte, Unavailable: "No eligible " + m.side.Word()}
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
			return m.c.FetchSetupExpiryOptions(ctx, m.binding, m.under, date, m.side.Right, addInventoryReadTimeout)
		}
		quote := func(round context.Context, call ibkr.ResolvedOrderContract) rpc.AddCallCandidate {
			return s.addResolvedCallForSession(round, m.side, m.c, m.binding, m.under, call, m.class.Of(call))
		}
		var spent string
		var err error
		row, spent, err = optionchain.Pick(ctx, m.side, *spot, stockIV, dte, quote, near)
		timing = fmt.Sprintf("%d:%s", target, spent)
		// A failed inventory still answers for its horizon.
		row.Horizon, row.DTE = target, dte
		if err != nil {
			s.warnAddInventoryFailure(m.under.Symbol, date, target, time.Since(started), err)
			row.Unavailable = m.side.Title() + " contracts unavailable"
		}
	}
	if dte > 0 {
		row.DeltaBand = m.side.BandForDTE(dte).RPC()
	}
	return row, timing
}

// addPutCoverRead reads how much cover the account still lacks. Discovery
// can take several broker round trips, so it is read after them: earlier
// capacity is not returned as current.
func (s *Server) addPutCoverRead(ctx context.Context, out *rpc.AddMarketResult) {
	if s.rulebookPolicy().IsHedgeSymbol(out.Underlying.Symbol) {
		spot, _ := quotes.CurrentPrice(out.Quote)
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
func (s *Server) addCallMarket(ctx context.Context, side optionchain.Side, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, expiry string, strike float64, class *optionchain.ClassSession) rpc.AddCallCandidate {
	row := rpc.AddCallCandidate{Unavailable: "Exact " + side.Word() + " evidence unavailable"}
	if class.Calendar.Mode == "unavailable" {
		return rpc.AddCallCandidate{Unavailable: "Options calendar unavailable"}
	}
	parsed, err := time.Parse("20060102", expiry)
	if err != nil || parsed.Before(time.Now().Add(7*24*time.Hour)) || !positiveFinite(strike) {
		return row
	}
	requested := ibkr.Contract{Symbol: under.Symbol, SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: expiry, Strike: strike, Right: side.Right, Multiplier: 100, TradingClass: under.Symbol}
	exact, err := s.addResolveContract(ctx, c, binding, requested, 5*time.Second)
	if err != nil || ibkr.ValidateSetupOptionResolution(exact, under, expiry, strike, side.Right) != nil {
		return row
	}
	// The owner's pick stands outside the delta range too, open or closed:
	// the range steers the suggestion only (opportunity-policy.toml [add]).
	return s.addResolvedCallForSession(ctx, side, c, binding, under, exact, class.Of(exact))
}

func (s *Server) addResolvedCallMarket(ctx context.Context, side optionchain.Side, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, exact ibkr.ResolvedOrderContract) rpc.AddCallCandidate {
	row := rpc.AddCallCandidate{Unavailable: "Exact " + side.Word() + " evidence unavailable"}
	call := exact.Contract
	parsed, err := time.Parse("20060102", call.Expiry)
	if err != nil || parsed.Before(time.Now().Add(7*24*time.Hour)) || !positiveFinite(call.Strike) || !c.SessionCurrent(binding) || ibkr.ValidateSetupOptionResolution(exact, under, call.Expiry, call.Strike, side.Right) != nil {
		return row
	}
	contract := setupOptionContract(exact.Contract)
	contract.MinTick = exact.MinTick
	row.Contract = &contract
	row.PriceIncrements = addPriceRules(ctx, c, binding, exact)
	row.Quote = s.setupCallQuote(ctx, c, binding, contract)
	if optionchain.LiveEvidence(side, row, time.Now()) {
		row.Unavailable = ""
	}
	return row
}

func (s *Server) addResolvedCallForSession(ctx context.Context, side optionchain.Side, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, exact ibkr.ResolvedOrderContract, session optionchain.SessionState) rpc.AddCallCandidate {
	if session.Mode == "live" {
		return s.addResolvedCallMarket(ctx, side, c, binding, under, exact)
	}
	call := exact.Contract
	date, err := time.Parse("20060102", call.Expiry)
	if session.Mode != "planning" || err != nil || date.Before(time.Now().Add(7*24*time.Hour)) || !c.SessionCurrent(binding) || ibkr.ValidateSetupOptionResolution(exact, under, call.Expiry, call.Strike, side.Right) != nil {
		return rpc.AddCallCandidate{Unavailable: "Exact " + side.Word() + " evidence unavailable"}
	}
	contract := setupOptionContract(call)
	contract.MinTick = exact.MinTick
	row := rpc.AddCallCandidate{Contract: &contract, PriceIncrements: addPriceRules(ctx, c, binding, exact)}
	row.Quote = s.addPlanningCallQuote(ctx, c, binding, contract)
	row.Planning = optionchain.PlanningOf(side, row.Quote, row.Contract)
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
func (s *Server) addNearestExpiryCalls(ctx context.Context, side optionchain.Side, c *ibkr.Connector, binding ibkr.ConnectorSessionBinding, under ibkr.Contract, listing map[string][]ibkr.ExpiryClassedStrikes, expiry string, spot float64) []ibkr.ResolvedOrderContract {
	listed, err := setupListedStrikes(listing, under.Symbol, expiry)
	if err != nil {
		return nil
	}
	return optionchain.NearestListed(listed, spot, 3, func(k float64) (ibkr.ResolvedOrderContract, error) {
		requested := ibkr.Contract{Symbol: under.Symbol, SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: expiry, Strike: k, Right: side.Right, Multiplier: 100, TradingClass: under.Symbol}
		exact, err := s.addResolveContract(ctx, c, binding, requested, 5*time.Second)
		if err == nil {
			err = ibkr.ValidateSetupOptionResolution(exact, under, expiry, k, side.Right)
		}
		return exact, err
	})
}

func validAddCallSelection(side optionchain.Side, c rpc.ContractParams, symbol string) bool {
	return c.Symbol == symbol && c.SecType == "OPT" && c.Right == side.Right && c.Multiplier == 100 && c.ConID > 0 && c.Currency == "USD" && c.Exchange == "SMART" && c.TradingClass != "" && positiveFinite(c.Strike)
}
func sameAddCall(a, b rpc.ContractParams) bool {
	return a.ConID == b.ConID && a.Symbol == b.Symbol && a.SecType == b.SecType && a.Expiry == b.Expiry && a.Strike == b.Strike && a.Right == b.Right && a.TradingClass == b.TradingClass && a.Multiplier == b.Multiplier && a.Currency == b.Currency && a.Exchange == b.Exchange
}
