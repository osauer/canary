// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"bufio"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the bars settle on the New York close on any host
)

// ServerVersion is the TWS API version the simulator speaks: the first with
// protocol-buffer orders, the version pkg/ibkr requires to place one.
const ServerVersion = 203

// Options configure a [Server].
type Options struct {
	// Listen is the loopback address to listen on; empty is 127.0.0.1:0.
	Listen string
	// Book is the broker's state; nil is [Default].
	Book *Book
	// Now is the broker's clock; nil is the wall clock. Fill times, bar dates
	// and the handshake time read it.
	Now func() time.Time
	// Recorder receives every message a client sends; nil keeps a private one.
	Recorder *Recorder
	// AccountTimeEvery is how often a subscribed session hears
	// updateAccountTime; zero is one minute, as the portfolio stream's
	// five-minute freshness needs.
	AccountTimeEvery time.Duration
	// RejectAttachedOrders answers a placeOrder that carries
	// PlaceOrderRequest.4 (attachedOrders) with error 10354, as a TWS whose
	// attached-order feature is off does (read from the 10.50 bytecode; the
	// condition that turns the feature off is not known, so it is an option).
	RejectAttachedOrders bool
	// ChildOnPartialExpiry says what EndDay does with the children of a DAY
	// parent that filled in part: ChildCancelled (the default) or
	// ChildResized.
	ChildOnPartialExpiry string
	// ChildOnParentCancel says what a cancel of a parent does with its
	// children: nothing (the default: they stay, waiting on a parent that
	// will never fill), or ChildCancelled. Neither has been observed at the
	// broker and IBKR's API pages do not say, so a client should come out
	// right under both.
	ChildOnParentCancel string
	// WhatIfDelay holds each WhatIf answer back this long, as a broker's
	// margin simulation takes time (IBKR answers in about 50 to 150 ms).
	WhatIfDelay time.Duration
	// DefinitionDelay holds each contract-details and option-chain answer
	// back this long, each on its own, as the broker answers lookups in
	// parallel and each takes time (IBKR answered option contract details
	// in about one to three seconds a horizon, seen live).
	DefinitionDelay time.Duration
	// RejectLegOpenClose answers a BAG whose leg carries an open/close
	// instruction (1 open, 2 close) with error 10123, as an account that
	// accepts only Same on combination legs does (assumed).
	RejectLegOpenClose bool
	// MasterClientID is the API client that also hears the executions of
	// orders it did not place, a person's in TWS among them, as the Master
	// API client ID of TWS and IB Gateway makes one hear them; zero is none.
	// Only the execution and its commission are sent (assumed).
	MasterClientID int
	// ClosedMarkets lists the markets whose session starts closed (see
	// SetSession); every other market starts open.
	ClosedMarkets []string
}

// Server is a simulated TWS listening on a loopback TCP port.
type Server struct {
	ln                 net.Listener
	book               *Book
	now                func() time.Time
	rec                *Recorder
	every              time.Duration
	rejectAttached     bool
	childOnExpiry      string
	childOnCancel      string
	whatIfDelay        time.Duration
	definitionDelay    time.Duration
	rejectLegOpenClose bool
	masterClientID     int
	done               chan struct{}
	closeOne           sync.Once
	feeds              quoteFeeds

	mu       sync.Mutex
	sessions []*session
	faults   []Fault
	closed   map[string]bool
	nextID   int // order ids handed out by nextValidId
	// outsideID numbers the orders AddOutsideOrder lists.
	outsideID int
	// beforeWhatIf runs once before the next WhatIf answer is sent.
	beforeWhatIf func()
	accepted     int
	// fillDelay is how long a marketable order works before it fills
	// (DelayFills); nil fills it at once.
	fillDelay func() time.Duration
	// portfolioUnloaded and portfolioSocketBound model a TWS that has just
	// logged in (see SetPortfolioLoaded).
	portfolioUnloaded bool
	// rowsHeld keeps the portfolio rows of a live subscription as they were
	// (HoldPortfolioRows).
	rowsHeld             bool
	portfolioSocketBound bool
	// silent are the contracts whose details are never answered
	// (SilenceDefinition).
	silent map[int]bool
	// startupHold delays the startup burst (see HoldStartup).
	startupHold time.Duration
	// linkDown is set between BreakLink and RestoreLink; waiting holds what
	// the broker acts on at the restore.
	linkDown bool
	waiting  []func()
}

// Listen starts a simulator on a loopback address. It refuses any other
// address and IBKR's API ports, where a real client would take it for a TWS.
func Listen(opts Options) (*Server, error) {
	addr := opts.Listen
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	if err := CheckLoopbackListen(addr); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, book: opts.Book, now: opts.Now, rec: opts.Recorder, every: opts.AccountTimeEvery, rejectAttached: opts.RejectAttachedOrders, childOnExpiry: opts.ChildOnPartialExpiry, childOnCancel: opts.ChildOnParentCancel, whatIfDelay: opts.WhatIfDelay, definitionDelay: opts.DefinitionDelay, rejectLegOpenClose: opts.RejectLegOpenClose, masterClientID: opts.MasterClientID, closed: map[string]bool{}, done: make(chan struct{}), nextID: 1}
	if s.book == nil {
		s.book = Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.rec == nil {
		s.rec = &Recorder{}
	}
	if s.book.now == nil {
		s.book.now = s.now
	}
	s.book.mu.Lock()
	s.book.onPrice = s.workStops
	s.book.mu.Unlock()
	for _, m := range opts.ClosedMarkets {
		s.closed[m] = true
	}
	if s.every <= 0 {
		s.every = time.Minute
	}
	go s.acceptLoop()
	go s.accountClock()
	return s, nil
}

// TestingT is the minimal test-runner surface [Start] needs, avoiding a
// production import of package testing.
type TestingT interface {
	Helper()
	Fatal(args ...any)
	Cleanup(func())
}

// Start is [Listen] for a test: it fails the test on error and closes the
// simulator at cleanup.
func Start(tb TestingT, opts Options) *Server {
	tb.Helper()
	s, err := Listen(opts)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(s.Close)
	return s
}

var liveAPIPorts = []int{4001, 4002, 7496, 7497}

// LiveAPIPorts returns a copy of the ports TWS and IB Gateway listen on for
// live and paper API clients. The simulator never listens there, and a harness
// pointed at one refuses to start.
func LiveAPIPorts() []int {
	return append([]int(nil), liveAPIPorts...)
}

// CheckLoopbackListen refuses an address that is not loopback or that names
// one of [LiveAPIPorts].
func CheckLoopbackListen(addr string) error {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("twssim: listen %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("twssim: listen %q: the simulator serves loopback only", addr)
	}
	if port, err := strconv.Atoi(portText); err == nil && slices.Contains(liveAPIPorts, port) {
		return fmt.Errorf("twssim: listen %q: %d is an IBKR API port", addr, port)
	}
	return nil
}

// Addr is the host:port the simulator listens on.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Port is the TCP port the simulator listens on.
func (s *Server) Port() int { return s.ln.Addr().(*net.TCPAddr).Port }

// Book is the simulator's state.
func (s *Server) Book() *Book { return s.book }

// Recorder holds every message the clients sent.
func (s *Server) Recorder() *Recorder { return s.rec }

// Close stops listening and ends every session.
func (s *Server) Close() {
	s.closeOne.Do(func() {
		close(s.done)
		_ = s.ln.Close()
		s.mu.Lock()
		sessions := slices.Clone(s.sessions)
		s.mu.Unlock()
		for _, ss := range sessions {
			_ = ss.c.Close()
		}
	})
}

// Sessions is the number of API sessions currently connected.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

type session struct {
	srv      *Server
	c        net.Conn
	n        int
	clientID int
	wmu      sync.Mutex
	// accountUpdates is set while the client subscribes to reqAccountUpdates.
	accountUpdates bool
	// portfolioWithheld is set on a subscription TWS answered before it had
	// loaded the portfolio: it hears account values but no portfolio rows
	// until it is unsubscribed. sawUnloaded records that this socket
	// subscribed while the portfolio was not loaded.
	portfolioWithheld bool
	sawUnloaded       bool
}

func (ss *session) send(bodies ...[]byte) {
	var buf []byte
	for _, b := range bodies {
		buf = appendFrame(buf, b)
	}
	ss.wmu.Lock()
	defer ss.wmu.Unlock()
	_, _ = ss.c.Write(buf)
}

func (ss *session) text(id int, fields ...string) { ss.send(textMessage(id, fields...)) }

// fail sends an error, as protocol buffers (ErrorMessage) the way TWS does
// from server version 203.
func (ss *session) fail(reqID, code int, message string) {
	var w protoWriter
	w = w.varint(1, int64(reqID)).varint(2, ss.srv.now().UnixMilli()).varint(3, int64(code)).str(4, message)
	ss.send(protoMessage(msgError, w))
}

func (s *Server) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.accepted++
		ss := &session{srv: s, c: c, n: s.accepted, clientID: -1}
		s.sessions = append(s.sessions, ss)
		s.mu.Unlock()
		go ss.serve()
	}
}

func (s *Server) drop(ss *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = slices.DeleteFunc(s.sessions, func(x *session) bool { return x == ss })
}

// accountClock sends updateAccountTime to every subscribed session, as TWS
// does while account updates stream.
func (s *Server) accountClock() {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
		}
		for _, ss := range s.subscribed() {
			ss.text(msgAccountTime, "1", s.now().Format("15:04"))
		}
	}
}

func (s *Server) subscribed() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*session
	for _, ss := range s.sessions {
		if ss.accountUpdates {
			out = append(out, ss)
		}
	}
	return out
}

func (ss *session) serve() {
	defer ss.srv.drop(ss)
	defer ss.c.Close()
	r := bufio.NewReader(ss.c)
	prefix := make([]byte, 4)
	if _, err := io.ReadFull(r, prefix); err != nil || string(prefix) != "API\x00" {
		return
	}
	if _, err := readFrame(r); err != nil { // the client's version range
		return
	}
	ss.send(fmt.Appendf(nil, "%d\x00%s\x00", ServerVersion, ss.srv.now().Format("20060102 15:04:05 MST")))
	for {
		body, err := readFrame(r)
		if err != nil {
			return
		}
		f := decodeFrame(body, ss.n, ss.clientID, ss.srv.now())
		ss.srv.rec.add(f)
		if f.MsgID == startAPI && !f.Proto {
			if !ss.start(f.Fields) {
				return
			}
			continue
		}
		ss.dispatch(f)
	}
}

// start answers startAPI the way TWS does: a client id already in use gets
// error 326 and the socket is closed; otherwise the startup burst ends with
// the next order id and the managed account.
func (ss *session) start(fields []string) bool {
	if len(fields) > 1 {
		ss.clientID, _ = strconv.Atoi(fields[1])
	}
	s := ss.srv
	s.mu.Lock()
	for _, other := range s.sessions {
		if other != ss && other.clientID == ss.clientID {
			s.mu.Unlock()
			ss.fail(-1, 326, "Unable to connect as the client id is already in use. Retry with a unique client id.")
			return false
		}
	}
	hold := s.startupHold
	s.mu.Unlock()
	if hold > 0 {
		ss.fail(-1, 2110, "Connectivity between Trader Workstation and server is broken. It will be restored automatically.")
		select {
		case <-time.After(hold):
		case <-s.done:
			return false
		}
	}
	s.mu.Lock()
	next := s.nextID
	s.mu.Unlock()
	ss.text(msgNextValidID, "1", itoa(next))
	ss.text(msgManagedAccounts, "1", s.book.Account())
	ss.fail(-1, 2104, "Market data farm connection is OK:usfarm")
	ss.fail(-1, 2106, "HMDS data farm connection is OK:ushmds")
	ss.fail(-1, 2158, "Sec-def data farm connection is OK:secdefil")
	return true
}

func field(fields []string, i int) string {
	if i < len(fields) {
		return fields[i]
	}
	return ""
}

func atoi(s string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(s))
	return v
}

func (ss *session) dispatch(f Frame) {
	s, fs := ss.srv, f.Fields
	if f.Proto {
		switch f.MsgID {
		case placeOrder:
			if f.Order == nil {
				ss.fail(-1, 320, "Error reading request: placeOrder could not be decoded")
				return
			}
			if f.Order.SecType == "CASH" {
				ss.placeFX(*f.Order)
				return
			}
			ss.place(*f.Order)
		case cancelOrder:
			id, _ := cancelOrderID(f.Raw[4:])
			if !s.deferWhileDown(func() { ss.cancel(id) }) {
				ss.cancel(id)
			}
		default:
			s.rec.noteUnsimulated(f.Name)
			ss.fail(-1, 503, "The TWS is out of date and must be upgraded: "+f.Name)
		}
		return
	}
	switch f.MsgID {
	case reqCurrentTime:
		ss.text(msgCurrentTime, "1", strconv.FormatInt(s.now().Unix(), 10))
	case reqIDs:
		s.mu.Lock()
		next := s.nextID
		s.mu.Unlock()
		ss.text(msgNextValidID, "1", itoa(next))
	case reqManagedAccts:
		ss.text(msgManagedAccounts, "1", s.book.Account())
	case reqMarketDataType, cancelMktData, cancelHistorical, cancelAccountSumm, cancelPositions, cancelPnL, cancelHeadTimestamp, reqAutoOpenOrders:
		// No answer: TWS confirms none of these.
	case reqAccountUpdates:
		ss.accountUpdatesRequest(field(fs, 1) == "1", field(fs, 2))
	case reqAccountSummary:
		ss.accountSummary(atoi(field(fs, 1)), strings.Split(field(fs, 3), ","))
	case reqPnL:
		ss.pnl(atoi(field(fs, 0)))
	case reqPnLSingle:
		ss.pnlSingle(atoi(field(fs, 0)), atoi(field(fs, 3)))
	case reqWSHMetaData, reqWSHEventData:
		// The simulated account has no Wall Street Horizon subscription.
		ss.fail(atoi(field(fs, 0)), 10276, "News feed is not allowed")
	case cancelWSHMetaData, cancelWSHEventData, cancelPnLSingle:
	case reqPositions:
		ss.positions()
	case reqPositionsMulti:
		ss.positionsMulti(atoi(field(fs, 1)), field(fs, 2), field(fs, 3))
	case cancelPositionsMul, cancelAcctUpdsMulti:
	case reqAcctUpdatesMulti:
		ss.accountUpdatesMulti(atoi(field(fs, 1)), field(fs, 2), field(fs, 3), field(fs, 4) == "1")
	case exerciseOptions:
		ss.exercise(fs)
	case reqContractDetails:
		ss.contractDetails(atoi(field(fs, 1)), contractQueryOf(fs, 2))
	case reqMktData:
		ss.marketData(atoi(field(fs, 1)), contractQueryOf(fs, 2), field(fs, 15), field(fs, 16) == "1")
	case reqHistoricalData:
		ss.history(fs)
	case reqHeadTimestamp:
		ss.text(msgHeadTimestamp, field(fs, 0), "20100104-14:30:00")
	case reqMarketRule:
		ss.text(msgMarketRule, append([]string{field(fs, 0)}, marketRuleFields(atoi(field(fs, 0)))...)...)
	case reqSecDefOptParams:
		ss.optionParams(atoi(field(fs, 0)), field(fs, 1), atoi(field(fs, 4)))
	case reqMatchingSymbols:
		ss.text(msgSymbolSamples, symbolSampleFields(atoi(field(fs, 0)), ss.srv.book.matchingStocks(field(fs, 1)))...)
	case reqAllOpenOrders, reqOpenOrders:
		ss.openOrders(f.MsgID == reqAllOpenOrders)
	case reqCompletedOrders:
		ss.text(msgCompletedOrdersEnd)
	case reqExecutions:
		ss.executions(atoi(field(fs, 1)))
	case reqGlobalCancel:
		for _, o := range s.book.Orders() {
			if o.Working() || o.Status == "Untransmitted" {
				ss.cancel(o.OrderID)
			}
		}
	default:
		// An unmodelled request is answered, never left hanging, so a reader
		// waiting on it ends at once and the session stays healthy.
		reqID := -1
		if len(fs) > 1 {
			if v, err := strconv.Atoi(fs[1]); err == nil {
				reqID = v
			}
		}
		s.rec.noteUnsimulated(f.Name)
		ss.fail(reqID, 10000+f.MsgID, "twssim: request "+f.Name+" is not simulated")
	}
}

func (ss *session) accountUpdatesRequest(subscribe bool, account string) {
	s := ss.srv
	s.mu.Lock()
	if !subscribe {
		ss.accountUpdates, ss.portfolioWithheld = false, false
		s.mu.Unlock()
		return
	}
	if ss.accountUpdates {
		// A subscribe on a live subscription is not a refresh: live, TWS
		// answered none of 21 repeats in ten minutes with a row or an end
		// marker.
		s.mu.Unlock()
		return
	}
	if account != "" && account != s.book.Account() {
		s.mu.Unlock()
		ss.fail(-1, 321, "Error validating request.-'bW' : cause - Invalid account code")
		return
	}
	ss.accountUpdates = true
	if s.portfolioUnloaded {
		ss.sawUnloaded = true
	}
	ss.portfolioWithheld = s.portfolioUnloaded || (s.portfolioSocketBound && ss.sawUnloaded)
	withheld := ss.portfolioWithheld
	s.mu.Unlock()
	ss.send(ss.srv.accountFrames(!withheld)...)
	ss.text(msgAccountDownloadEnd, "1", s.book.Account())
}

// HoldStartup makes every later startAPI wait hold for its startup burst,
// after a 2110 notice sent at once, as a TWS whose own link to IBKR is down
// may: once a bulk-lane connect during such a break took longer than
// the daemon's handshake budget. The client id counts as taken from startAPI,
// as at TWS. Zero answers at once again.
func (s *Server) HoldStartup(hold time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startupHold = hold
}

// SetPortfolioLoaded says whether the simulated TWS has loaded the account's
// portfolio. While it has not, as a TWS just after its login, a subscription
// is answered with the account values (gross position value included) and an
// end marker but no portfolio rows, and it hears no rows later either.
// Loading the portfolio changes nothing for a live subscription; an
// unsubscribe and a new subscribe, or a new session, downloads the book.
// socketBound is the pessimistic case: the withheld state sticks to every
// socket that subscribed while unloaded, so only a new session gets the book.
// Whether a real TWS answers an unsubscribe and subscribe on the same socket
// with the book is not on record; a new socket got it, seen live.
func (s *Server) SetPortfolioLoaded(loaded, socketBound bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.portfolioUnloaded = !loaded
	s.portfolioSocketBound = socketBound
}

// HoldPortfolioRows makes the portfolio stream lag: while hold is set, a fill
// reaches the client as its execution, order status and account values, but no
// subscription hears a portfolio row, so the client still sees the quantities
// from before. A positions request, and a new subscription's download, answer
// the book as it is. Releasing the hold streams the rows at once. How long a
// real TWS takes between the two is not on record.
func (s *Server) HoldPortfolioRows(hold bool) {
	s.mu.Lock()
	s.rowsHeld = hold
	s.mu.Unlock()
	if !hold {
		s.pushAccount()
	}
}

// accountFrames are the account values, every portfolio row and the account
// time, as reqAccountUpdates streams them.
func (s *Server) accountFrames(withRows bool) [][]byte {
	b := s.book
	b.mu.Lock()
	values := b.accountValuesLocked()
	var rows []portfolioRow
	if withRows {
		rows = b.portfolioLocked()
	}
	b.mu.Unlock()
	var out [][]byte
	for _, v := range values {
		out = append(out, textMessage(msgAccountValue, "2", v.key, v.value, v.currency, b.Account()))
	}
	for _, r := range rows {
		in, p := r.in, r.pos
		value := p.Quantity * in.Price * multiplier(in)
		unreal := value - p.AvgCost*p.Quantity
		_, strike, _, mult := contractTerms(in)
		exch := in.PrimaryExch
		switch {
		case in.SecType == "OPT":
			// TWS reports a held option on a concrete exchange; its route is SMART.
			exch = optionPositionExchange
		case isFuture(in):
			exch = in.Exchange
		}
		out = append(out, textMessage(msgPortfolioValue, "8", itoa(in.ConID), in.Symbol, in.SecType, in.Expiry, strike, in.Right, mult, exch, in.Currency, in.LocalSymbol, in.TradingClass,
			num(p.Quantity), num(in.Price), num2(value), num(p.AvgCost), num2(unreal), "0", b.Account()))
	}
	out = append(out, textMessage(msgAccountTime, "1", s.now().Format("15:04")))
	return out
}

func (ss *session) accountSummary(reqID int, tags []string) {
	b := ss.srv.book
	b.mu.Lock()
	rows := b.summaryRowsLocked(tags)
	b.mu.Unlock()
	var out [][]byte
	for _, r := range rows {
		out = append(out, textMessage(msgAccountSummary, "1", itoa(reqID), b.Account(), r.key, r.value, r.currency))
	}
	out = append(out, textMessage(msgAccountSummaryEnd, "1", itoa(reqID)))
	ss.send(out...)
}

func (ss *session) pnl(reqID int) {
	b := ss.srv.book
	b.mu.Lock()
	f := b.figuresLocked()
	b.mu.Unlock()
	ss.text(msgPnL, itoa(reqID), "0", num2(f.unrealized), "0")
}

func (ss *session) pnlSingle(reqID, conID int) {
	b := ss.srv.book
	b.mu.Lock()
	p, held := b.pos[conID]
	in := b.instr[conID]
	b.mu.Unlock()
	if !held || in == nil {
		ss.text(msgPnLSingle, itoa(reqID), "0", "0", "0", "0", "0")
		return
	}
	ss.text(msgPnLSingle, itoa(reqID), num(p.Quantity), "0", num2((in.Price*multiplier(*in)-p.AvgCost)*p.Quantity), "0", num2(p.Quantity*in.Price*multiplier(*in)))
}

func (ss *session) positions() {
	b := ss.srv.book
	b.mu.Lock()
	rows := b.portfolioLocked()
	b.mu.Unlock()
	var out [][]byte
	for _, r := range rows {
		expiry, strike, right, mult := contractTerms(r.in)
		out = append(out, textMessage(msgPosition, "3", b.Account(), itoa(r.in.ConID), r.in.Symbol, r.in.SecType, expiry, strike, right, mult, r.in.Exchange, r.in.Currency, r.in.LocalSymbol, r.in.TradingClass, num(r.pos.Quantity), num(r.pos.AvgCost)))
	}
	out = append(out, textMessage(msgPositionEnd, "1"))
	ss.send(out...)
}

// positionsMulti answers reqPositionsMulti for one account and model, as
// IBKR's EDecoder reads it: a positionMulti row per held line (version 1,
// the request id, the account, the contract, the position, the average cost,
// the model code), then positionMultiEnd. Another account gets the end only.
// Unanswered, every preview that read the account's positions this way
// waited out its 5 s timeout.
func (ss *session) positionsMulti(reqID int, account, model string) {
	b := ss.srv.book
	b.mu.Lock()
	rows := b.portfolioLocked()
	b.mu.Unlock()
	id := itoa(reqID)
	var out [][]byte
	if strings.EqualFold(account, b.Account()) && model == "" {
		for _, r := range rows {
			in := r.in
			expiry, strike, right, mult := contractTerms(in)
			out = append(out, textMessage(msgPositionMulti, "1", id, b.Account(), itoa(in.ConID), in.Symbol, in.SecType, expiry, strike, right, mult,
				in.Exchange, in.Currency, in.LocalSymbol, in.TradingClass, num(r.pos.Quantity), num(r.pos.AvgCost), ""))
		}
	}
	out = append(out, textMessage(msgPositionMultiEnd, "1", id))
	ss.send(out...)
}

const noSecurityDefinition = "No security definition has been found for the request"

// contractQueryOf reads a request's contract fields from index at: conId,
// symbol, secType, expiry, strike, right, multiplier, exchange, primary
// exchange, currency.
func contractQueryOf(fs []string, at int) contractQuery {
	strike, _ := strconv.ParseFloat(field(fs, at+4), 64)
	return contractQuery{conID: atoi(field(fs, at)), symbol: field(fs, at+1), secType: field(fs, at+2), expiry: field(fs, at+3), strike: strike, right: field(fs, at+5), currency: field(fs, at+9)}
}

func (ss *session) contractDetails(reqID int, q contractQuery) {
	found := ss.srv.book.lookupContract(q)
	if ss.srv.silentOn(found) {
		return
	}
	ss.afterDefinitionDelay(func() {
		// A bill or bond asked for by symbol that names no line ends its
		// search empty, without an error, as seen live.
		if len(found) == 0 && !(bondSecType(q.secType) && q.symbol != "") {
			ss.fail(reqID, 200, noSecurityDefinition)
			return
		}
		var out [][]byte
		for _, in := range found {
			if isBond(in) {
				if in.Bond.FactorPriced {
					ss.fail(reqID, codeFactorPriced, "Warning: "+in.TradingClass+" product is trading on the basis of currency price with factor")
				}
				out = append(out, textMessage(msgBondContractData, bondContractFields(reqID, in, ss.srv.now())...))
				continue
			}
			out = append(out, textMessage(msgContractDetails, contractDetailsFields(reqID, in)...))
		}
		out = append(out, textMessage(msgContractDetailsEnd, "1", itoa(reqID)))
		ss.send(out...)
	})
}

// afterDefinitionDelay answers a lookup now, or after DefinitionDelay on its
// own goroutine, so lookups in flight overlap as the broker's do.
func (ss *session) afterDefinitionDelay(answer func()) {
	if ss.srv.definitionDelay <= 0 {
		answer()
		return
	}
	time.AfterFunc(ss.srv.definitionDelay, answer)
}

// contractDetailsFields is the server-version-203 contractData layout (no
// version field; lastTradeDate, size rules and ineligibility reasons present).
func contractDetailsFields(reqID int, in Instrument) []string {
	orderTypes := "LMT,MKT,STP,STPLMT,TRAIL,TRAILLIMIT,REL"
	valid := in.validExchanges()
	rule := in.MarketRule
	if rule == 0 {
		rule = 26
	}
	// One market rule per valid exchange, in the same order, as TWS lists them.
	rules := strings.TrimSuffix(strings.Repeat(itoa(rule)+",", strings.Count(valid, ",")+1), ",")
	stockType := ""
	if in.SecType == "STK" {
		stockType = "COMMON"
	}
	strike, mult, under, underSym, underType, month := "0", "", "0", in.Symbol, in.SecType, ""
	if in.SecType == "OPT" {
		strike, mult, under, underType, month = num(in.Strike), num(multiplier(in)), itoa(in.UnderConID), "STK", in.Expiry[:6]
		orderTypes = "LMT,MKT,STP,STPLMT,REL,COMBO"
	}
	if isFuture(in) {
		mult, underType, month = num(multiplier(in)), "IND", in.Expiry[:6]
	}
	return []string{itoa(reqID), in.Symbol, in.SecType, in.Expiry, in.Expiry, strike, in.Right, in.Exchange, in.Currency, in.LocalSymbol, in.TradingClass, in.TradingClass, itoa(in.ConID), num(in.MinTick), mult, orderTypes, valid, itoa(max(in.PriceMagnifier, 1)), under, in.LongName, in.PrimaryExch, month, "", "", "", timeZoneOf(in), "", "", "", "0", "0", "1", underSym, underType, rules, in.Expiry, stockType, num(in.lot()), num(in.lot()), num(in.lot()), "0"}
}

// optionPositionExchange is the exchange a held option's portfolio row
// names, as real TWS does; orders route SMART.
const optionPositionExchange = "AMEX"

// optionParams answers reqSecDefOptParams: one row of the underlying's
// chain on SMART (its trading class, multiplier, expiries and strikes), then
// the end; an underlying with no options gets the end alone.
func (ss *session) optionParams(reqID int, symbol string, underConID int) {
	class, expiries, strikes := ss.srv.book.optionChain(underConID, symbol)
	ss.afterDefinitionDelay(func() { ss.sendOptionParams(reqID, underConID, class, expiries, strikes) })
}

func (ss *session) sendOptionParams(reqID, underConID int, class string, expiries []string, strikes []float64) {
	var out [][]byte
	if len(expiries) > 0 {
		fields := []string{itoa(reqID), "SMART", itoa(underConID), class, "100", itoa(len(expiries))}
		fields = append(fields, expiries...)
		fields = append(fields, itoa(len(strikes)))
		for _, k := range strikes {
			fields = append(fields, num(k))
		}
		out = append(out, textMessage(msgSecDefOpt, fields...))
	}
	out = append(out, textMessage(msgSecDefOptEnd, itoa(reqID)))
	ss.send(out...)
}

// Tick types of the TWS API.
const (
	tickBidSize = 0
	tickBid     = 1
	tickAsk     = 2
	tickAskSize = 3
	tickLast    = 4
	tickLastSz  = 5
	tickVolume  = 8
	tickClose   = 9
	// Option ticks: computations for bid, ask, last and the model, and the
	// open interest of calls and puts.
	tickBidOptionComp   = 10
	tickAskOptionComp   = 11
	tickLastOptionComp  = 12
	tickModelOptionComp = 13
	tickOptionCallOI    = 27
	tickOptionPutOI     = 28
	// Misc Stats (generic tick 165): the 13-, 26- and 52-week lows and
	// highs, and the average volume.
	tickLow13Week  = 15
	tickHigh13Week = 16
	tickLow26Week  = 17
	tickHigh26Week = 18
	tickLow52Week  = 19
	tickHigh52Week = 20
	tickAvgVolume  = 21
	// tickShortableShares answers generic tick 236.
	tickShortableShares = 89
)

func (ss *session) marketData(reqID int, cq contractQuery, genericTicks string, snapshot bool) {
	found := ss.srv.book.lookupContract(cq)
	if len(found) != 1 {
		ss.fail(reqID, 200, noSecurityDefinition)
		return
	}
	q, feed := ss.srv.feedFor(found[0], quoteOf(found[0]))
	if feed == FeedNone {
		return
	}
	id := itoa(reqID)
	dataType := "1"
	if feed == FeedDelayed {
		dataType = "3"
	}
	// An option whose market is closed answers as IBKR did live before the
	// US open: frozen (type 2), both sides and the model, no
	// displayed bid or ask size.
	frozen := found[0].SecType == "OPT" && feed != FeedDelayed && !ss.srv.sessionOpen(marketOf(found[0]))
	if frozen {
		dataType = "2"
	}
	out := [][]byte{textMessage(msgMarketDataType, "1", id, dataType)}
	price := func(tick int, v float64) {
		if v > 0 {
			out = append(out, textMessage(msgTickPrice, "6", id, itoa(tick), num(v), "100", "0"))
		}
	}
	size := func(tick int, v float64) {
		out = append(out, textMessage(msgTickSize, "6", id, itoa(tick), num(v)))
	}
	price(tickBid, q.bid)
	price(tickAsk, q.ask)
	price(tickLast, q.last)
	price(tickClose, q.close)
	if q.bid > 0 && !frozen {
		size(tickBidSize, 100)
		size(tickAskSize, 100)
	}
	if isBond(found[0]) {
		out = append(out, bondYieldTicks(id, found[0], q, ss.srv.now())...)
	}
	size(tickLastSz, 100)
	size(tickVolume, 1_000_000)
	if in := found[0]; in.SecType == "OPT" && feed != FeedNoGreeks {
		m, spot := ss.srv.book.greeks(in)
		size(tickOptionCallOI, 500)
		size(tickOptionPutOI, 500)
		for _, tick := range []int{tickBidOptionComp, tickAskOptionComp, tickLastOptionComp, tickModelOptionComp} {
			out = append(out, textMessage(msgTickOptionComputation, id, itoa(tick), "0", num(optionVolatility), num(roundTo(m.delta, 0.0001)), num(roundTo(m.price, 0.0001)), "0",
				num(roundTo(m.gamma, 0.0001)), num(roundTo(m.vega, 0.0001)), num(roundTo(m.theta, 0.0001)), num(spot)))
		}
	}
	// Misc Stats, as TWS answers generic tick 165: the range of the daily
	// bars history serves. Without it a read waiting on the 52-week high
	// (the regime's) ran into its timeout on every refresh.
	if slices.Contains(strings.Split(genericTicks, ","), "165") {
		for _, w := range []struct {
			days      int
			low, high int
		}{{91, tickLow13Week, tickHigh13Week}, {182, tickLow26Week, tickHigh26Week}, {364, tickLow52Week, tickHigh52Week}} {
			low, high := q.last, q.last
			for _, b := range dailyBars(found[0], ss.srv.now(), w.days) {
				if low <= 0 {
					low, high = b.low, b.high
				}
				low, high = min(low, b.low), max(high, b.high)
			}
			price(w.low, low)
			price(w.high, high)
		}
		size(tickAvgVolume, 1_000_000)
	}
	// Generic tick 236: how hard the stock is to borrow (46) and the shares
	// to borrow (89), for a contract whose borrow is set.
	if br, ok := ss.srv.book.borrowOf(found[0].ConID); ok && slices.Contains(strings.Split(genericTicks, ","), "236") {
		out = append(out, textMessage(msgTickGeneric, "6", id, "46", itoa(br.difficulty())))
		size(tickShortableShares, br.Shares)
	}
	if snapshot {
		out = append(out, textMessage(msgTickSnapshotEnd, "1", id))
	}
	ss.send(out...)
	if feed == FeedCorrectedFrozen {
		time.AfterFunc(frozenCorrection, func() { ss.send(textMessage(msgMarketDataType, "1", id, "2")) })
	}
}

// history answers reqHistoricalData: 5 and 30 minute bars (intradayBars), and
// daily bars (dailyBars) for every other size. The daily bars used to end on
// the day before the clock's UTC date, so from the close until 19:00 New York
// time the series lacked the session a daemon had just completed and read
// stale.
func (ss *session) history(fs []string) {
	reqID := atoi(field(fs, 0))
	found := ss.srv.book.lookup(atoi(field(fs, 1)), field(fs, 2), field(fs, 3), field(fs, 10))
	if len(found) != 1 {
		ss.fail(reqID, 200, noSecurityDefinition)
		return
	}
	in := found[0]
	duration := ""
	for i := 14; i+1 < len(fs); i++ {
		if barSize(fs[i]) {
			duration = fs[i+1]
			if size, ok := intradaySizes[fs[i]]; ok {
				ss.intradayHistory(reqID, in, size, durationDays(duration), fs[i-1], field(fs, i+4))
				return
			}
			break
		}
	}
	bars := dailyBars(in, ss.srv.now(), durationDays(duration))
	if slices.Contains(fs, "FEE_RATE") {
		br, ok := ss.srv.book.borrowOf(in.ConID)
		if !ok {
			ss.fail(reqID, 162, "Historical Market Data Service error message:HMDS query returned no data")
			return
		}
		bars = feeRateBars(bars, br.FeeRate)
	}
	fields := []string{itoa(reqID), itoa(len(bars))}
	for _, b := range bars {
		fields = append(fields, b.date.Format("20060102"), num(b.open), num(b.high), num(b.low), num(b.close), "1000000", num(b.close), "1000")
	}
	first, last := "", ""
	if len(bars) > 0 {
		first, last = bars[0].date.Format("20060102"), bars[len(bars)-1].date.Format("20060102")
	}
	ss.send(textMessage(msgHistoricalData, fields...), textMessage(msgHistoricalDataEnd, itoa(reqID), first, last))
}

// intradayHistory answers a request for bars inside the session. As EClient
// documents formatDate, 2 dates an intraday bar in seconds since 1970. The
// other form is a text whose time zone the API sources do not settle, so it is
// refused as not simulated.
func (ss *session) intradayHistory(reqID int, in Instrument, size time.Duration, sessions int, until, formatDate string) {
	var end time.Time
	var err error
	if until != "" {
		end, err = time.Parse(historyInstant, until)
	}
	if err != nil || formatDate != "2" {
		ss.srv.rec.noteUnsimulated("reqHistoricalData intraday end or date format")
		ss.fail(reqID, 10000+reqHistoricalData, "twssim: an intraday history request with the end "+strconv.Quote(until)+" and the date format "+strconv.Quote(formatDate)+" is not simulated")
		return
	}
	bars := intradayBars(in, ss.srv.now(), end, sessions, size)
	if len(bars) == 0 {
		ss.fail(reqID, 162, "Historical Market Data Service error message:HMDS query returned no data")
		return
	}
	fields := []string{itoa(reqID), itoa(len(bars))}
	for _, b := range bars {
		fields = append(fields, strconv.FormatInt(b.date.Unix(), 10), num(b.open), num(b.high), num(b.low), num(b.close), "10000", num(b.close), "100")
	}
	ss.send(textMessage(msgHistoricalData, fields...), textMessage(msgHistoricalDataEnd, itoa(reqID), bars[0].date.Format(historyInstant), bars[len(bars)-1].date.Format(historyInstant)))
}

// historyInstant is IBKR's UTC form of an instant (EClient: "yyyyMMdd-HH:mm:ss").
const historyInstant = "20060102-15:04:05"

// dailyBar is one simulated bar; date is its day, or its start inside one.
type dailyBar struct {
	date                   time.Time
	open, high, low, close float64
}

// dailyBars is the deterministic daily path history serves for days calendar
// days at now: it drifts up gently, or by the instrument's Drift, and settles
// on its price.
func dailyBars(in Instrument, now time.Time, days int) []dailyBar {
	dates := dailyBarDates(now, days)
	// With a prior close the settled bars end on it, and the bar of a
	// session under way (today's, before the 16:00 New York close) ends on
	// the price.
	anchor, forming := in.Price, false
	if in.PriorClose > 0 && len(dates) > 0 {
		anchor = in.PriorClose
		ny := now.In(newYork)
		forming = dates[len(dates)-1].Format("20060102") == ny.Format("20060102") && ny.Hour() < 16
	}
	drift := in.Drift
	if drift == 0 {
		drift = 0.0003
	}
	bars := make([]dailyBar, 0, len(dates))
	for i, d := range dates {
		k := float64(len(dates) - 1 - i) // trading days before the last bar
		var closeP float64
		switch {
		case forming && k == 0:
			closeP = roundTo(in.Price, in.MinTick)
		case forming:
			closeP = roundTo(anchor/(1+drift*(k-1))*(1+0.004*math.Sin((k-1)/5)), in.MinTick)
		default:
			closeP = roundTo(anchor/(1+drift*k)*(1+0.004*math.Sin(k/5)), in.MinTick)
		}
		bars = append(bars, barAround(d, closeP, k, in.MinTick))
	}
	return bars
}

// barAround is the bar that closes at closeP; k is its place in the wave that
// sets its open.
func barAround(at time.Time, closeP, k, tick float64) dailyBar {
	openP := roundTo(closeP*(1-0.001*math.Cos(k/3)), tick)
	return dailyBar{
		date: at, open: openP, close: closeP,
		high: roundTo(max(openP, closeP)*1.004, tick),
		low:  roundTo(min(openP, closeP)*0.996, tick),
	}
}

// newYork is the exchange clock the simulated daily bars settle on.
var newYork = func() *time.Location {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err) // time/tzdata is linked in above
	}
	return loc
}()

// dailyBarDates lists the dates of the daily bars a request for days calendar
// days gets at now, oldest first: weekdays up to the last one whose New York
// open (09:30) now has passed. As TWS does, it serves the bar of the session
// under way, so the last bar is never older than the last completed session
// at any hour, on an early close included. The simulator knows no exchange
// holidays.
func dailyBarDates(now time.Time, days int) []time.Time {
	ny := now.In(newYork)
	end := time.Date(ny.Year(), ny.Month(), ny.Day(), 0, 0, 0, 0, time.UTC) // the day after the last bar
	if ny.Hour() > 9 || ny.Hour() == 9 && ny.Minute() >= 30 {
		end = end.AddDate(0, 0, 1)
	}
	var dates []time.Time
	for d := end.AddDate(0, 0, -1); len(dates) < days*5/7+1 && d.After(end.AddDate(0, 0, -days-1)); d = d.AddDate(0, 0, -1) {
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			dates = append(dates, d)
		}
	}
	slices.Reverse(dates)
	return dates
}

func barSize(s string) bool {
	for _, unit := range []string{" sec", " min", " hour", " day", " week", " month"} {
		if strings.Contains(s, unit) {
			return true
		}
	}
	return false
}

// durationDays reads a TWS duration ("30 D", "2 W", "6 M", "1 Y") as calendar
// days, at most ten years.
func durationDays(s string) int {
	n, unit, _ := strings.Cut(strings.TrimSpace(s), " ")
	v := max(atoi(n), 1)
	switch strings.TrimSpace(unit) {
	case "W":
		v *= 7
	case "M":
		v *= 31
	case "Y":
		v *= 366
	case "S":
		v = 1
	}
	return min(v, 3660)
}

// Order frames. The protocol-buffer field numbers are IBKR's Contract.proto,
// Order.proto, OrderState.proto, OrderStatus.proto and Execution.proto.
func contractProto(in Instrument, exchange string) []byte {
	var w protoWriter
	w = w.varint(1, int64(in.ConID)).str(2, in.Symbol).str(3, in.SecType)
	if in.SecType == "OPT" {
		w = w.str(4, in.Expiry).double(5, in.Strike).str(6, in.Right).double(7, multiplier(in))
	}
	if isFuture(in) {
		w = w.str(4, in.Expiry).double(7, multiplier(in))
	}
	return w.str(8, exchange).str(9, in.PrimaryExch).str(10, in.Currency).str(11, in.LocalSymbol).str(12, in.TradingClass)
}

func openOrderFrame(o Order, in Instrument, account string, w *whatIf) []byte {
	exchange := o.Exchange
	if exchange == "" {
		exchange = in.Exchange
	}
	contract := contractProto(in, exchange)
	for _, leg := range o.Legs {
		var l protoWriter
		l = l.varint(1, int64(leg.ConID)).varint(2, int64(leg.Ratio)).str(3, leg.Action).str(4, leg.Exchange).varint(5, int64(leg.OpenClose)).varint(6, int64(leg.ShortSalesSlot)).varint(8, int64(leg.ExemptCode))
		contract = protoWriter(contract).bytes(20, l)
	}
	var order protoWriter
	order = order.varint(1, int64(o.ClientID)).varint(2, int64(o.OrderID)).varint(3, int64(o.PermID))
	if o.ParentID > 0 {
		order = order.varint(4, int64(o.ParentID))
	}
	order = order.str(5, o.Action).str(6, num(o.Quantity)).str(8, o.OrderType)
	if o.LimitPrice != 0 || o.OrderType == "LMT" {
		order = order.double(9, o.LimitPrice)
	}
	if o.AuxPrice != 0 {
		order = order.double(10, o.AuxPrice)
	}
	if trailType(o.OrderType) && o.TrailingPercent != 0 {
		order = order.double(22, o.TrailingPercent)
	}
	if trailType(o.OrderType) && o.TrailStopPrice != 0 {
		// The stop where the trail stands now (workStops ratchets it).
		order = order.double(23, o.TrailStopPrice)
	}
	if o.OrderType == "TRAIL LIMIT" && o.LmtPriceOffset != 0 {
		order = order.double(99, o.LmtPriceOffset)
	}
	order = order.str(11, o.TIF).str(12, account).boolean(19, o.OutsideRTH).str(27, o.OcaGroup).str(28, o.OrderRef).str(61, o.AlgoStrategy)
	if o.OcaType != 0 {
		// TWS echoes the group's type with its name (Order.proto ocaType = 30).
		order = order.varint(30, int64(o.OcaType))
	}
	for _, k := range slices.Sorted(maps.Keys(o.AlgoParams)) {
		var entry protoWriter
		order = order.bytes(62, entry.str(1, k).str(2, o.AlgoParams[k]))
	}
	order = order.boolean(65, w != nil).boolean(66, true)
	var state protoWriter
	state = state.str(1, o.Status)
	if w != nil {
		for _, v := range []struct {
			n int
			v float64
		}{
			{2, w.initBefore}, {3, w.maintBefore}, {4, w.equityBefore},
			{5, w.initAfter - w.initBefore}, {6, w.maintAfter - w.maintBefore}, {7, w.equityAfter - w.equityBefore},
			{8, w.initAfter}, {9, w.maintAfter}, {10, w.equityAfter},
			{11, w.commission}, {12, w.commission}, {13, w.commission},
		} {
			if !w.noFee || v.n < 11 {
				state = state.double(v.n, v.v)
			}
		}
		if !w.noFee {
			state = state.str(14, w.commissionCcy)
		}
		state = state.str(15, w.marginCcy).str(28, w.warning)
	}
	var body protoWriter
	body = body.varint(1, int64(o.OrderID)).bytes(2, contract).bytes(3, order).bytes(4, state)
	return protoMessage(msgOpenOrder, body)
}

func orderStatusFrame(o Order, lastFill float64) []byte {
	var w protoWriter
	w = w.varint(1, int64(o.OrderID)).str(2, o.Status).str(3, num(o.Filled)).str(4, num(o.Remaining())).double(5, o.AvgPrice).varint(6, int64(o.PermID))
	w = w.varint(7, int64(o.ParentID)).double(8, lastFill).varint(9, int64(o.ClientID))
	if o.locating {
		w = w.str(10, "locate") // whyHeld: shares for a short are being located
	}
	return protoMessage(msgOrderStatus, w)
}

func execFrame(reqID int, ex Execution) []byte {
	var e protoWriter
	e = e.varint(1, int64(ex.OrderID)).str(2, ex.ExecID).str(3, ex.Time.UTC().Format("20060102-15:04:05")).str(4, ex.Account)
	e = e.str(5, ex.Exchange).str(6, ex.Side).str(7, num(ex.Shares)).double(8, ex.Price).varint(9, int64(ex.PermID)).varint(10, int64(ex.ClientID))
	e = e.str(12, num(ex.CumQty)).double(13, ex.AvgPrice).str(14, ex.OrderRef)
	var body protoWriter
	body = body.varint(1, int64(reqID)).bytes(2, contractProto(ex.Contract, ex.Exchange)).bytes(3, e)
	return protoMessage(msgExecDetails, body)
}

func commissionFrame(ex Execution) []byte {
	return textMessage(msgCommissionReport, "1", ex.ExecID, num(ex.Fee), ex.FeeCcy, "1.7976931348623157E308", "1.7976931348623157E308", "")
}

// pushAccount streams the account and portfolio to every subscribed session
// after the book changed.
func (s *Server) pushAccount() {
	full, values := s.accountFrames(true), s.accountFrames(false)
	for _, ss := range s.subscribed() {
		s.mu.Lock()
		withheld := ss.portfolioWithheld || s.rowsHeld
		s.mu.Unlock()
		if withheld {
			ss.send(values...)
			continue
		}
		ss.send(full...)
	}
}

func (ss *session) openOrders(all bool) {
	b := ss.srv.book
	var out [][]byte
	for _, o := range b.Orders() {
		if !o.Working() && !o.locating || (!all && o.ClientID != ss.clientID) {
			continue
		}
		out = append(out, openOrderFrame(o, ss.srv.instrumentOf(o.PlaceOrder), b.Account(), nil), orderStatusFrame(o, 0))
	}
	out = append(out, protoMessage(msgOpenOrderEnd, nil))
	ss.send(out...)
}

func (ss *session) executions(reqID int) {
	var out [][]byte
	for _, ex := range ss.srv.book.Executions() {
		out = append(out, execFrame(reqID, ex), commissionFrame(ex))
	}
	var end protoWriter
	end = end.varint(1, int64(reqID))
	out = append(out, protoMessage(msgExecDetailsEnd, end))
	ss.send(out...)
}

// timeZoneOf is the time zone id contract details carry for a listing.
func timeZoneOf(in Instrument) string {
	if marketOf(in) == MarketHKHKEX {
		return "Asia/Hong_Kong"
	}
	return "US/Eastern"
}

// MarketRuleHK is the simulator's id for a Hong Kong price grid.
const MarketRuleHK = 4

// marketRuleFields answers reqMarketRule: the count, then each band's low
// edge and increment. Rule MarketRuleHK is the Hong Kong spread table (as
// HKEX publishes it, here with invented ids); every other rule is one cent.
func marketRuleFields(rule int) []string {
	if rule != MarketRuleHK {
		return []string{"1", "0", "0.01"}
	}
	out := []string{itoa(len(hkSpreadTable))}
	for _, b := range hkSpreadTable {
		out = append(out, num(b[0]), num(b[1]))
	}
	return out
}

// maxSymbolSamples is the most matches reqMatchingSymbols answers, as TWS.
const maxSymbolSamples = 16

// symbolSampleFields is the symbolSamples layout at server version 203
// (EDecoder.processSymbolSamplesMsg): reqId, count, then per contract conId,
// symbol, secType, primary exchange, currency, the derivative sec types
// (count and list), description and issuer id.
func symbolSampleFields(reqID int, found []Instrument) []string {
	out := []string{itoa(reqID), itoa(len(found))}
	for _, in := range found {
		out = append(out, itoa(in.ConID), in.Symbol, in.SecType, in.PrimaryExch, in.Currency, "0", in.LongName, "")
	}
	return out
}
