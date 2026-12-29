// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"syscall"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/optionchain"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/futu"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func (s *Server) openSocket() error {
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o700); err != nil {
		return fmt.Errorf("mkdir socket dir: %w", err)
	}
	// We hold the instance flock; any peer holding the socket is by
	// definition stale (its lock would be released). Dial-probe first to
	// distinguish "stale file from a crashed predecessor" (safe to remove)
	// from "live peer that beat us to flock acquisition" (impossible, but
	// surface clearly if it ever happens).
	if fi, err := os.Stat(s.socketPath); err == nil && fi.Mode()&os.ModeSocket != 0 {
		if c, err := net.DialTimeout("unix", s.socketPath, 200*time.Millisecond); err == nil {
			_ = c.Close()
			return fmt.Errorf("socket %s already serving despite holding lock; refusing to evict", s.socketPath)
		}
		if err := os.Remove(s.socketPath); err != nil {
			return fmt.Errorf("remove stale socket: %w", err)
		}
	}
	l, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen unix: %w", err)
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = l.Close()
		_ = os.Remove(s.socketPath)
		return fmt.Errorf("chmod socket: %w", err)
	}
	s.listener = l
	return nil
}

// acceptLoop runs against a stable listener reference captured at Start
// time. Mutating s.listener (closeListener / Stop) only affects future
// Start calls; the live loop sees Accept return net.ErrClosed once that
// listener is closed and exits.
func (s *Server) acceptLoop(ctx context.Context, l net.Listener) {
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if ctx.Err() != nil {
				return
			}
			s.logger.Warnf("accept: %v", err)
			continue
		}
		s.bumpActive(+1)
		go func() {
			defer s.bumpActive(-1)
			s.serveConn(ctx, conn)
		}()
	}
}

func (s *Server) serveConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()

	r := bufio.NewReaderSize(conn, 64<<10)
	enc := json.NewEncoder(conn)
	for {
		line, err := readBoundedLine(r, maxFrameBytes)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) {
				return
			}
			if errors.Is(err, errFrameTooLarge) {
				// Frame too big to dispatch and we may be mid-frame
				// (no newline seen) — drop the connection after a
				// classified error so a buggy client gets a clear
				// signal instead of a silent close.
				_ = enc.Encode(rpc.Response{ID: "", Ok: false, Error: &rpc.Error{Code: rpc.CodeBadRequest, Message: err.Error()}})
				return
			}
			s.logger.Debugf("conn read: %v", err)
			return
		}
		var req rpc.Request
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpc.Response{ID: "", Ok: false, Error: &rpc.Error{Code: rpc.CodeBadRequest, Message: err.Error()}})
			continue
		}
		if req.Method == rpc.MethodDisplaySubscribe {
			s.handleDisplaySubscribe(connCtx, &req, conn, r)
			return
		}
		if req.Method == rpc.MethodRevisionsSubscribe {
			s.handleRevisionsSubscribe(connCtx, &req, conn, r)
			return
		}
		reqCtx, stop := connCtx, func() {}
		if cancelOnPeerCloseMethods[req.Method] {
			reqCtx, stop = cancelOnPeerClose(connCtx, conn, r)
		}
		terminal := s.dispatch(reqCtx, &req, enc, r)
		stop()
		if terminal {
			return
		}
	}
}

// readBoundedLine reads from r up to and including the next '\n', returning
// the line bytes including the trailing newline. Returns errFrameTooLarge
// if no newline appears within maxBytes — the caller should treat this as
// terminal and close the connection (mid-frame state is unrecoverable
// without an out-of-band resync token, which the protocol does not have).
//
// Uses bufio.ReadSlice in a loop so the per-iteration allocation stays
// bounded by bufio's internal buffer; the accumulated len(buf) check
// short-circuits before append can grow without bound.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) > maxBytes {
			return nil, errFrameTooLarge
		}
		buf = append(buf, chunk...)
		if err == nil {
			return buf, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// Got a partial chunk that filled bufio's internal buffer
			// without finding '\n'; keep reading.
			continue
		}
		return buf, err
	}
}

// recoverHandler is the defer target the dispatcher uses to convert a
// handler panic into an internal_error response on the *same* JSON-RPC id
// instead of letting it unwind through serveConn and kill the listener
// goroutine. The stack trace lands in the daemon log so the panic is
// debuggable; the misbehaving client gets a classified error and the
// other connected clients keep working.
func recoverHandler(logger *Logger, enc *json.Encoder, req *rpc.Request) {
	rec := recover()
	if rec == nil {
		return
	}
	method := ""
	id := ""
	if req != nil {
		method = req.Method
		id = req.ID
	}
	logger.Errorf("panic in handler method=%s id=%s: %v\n%s", method, id, rec, debug.Stack())
	writeError(enc, id, rpc.CodeInternal, fmt.Sprintf("internal panic: %v", rec)+rpc.DefectHint)
}

func (s *Server) dispatch(ctx context.Context, req *rpc.Request, enc *json.Encoder, r *bufio.Reader) (terminal bool) {
	// A handler panic must not unwind through serveConn — that would kill
	// the per-connection goroutine and disconnect *other* clients sharing
	// the listener. Convert to a classified error on the request's id so
	// the panic is debuggable from the log and the misbehaving caller
	// gets a clean error.
	defer recoverHandler(s.logger, enc, req)
	// Per-request deadline. Streaming methods get no deadline (the stream
	// itself owns its lifetime). Unary handlers and adapters read the same RPC
	// timing entry, with each adapter adding explicit response headroom. That
	// lets the daemon return a classified timeout before its caller gives up.
	if _, ok := rpc.LookupMethodTiming(req.Method); !ok {
		writeError(enc, req.ID, rpc.CodeUnknownMethod, "unknown method: "+req.Method)
		return false
	}
	if s.notServedHere(req.Method) {
		writeError(enc, req.ID, rpc.CodeNotApplicable, ibkrOnlyMessage)
		return false
	}
	var cancel context.CancelFunc
	ctx, cancel = requestCtx(ctx, req.Method)
	defer cancel()
	if err := s.resolveRequestInstrument(ctx, req); err != nil {
		writeFailure(enc, req.ID, err)
		return false
	}
	// A field the method's request does not have is refused, never dropped: a
	// misspelt or newer field would otherwise run the request without it. It
	// runs last, on the params the handler reads: a method this broker does not
	// serve says so first, and an instrument has been resolved or refused.
	if err := rpc.CheckParams(req.Method, req.Params); err != nil {
		writeError(enc, req.ID, rpc.CodeBadRequest, "decode params: "+err.Error())
		return false
	}
	switch req.Method {
	case rpc.MethodDisplaySubscribe, rpc.MethodRevisionsSubscribe:
		// serveConn handles this method with the owned socket and write deadlines.
		writeError(enc, req.ID, rpc.CodeInternal, "display stream requires its socket owner")
		return true
	case rpc.MethodQuoteSubscribe:
		s.handleQuoteSubscribe(ctx, req, enc, r)
		return true
	}
	route, ok := s.route(req.Method)
	if !ok {
		writeError(enc, req.ID, rpc.CodeUnknownMethod, "unknown method: "+req.Method)
		return false
	}
	if !s.requests.begin(req.Method) {
		writeError(enc, req.ID, rpc.CodeInternal, "the daemon is stopping; nothing was done")
		return true
	}
	defer s.requests.end(req.Method)
	s.unary(req, enc, func() (any, error) { return route.call(ctx, req) })
	return false
}

// requestCtx returns a derived context with the per-method unary
// deadline applied, plus its cancel func. Streaming methods (deadline
// == 0) pass parent through with a no-op cancel so callers can defer
// uniformly.
func requestCtx(parent context.Context, method string) (context.Context, context.CancelFunc) {
	if d := unaryDeadline(method); d > 0 {
		return context.WithTimeout(parent, d)
	}
	return parent, func() {}
}

// unaryDeadline reads the shared RPC timing authority. Adapters add their own
// explicit headroom to the same entry, so the daemon's classified timeout can
// cross the socket before the caller gives up. Streaming and unknown methods
// have no handler deadline; dispatch rejects unknown methods before this point.
func unaryDeadline(method string) time.Duration {
	timing, ok := rpc.LookupMethodTiming(method)
	if !ok || timing.Lifetime == rpc.MethodLifetimeStreaming {
		return 0
	}
	return timing.DaemonTimeout
}

// unary wraps a handler so result/error envelopes are uniform.
func (s *Server) unary(req *rpc.Request, enc *json.Encoder, fn func() (any, error)) {
	res, err := fn()
	if err != nil {
		writeFailure(enc, req.ID, err)
		return
	}
	buf, err := json.Marshal(s.withInstrumentIDs(res))
	if err != nil {
		writeError(enc, req.ID, rpc.CodeInternal, "marshal result: "+err.Error()+rpc.DefectHint)
		return
	}
	_ = enc.Encode(rpc.Response{ID: req.ID, Ok: true, Result: buf})
	s.noteMethodRevision(req.Method)
}

func writeError(enc *json.Encoder, id, code, message string) {
	_ = enc.Encode(rpc.Response{ID: id, Ok: false, Error: &rpc.Error{Code: code, Message: message}})
}

// writeFailure answers with the error's code and, for a refusal, the reason
// and blockers its gate named.
func writeFailure(enc *json.Encoder, id string, err error) {
	_ = enc.Encode(rpc.Response{ID: id, Ok: false, Error: failureOf(err)})
}

func failureOf(err error) *rpc.Error {
	code, msg := classifyError(err)
	reason, blockers := refusalDetail(code, err)
	return &rpc.Error{Code: code, Message: msg, Reason: reason, Blockers: blockers}
}

func classifyError(err error) (string, string) {
	var bad *rpc.BadRequest
	var settingsConflict *rpc.Error
	var contractTimeout *optionchain.ContractTimeoutError
	var mdAbsent *ibkrlib.MarketDataAbsenceError
	var noQuoteRight *futu.QuoteRightError
	var regimeUnavailable *regimecore.SnapshotCacheUnavailable
	switch {
	case rpc.IsDefect(err):
		// Canary's own fault: the message already ends with the hint.
		return rpc.CodeInternal, err.Error()
	case errors.As(err, &settingsConflict) && slices.Contains([]string{rpc.CodeSettingsConflict, rpc.CodeWatchlistConflict,
		rpc.CodePolicyInvalid, rpc.CodePolicyUnwritable, rpc.CodeConfirmationRequired, rpc.CodeRequestReused}, settingsConflict.Code):
		return settingsConflict.Code, settingsConflict.Message
	case errors.As(err, &regimeUnavailable):
		return rpc.CodeRegimeUnavailable, regimeUnavailable.Error()
	case errors.As(err, &bad):
		return rpc.CodeBadRequest, err.Error()
	case errors.As(err, &contractTimeout):
		return rpc.CodeTimeout, err.Error()
	case errors.As(err, &mdAbsent):
		// Entitlement-absence suppression (recent IBKR 354). Reuses the
		// symbol_inactive wire code — same caller semantics ("this symbol
		// will not produce data right now; do not hot-retry") — while the
		// message carries the precise rejection and retry time.
		return rpc.CodeSymbolInactive, err.Error()
	case errors.As(err, &noQuoteRight):
		// The same meaning as IBKR's entitlement absence; the words name the right.
		return rpc.CodeSymbolInactive, noQuoteRight.Error()
	case errors.Is(err, ibkrlib.ErrSymbolInactive):
		return rpc.CodeSymbolInactive, err.Error()
	case errors.Is(err, ibkrlib.ErrContractNoDefinition):
		// The broker answered that no such contract exists. Same caller
		// semantics as an inactive mark, and deliberately not the timeout
		// below: that branch used to absorb this case because the rejection
		// was invisible and the request ran out its budget instead.
		return rpc.CodeSymbolInactive, err.Error()
	case errors.Is(err, errIBKROnly):
		// Before the sentinel it also answers to: this broker does not serve the read.
		return rpc.CodeNotApplicable, err.Error()
	case errors.Is(err, ibkrlib.ErrIBKRUnavailable):
		return rpc.CodeGatewayUnavailable, err.Error()
	case errors.Is(err, futu.ErrNotConnected), errors.Is(err, futu.ErrSessionEnded), errors.Is(err, futu.ErrNoScope):
		// The session dropped between the daemon's check and the broker's read.
		return rpc.CodeGatewayUnavailable, fmt.Errorf("%w: %w", errOpenDUnavailable, err).Error()
	case errors.Is(err, errStagingRefused):
		return rpc.CodeOrderStagingRefused, err.Error()
	case errors.Is(err, ErrTradingDisabled):
		return rpc.CodeTradingDisabled, err.Error()
	case errors.Is(err, ibkrlib.ErrContractDetailsTimeout):
		return rpc.CodeTimeout, err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return rpc.CodeTimeout, err.Error()
	default:
		return rpc.CodeInternal, err.Error()
	}
}

func (s *Server) bumpActive(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeConns += delta
	s.resetIdleLocked()
}

func (s *Server) resetIdleLocked() {
	if s.idleTimer == nil {
		return
	}
	if s.activeConns > 0 {
		s.idleTimer.Stop()
		return
	}
	s.idleTimer.Reset(s.cfg.Daemon.IdleTimeout.Std())
}

func (s *Server) runIdleWatcher(ctx context.Context) {
	timeout := s.cfg.Daemon.IdleTimeout.Std()
	if timeout <= 0 {
		<-ctx.Done()
		return
	}
	s.mu.Lock()
	s.idleTimer = time.NewTimer(timeout)
	s.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			s.idleTimer.Stop()
			return
		case <-s.idleStop:
			s.idleTimer.Stop()
			return
		case <-s.idleTimer.C:
			s.mu.Lock()
			active := s.activeConns
			s.mu.Unlock()
			if active == 0 && !s.isBusy() {
				s.logger.Infof("Idle timeout reached (%s); shutting down", timeout)
				return
			}
			s.mu.Lock()
			s.idleTimer.Reset(timeout)
			s.mu.Unlock()
		}
	}
}

// backgroundTasks returns the set of daemon-internal long-running
// work: computes that are running or waiting for a scheduled retry, and
// working orders that defer idle exit. Always returns a non-nil slice
// (possibly empty) so consumers can rely on len()==0 to mean idle.
//
// This is the single source of truth for "what background work is in
// flight." Three callers ride it: isBusy() (idle-watcher gate),
// handleStatusHealth (wire-emitted BackgroundTasks list), and the
// regime partial-envelope path (names the contending task in the
// ErrorMessage). Adding a new long-running task means adding one
// clause here; the three caller surfaces stay coherent automatically.
//
// Distinct from activeConns: those track open client sockets, but the
// engine-style background tasks run without any client connection held
// open. The breadth bootstrap can span multiple retry waits while
// IBKR's contract-details bucket refills, and gamma compute runs for
// minutes — both can outlive a CLI invocation that triggered them.
func (s *Server) backgroundTasks() []rpc.BackgroundTaskStatus {
	tasks := []rpc.BackgroundTaskStatus{}
	if s.marketCaches.marketTapeCollecting.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "market-tape", Status: "archiving"})
	}
	if s.marketCaches.chainRecorder.running.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "chain-recorder", Status: "recording"})
	}
	if s.breadthLane.breadth != nil && s.breadthLane.breadth.IsBusy() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "breadth-spx", Status: "computing"})
	}
	if s.gamma != nil && s.gamma.IsComputing() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "gamma-zero", Status: "computing"})
	}
	if s.regime.regimePrewarming.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "regime-prewarm", Status: "computing"})
	}
	if s.regime.regimeSnapshots != nil && s.regime.regimeSnapshots.Refreshing() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "regime-refresh", Status: "computing"})
	}
	if s.flex.flexFetch.Busy() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "flex-report", Status: "checking"})
	}
	if s.edge.edgeBusy.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "canary-edge", Status: "backfilling"})
	}
	if s.edge.scorecardBusy.Load() {
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "canary-scorecard", Status: "scoring"})
	}
	if scoped, total, err := s.openBrokerOrderCounts(); err != nil && !errors.Is(err, errOrderJournalAbsent) {
		// A configured journal that cannot be read is unknown order
		// authority, not zero: broker-side protective orders may still be
		// working, so idle exit stays deferred and the degradation is
		// visible in status instead of reading as a clean empty book. The
		// cost — a daemon that cannot idle-exit while its state directory
		// is broken — is the visible failure; going dark on fills would be
		// the silent one. A daemon with no order journal at all
		// (ErrTradingDisabled) has no broker-write capability to go dark
		// on and keeps its normal idle exit.
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "open-orders", Status: "journal unreadable; count unknown, idle exit deferred"})
	} else if err == nil && total > 0 {
		// A daemon that idle-exits while protective stops are working goes
		// dark on fills, cancels, and the order journal exactly when they
		// matter; stay up while any non-terminal order is on the books —
		// including other-scope rows. The status string leads with the
		// current-scope count so it agrees with the orders tab, and
		// discloses the off-scope remainder instead of silently differing.
		status := fmt.Sprintf("%d working", scoped)
		if rest := total - scoped; rest > 0 {
			status = fmt.Sprintf("%d working (+%d other scope)", scoped, rest)
		}
		tasks = append(tasks, rpc.BackgroundTaskStatus{Name: "open-orders", Status: status})
	}
	return tasks
}

// openBrokerOrderCounts reports non-terminal journaled orders: scoped counts
// only the connected account/mode (what the orders tab shows), total spans
// all scopes (what idle shutdown must respect). A journal read error is
// returned as such — never flattened to zero counts.
func (s *Server) openBrokerOrderCounts() (scoped, total int, err error) {
	views, _, err := s.orderHealthSnapshot()
	if err != nil {
		return 0, 0, err
	}
	scope := s.currentBrokerStateScope()
	for _, v := range views {
		if !v.Open {
			continue
		}
		total++
		if orderbook.ViewInScope(v, scope) {
			scoped++
		}
	}
	return scoped, total, nil
}

// isBusy reports whether the daemon has daemon-internal background work
// that should defer idle shutdown. Derived from backgroundTasks() so
// the idle watcher and the status surface never disagree about what's
// running.
func (s *Server) isBusy() bool {
	return len(s.backgroundTasks()) > 0
}
