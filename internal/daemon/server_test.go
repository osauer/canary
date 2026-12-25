// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "ibkrd-test-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

type wshContractClient struct {
	payload string
	err     error
	detail  *ibkrlib.ContractDetailsLite
}

func (c wshContractClient) FetchWSHEarnings(context.Context, string) (string, error) {
	return c.payload, c.err
}

func (c wshContractClient) ResolveWSHStockIdentity(context.Context, string, int) (*ibkrlib.ContractDetailsLite, error) {
	return c.detail, c.err
}

func TestWSHProviderAndIdentityContracts(t *testing.T) {
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	for _, payload := range []string{
		`[{"event_type":"wshe_ed","data":{"earnings_date":"20260810","time_of_day":"AFTER MARKET"}}]`,
		`{"events":[{"event_code":"wsh_ed","date":"2026-08-10","time":"AMC"}]}`,
	} {
		got, err := parseWSHEarningsPayload([]byte(payload), now)
		if err != nil || got.Status != rpc.EarningsStatusDate || got.Entry.Date != "2026-08-10" || got.Entry.TimeOfDay != "amc" {
			t.Fatalf("valid WSH payload result = %+v, err=%v", got, err)
		}
	}
	for _, payload := range []string{
		`[] {}`,
		`{"data":[]}`,
		`[{"earnings_date":"20260810","date":"2026-08-11"}]`,
	} {
		got, err := parseWSHEarningsPayload([]byte(payload), now)
		if !errors.Is(err, errWSHEarningsPayloadInvalid) || got.Status != rpc.EarningsStatusFormatChange || got.Failure == nil || got.Failure.Retryable {
			t.Fatalf("invalid WSH payload result = %+v, err=%v", got, err)
		}
	}

	for _, tc := range []struct {
		err       error
		status    string
		code      string
		stage     string
		retryable bool
	}{
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorEntitlementRequired, Operation: "event_data"}, rpc.EarningsStatusTransportFailure, rpc.SourceFailureNotEntitled, rpc.SourceFailureStageWSHEvent, false},
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorMalformedResponse, Operation: "event_data"}, rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageWSHDecode, false},
		{context.DeadlineExceeded, rpc.EarningsStatusTransportFailure, rpc.SourceFailureTimeout, rpc.SourceFailureStageWSHEvent, true},
	} {
		got := classifyWSHEarningsError(tc.err, now)
		if got.Status != tc.status || got.Failure == nil || got.Failure.Code != tc.code || got.Failure.Stage != tc.stage || got.Failure.Retryable != tc.retryable {
			t.Fatalf("WSH error %v classified as %+v", tc.err, got)
		}
	}

	for _, tc := range []struct {
		detail  *ibkrlib.ContractDetailsLite
		outcome string
		fails   bool
	}{
		{&ibkrlib.ContractDetailsLite{ConID: 42, SecType: "STK", StockType: "COMMON"}, earnings.IdentityIssuer, false},
		{&ibkrlib.ContractDetailsLite{ConID: 42, SecType: "STK", StockType: "ETF"}, earnings.IdentityNotApplicable, false},
		{&ibkrlib.ContractDetailsLite{ConID: 43, SecType: "STK", StockType: "COMMON"}, earnings.IdentityUnknown, true},
	} {
		got, err := fetchEarningsIdentityFrom(t.Context(), "SYNTH", 42, now, wshContractClient{detail: tc.detail})
		if got.Outcome != tc.outcome || (err != nil) != tc.fails || (got.Failure != nil) != tc.fails {
			t.Fatalf("WSH identity %+v result = %+v, err=%v", tc.detail, got, err)
		}
	}

	got, err := fetchWSHEarningsProviderFrom(t.Context(), "SYNTH", now, wshContractClient{payload: `[{"earnings_date":"20260810"}]`})
	if err != nil || got.Status != rpc.EarningsStatusDate {
		t.Fatalf("WSH provider result = %+v, err=%v", got, err)
	}
}

func TestDispatchMethodsMatchRPCTimingCatalog(t *testing.T) {
	t.Parallel()

	constants := rpcMethodConstants(t)
	dispatched := dispatchMethodValues(t, constants)
	catalogued := make(map[string]bool)
	for _, timing := range rpc.MethodTimings() {
		catalogued[timing.Method] = true
	}
	for method := range dispatched {
		if !catalogued[method] {
			t.Errorf("dispatched method %q has no rpc timing entry", method)
		}
	}
	for method := range catalogued {
		if !dispatched[method] {
			t.Errorf("rpc timing entry %q has no daemon dispatch case", method)
		}
	}
}

func rpcMethodConstants(t *testing.T) map[string]string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join("..", "rpc", "*.go"))
	if err != nil {
		t.Fatalf("glob rpc files: %v", err)
	}
	fset := token.NewFileSet()
	out := map[string]string{}
	for _, path := range entries {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				values, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range values.Names {
					if !strings.HasPrefix(name.Name, "Method") || i >= len(values.Values) {
						continue
					}
					lit, ok := values.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					value, err := strconv.Unquote(lit.Value)
					if err == nil {
						out[name.Name] = value
					}
				}
			}
		}
	}
	return out
}

// dispatchMethodValues is every method the daemon dispatches: its route table
// and the two streams the connection serves. constants is kept for the
// callers' signature.
func dispatchMethodValues(t *testing.T, _ map[string]string) map[string]bool {
	t.Helper()
	out := map[string]bool{rpc.MethodDisplaySubscribe: true, rpc.MethodRevisionsSubscribe: true, rpc.MethodQuoteSubscribe: true}
	for name := range (&Server{}).routeTable() {
		out[name] = true
	}
	return out
}

func TestStartOpensSocketBeforeGatewayHandshake(t *testing.T) {
	dir := shortTempDir(t)
	t.Setenv("XDG_STATE_HOME", dir)
	sockPath := filepath.Join(dir, "ibkrd.sock")

	tlsFalse := false
	cfg := &config.Resolved{
		Gateway: config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99), TLS: &tlsFalse},
	}

	cfg.Daemon.SetIdleTimeout(0)

	srv := New(Options{
		Config:            cfg,
		SocketPath:        sockPath,
		Version:           "test",
		Logger:            NewLogger(&bytes.Buffer{}, "error"),
		StateDatabasePath: filepath.Join(dir, "daemon.db"),
	})

	srv.orders.orderJournal = orderbook.NewOrderJournalStore(filepath.Join(dir, "order-journal.jsonl"))
	acceptCheck := make(chan error, 1)
	srv.testSeams.initialAcceptLoopStartedForTest = func() {
		srv.mu.Lock()
		inFlight := srv.gateway.connectInFlight
		srv.mu.Unlock()
		if !inFlight {
			acceptCheck <- errors.New("RPC accept loop exposed before initial connection claimed the in-flight gate")
			return
		}
		acceptCheck <- nil
	}
	startCheck := make(chan error, 1)
	srv.gateway.attempterFactory = func(_ discover.Endpoint) connectAttempter {
		return &fakeAttempter{
			blockUntilCtxDone: true,
			startCheck: func() error {
				fi, err := os.Stat(sockPath)
				if err != nil {
					return err
				}
				if fi.Mode()&os.ModeSocket == 0 {
					return errors.New("daemon socket was not published before gateway handshake")
				}
				return nil
			},
			startCheckResult: startCheck,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	startReturned := make(chan error, 1)
	go func() {
		startReturned <- srv.Start(ctx)
	}()

	select {
	case err := <-acceptCheck:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-startReturned:
		t.Fatalf("Start returned before exposing the accept loop: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("accept loop was not exposed")
	}

	select {
	case err := <-startCheck:
		if err != nil {
			t.Fatalf("gateway handshake started before daemon socket was published: %v", err)
		}
	case err := <-startReturned:
		t.Fatalf("Start returned before gateway handshake: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("gateway handshake did not start")
	}

	cancel()
	select {
	case <-startReturned:
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return within 3s of cancellation")
	}
	srv.Stop()
}

// startForReconnect starts a daemon on the gateway config and reports when it
// serves; stop cancels it and waits for Start to return.
func startForReconnect(t *testing.T, gateway config.Gateway) (srv *Server, serving <-chan struct{}, stop func()) {
	t.Helper()
	dir := shortTempDir(t)
	cfg := &config.Resolved{Gateway: gateway}
	cfg.Daemon.SetIdleTimeout(0)
	srv = New(Options{
		Config: cfg, SocketPath: filepath.Join(dir, "ibkrd.sock"), Version: "test",
		Logger: NewLogger(&bytes.Buffer{}, "error"), StateDatabasePath: filepath.Join(dir, "daemon.db"),
		DisableMacroSources: true,
	})
	srv.gateway.attempterFactory = func(discover.Endpoint) connectAttempter {
		return &fakeAttempter{blockUntilCtxDone: true}
	}
	served := make(chan struct{})
	srv.testSeams.initialAcceptLoopStartedForTest = func() { close(served) }
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if err := srv.Start(ctx); err != nil && ctx.Err() == nil {
			t.Errorf("Start: %v", err)
		}
	}()
	return srv, served, func() {
		cancel()
		select {
		case <-returned:
		case <-time.After(30 * time.Second):
			t.Error("Start did not return after cancellation")
		}
	}
}

// A read that asks for the gateway while Start still attaches its authorities waits
// for the initial attempt. A reconnect of its own would read state Start is writing
// and open a second session under the same client ID.
func TestReadsDuringStartNeverConnectAlongsideTheInitialAttempt(t *testing.T) {
	srv, serving, stop := startForReconnect(t, config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99), TLS: new(false)})
	defer stop()
	deadline := time.After(30 * time.Second)
	for {
		if srv.triggerReconnect() {
			t.Fatal("a read during Start began a reconnect alongside the initial attempt")
		}
		select {
		case <-serving:
			return
		case <-deadline:
			t.Fatal("daemon did not start")
		default:
		}
	}
}

// awaitReconnectEnd stops the daemon and waits for the reconnect in flight, which
// reads discover.Probe and which Start does not wait for.
func awaitReconnectEnd(t *testing.T, srv *Server, stop func()) {
	t.Helper()
	stop()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if !srv.gatewayDialPending() {
			return
		}
	}
	t.Fatal("the reconnect did not end with the daemon")
}

// With no gateway at start there is no initial attempt, so nothing keeps its place:
// a read afterwards looks for the gateway again.
func TestStartWithoutAGatewayLeavesReconnectAvailable(t *testing.T) {
	oldProbe := discover.Probe
	discover.Probe = func(context.Context, string, int, time.Duration) (discover.ProbeVerdict, error) {
		return discover.ProbeNoListener, errors.New("synthetic: nothing listens")
	}
	defer func() { discover.Probe = oldProbe }()
	srv, serving, stop := startForReconnect(t, config.Gateway{Host: "127.0.0.1", ClientID: new(99)})
	defer stop()
	select {
	case <-serving:
	case <-time.After(30 * time.Second):
		t.Fatal("daemon did not start")
	}
	// A daemon read loop may be the one that reconnects, so the attempt is what
	// counts, not which caller began it.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		srv.triggerReconnect()
		srv.mu.Lock()
		attempted := !srv.gateway.lastReconnectAttemptAt.IsZero()
		srv.mu.Unlock()
		if attempted {
			awaitReconnectEnd(t, srv, stop)
			return
		}
	}
	t.Fatal("the initial attempt's place outlived a failed discovery, so the daemon can never reconnect")
}

type fakeAttempter struct {
	account           string
	backend           ibkrlib.BackendLinkReport
	connectOk         bool
	startErr          error
	lastError         string
	blockUntilCtxDone bool
	startCheck        func() error
	startCheckResult  chan<- error
	connected         atomic.Bool
	stopCalls         atomic.Int32

	setMarketDataType atomic.Int32
	requestedAccount  atomic.Value
}

func (f *fakeAttempter) Start(ctx context.Context) error {
	if f.startCheck != nil && f.startCheckResult != nil {
		f.startCheckResult <- f.startCheck()
	}
	if f.blockUntilCtxDone {
		<-ctx.Done()
		return ctx.Err()
	}
	if f.startErr != nil {
		return f.startErr
	}
	if f.connectOk {
		f.connected.Store(true)
	}
	return nil
}
func (f *fakeAttempter) Stop() error {
	f.stopCalls.Add(1)
	f.connected.Store(false)
	return nil
}
func (f *fakeAttempter) AccountID() string                      { return f.account }
func (f *fakeAttempter) BackendLink() ibkrlib.BackendLinkReport { return f.backend }
func (f *fakeAttempter) IsConnected() bool                      { return f.connected.Load() }
func (f *fakeAttempter) UsingTLS() bool                         { return false }
func (f *fakeAttempter) LastError() string                      { return f.lastError }
func (f *fakeAttempter) SetMarketDataType(t int) error {
	f.setMarketDataType.Store(int32(t))
	return nil
}
func (f *fakeAttempter) RequestAccountUpdates(account string) error {
	f.requestedAccount.Store(account)
	return nil
}
func (f *fakeAttempter) SubscribeAccountPnL(account string) error {

	return nil
}

func TestMajorBridgeAcceptsCompletedV2AndRejectsInterruptedV2(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := &Server{
		storage: storageRuntime{
			productionStateDatabase: true,
		},
	}
	write := func(status string, revision int64) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"status": status, "created_at": time.Now().UTC()})
		if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: legacyCutoverManifestKind, ExpectedRevision: revision, JSON: raw,
		}); err != nil {
			t.Fatal(err)
		}
	}
	write("pending_seal", 0)
	if err := s.validateMajorBridge(t.Context(), store); err == nil {
		t.Fatal("interrupted v2 cutover was accepted")
	}
	write("sealed", 1)
	if err := s.validateMajorBridge(t.Context(), store); err != nil {
		t.Fatalf("completed v2 bridge: %v", err)
	}
}

func privateTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDecorateQuoteMarksOldLivePriceStale(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	loc := mustLocation(t, "America/New_York")
	last, prev := 652.10, 650.25
	asOf := time.Date(2026, 5, 26, 10, 30, 0, 0, loc)
	q := &rpc.Quote{
		Symbol:    "SPY",
		Last:      &last,
		PrevClose: &prev,
		DataType:  rpc.MarketDataLive,
		PriceAt:   asOf.Add(-20 * time.Minute),
		AsOf:      asOf,
	}

	srv.decorateQuote(q, marketcal.MarketUSEquity)

	if q.Price == nil || *q.Price != last {
		t.Fatalf("Price = %v, want last %.2f", q.Price, last)
	}
	if q.PriceSource != "last" {
		t.Fatalf("PriceSource = %q, want last", q.PriceSource)
	}
	if q.Change == nil || math.Abs(*q.Change-1.85) > 0.0001 {
		t.Fatalf("Change = %v, want 1.85", q.Change)
	}
	if !q.Stale {
		t.Fatal("expected stale quote during open market")
	}
	if !strings.Contains(q.StaleReason, "20m old") {
		t.Fatalf("StaleReason = %q, want age detail", q.StaleReason)
	}
	if got, want := q.PriceAsOf, "Frozen: May 26 at 10:10:00 AM EDT"; got != want {
		t.Fatalf("PriceAsOf = %q, want %q", got, want)
	}
	if q.DataType != rpc.MarketDataFrozen {
		t.Fatalf("DataType = %q, want frozen for stale selected price", q.DataType)
	}
}

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load location %q: %v", name, err)
	}
	return loc
}

// fakeConnector is the subscription manager's quote seam with one session
// that is always current (fakeSession); the manager's own session handling
// is proven against the fake TWS elsewhere.
type fakeConnector struct {
	mu             sync.Mutex
	cache          map[string]*broker.Quote
	subscribed     map[string]int
	contracts      map[string]broker.Instrument
	unsubscribed   map[string]int
	subscribeError error

	subscribeDelay time.Duration
}

// fakeSession is the one binding a fake seam issues; a zero binding is never
// current by the seam's contract, so fakes issue this one.
var fakeSession = broker.SessionBinding{Kind: broker.KindIBKR, Generation: 1, Epoch: 1}

func newFakeConnector() *fakeConnector {
	return &fakeConnector{
		cache:        map[string]*broker.Quote{},
		subscribed:   map[string]int{},
		contracts:    map[string]broker.Instrument{},
		unsubscribed: map[string]int{},
	}
}

func (f *fakeConnector) Key(in broker.Instrument) string {
	return ibkrlib.MarketDataKeyForContract(brokerIBKR.Contract(in))
}

func (f *fakeConnector) Current(b broker.SessionBinding) bool { return b == fakeSession }

func (f *fakeConnector) SubscribeSymbol(ctx context.Context, symbol string, _ []string) (string, broker.SessionBinding, error) {
	if err := f.awaitSubscription(ctx); err != nil {
		return "", fakeSession, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribed[symbol]++
	return symbol, fakeSession, nil
}

func (f *fakeConnector) Subscribe(ctx context.Context, in broker.Instrument, _ []string) (string, broker.SessionBinding, error) {
	if err := f.awaitSubscription(ctx); err != nil {
		return "", fakeSession, err
	}
	key := f.Key(in)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribed[key]++
	f.contracts[key] = in
	return key, fakeSession, nil
}

func (f *fakeConnector) Load() (broker.Load, bool) { return broker.Load{}, false }

func (f *fakeConnector) awaitSubscription(ctx context.Context) error {
	if f.subscribeError != nil {
		return f.subscribeError
	}
	if f.subscribeDelay <= 0 {
		return nil
	}
	select {
	case <-time.After(f.subscribeDelay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeConnector) Unsubscribe(_ context.Context, symbol string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unsubscribed[symbol]++
	return nil
}

func (f *fakeConnector) UnsubscribeForSession(ctx context.Context, b broker.SessionBinding, symbol string) error {
	if b != fakeSession {
		return nil
	}
	return f.Unsubscribe(ctx, symbol)
}

func (f *fakeConnector) Snapshot() map[string]*broker.Quote {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]*broker.Quote, len(f.cache))
	for k, v := range f.cache {
		copy := *v
		out[k] = &copy
	}
	return out
}

func (f *fakeConnector) putTick(symbol string, bid, ask, last float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cache[symbol] = &broker.Quote{Bid: bid, Ask: ask, Last: last}
}

func (f *fakeConnector) subCount(symbol string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subscribed[symbol]
}

type testManager struct {
	*subManager
	gatewayUp *atomic.Bool
}

func newTestManager(fake *fakeConnector) *testManager {
	gatewayUp := &atomic.Bool{}
	gatewayUp.Store(true)
	m := &subManager{
		subs:     map[string]*subEntry{},
		coalesce: 5 * time.Millisecond,
		connector: func() marketQuotes {
			if !gatewayUp.Load() {
				return nil
			}
			return fake
		},
	}
	return &testManager{subManager: m, gatewayUp: gatewayUp}
}

func TestFanoutSharesIBKRLine(t *testing.T) {
	t.Parallel()
	fake := newFakeConnector()
	m := newTestManager(fake)
	defer m.Close()

	a := subscribeTest(t, m, "AAPL")
	b := subscribeTest(t, m, "AAPL")

	if got := fake.subCount("AAPL"); got != 1 {
		t.Fatalf("SubscribeMarketData called %d times, want 1 (refcount must collapse)", got)
	}
	if got := m.activeCount(); got != 1 {
		t.Fatalf("activeCount: got %d, want 1", got)
	}

	fake.putTick("AAPL", 100.0, 100.05, 100.02)
	fA := receiveFrame(t, a, 200*time.Millisecond)
	fB := receiveFrame(t, b, 200*time.Millisecond)
	if *fA.Bid != *fB.Bid || *fA.Ask != *fB.Ask || *fA.Last != *fB.Last {
		t.Errorf("subscribers got different frames: A=%+v B=%+v", fA, fB)
	}
}

func TestGatewayLostEmitsTerminalFrame(t *testing.T) {
	t.Parallel()
	fake := newFakeConnector()
	m := newTestManager(fake)
	defer m.Close()

	frames := subscribeTest(t, m, "AAPL")

	fake.putTick("AAPL", 100.0, 100.1, 100.05)
	receiveFrame(t, frames, 200*time.Millisecond)

	m.gatewayUp.Store(false)

	terminal := receiveFrame(t, frames, 200*time.Millisecond)
	if terminal.Error == nil {
		t.Fatalf("expected terminal error frame, got %+v", terminal)
	}
	if terminal.Error.Code != rpc.FrameErrGatewayLost {
		t.Errorf("error code: got %q, want %q", terminal.Error.Code, rpc.FrameErrGatewayLost)
	}

	select {
	case _, ok := <-frames:
		if ok {
			t.Errorf("frame channel should be closed after gateway_lost")
		}
	case <-time.After(200 * time.Millisecond):
		t.Errorf("frame channel did not close after gateway_lost")
	}
}

func subscribeTest(t *testing.T, manager *testManager, symbol string) <-chan rpc.Frame {
	t.Helper()
	frames, release, err := manager.Subscribe(context.Background(), symbol)
	if err != nil {
		t.Fatalf("Subscribe %s: %v", symbol, err)
	}
	t.Cleanup(release)
	return frames
}

func receiveFrame(t *testing.T, ch <-chan rpc.Frame, timeout time.Duration) rpc.Frame {
	t.Helper()
	select {
	case f, ok := <-ch:
		if !ok {
			t.Fatalf("frame channel closed prematurely")
		}
		return f
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for frame after %s", timeout)
		return rpc.Frame{}
	}
}
