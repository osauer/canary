// Package daemon is a synthetic stand-in for Canary's daemon: one route per
// way a handler can, or cannot, reach the IBKR connector.
package daemon

import (
	"slices"
	"sync"

	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/ibkr"
)

type conn struct {
	account string
	wire    *ibkr.Connection
}

// Server holds the connector the way Canary's daemon does.
type Server struct {
	connector *conn
	opend     *int
	work      work
	hook      func() // set by New
	nested    func() // set by New
	pending   func() // set by later
}

// New sets the function fields: no handler makes these values.
func New() *Server {
	s := &Server{}
	s.hook = func() { _ = s.connector }
	read := func() { _ = s.connector }
	s.nested = func() { func() { read() }() }
	return s
}

// work is a shared runner, as the daemon's background work is: it calls the
// job it is handed inside a closure of its own.
type work struct{ wg sync.WaitGroup }

func (w *work) start(job func()) {
	w.wg.Go(func() {
		defer w.wg.Wait()
		job()
	})
}

// relay hands its own parameter on to the runner.
func (w *work) relay(job func()) { w.start(job) }

// runHook is a second runner, which only handleHook uses.
func runHook(job func()) { job() }

// later keeps a closure over its parameter for another route to run.
func (s *Server) later(job func()) { s.pending = func() { job() } }

type route struct {
	call       func() (any, error)
	capability string
}

func serve[P, R any](_ api.Method[P, R], capability string, h func() (R, error)) route {
	return route{func() (any, error) { return h() }, capability}
}

func (s *Server) routeTable() map[string]route {
	return map[string]route{
		api.Clean.Name:    serve(api.Clean, "status", s.handleClean),
		api.Direct.Name:   serve(api.Direct, "positions", s.handleDirect),
		api.Callback.Name: serve(api.Callback, "positions", s.handleCallback),
		api.Seamed.Name:   serve(api.Seamed, "positions", s.handleSeamed),
		api.Order.Name:    serve(api.Order, "orders", s.handleOrder),
		api.Lookup.Name:   serve(api.Lookup, "status", s.handleLookup),
		api.Send.Name:     serve(api.Send, "positions", s.handleSend),

		api.RunRead.Name:    serve(api.RunRead, "positions", s.handleRunRead),
		api.RunClean.Name:   serve(api.RunClean, "positions", s.handleRunClean),
		api.RelayRead.Name:  serve(api.RelayRead, "positions", s.handleRelayRead),
		api.RelayClean.Name: serve(api.RelayClean, "positions", s.handleRelayClean),
		api.Hook.Name:       serve(api.Hook, "positions", s.handleHook),
		api.Later.Name:      serve(api.Later, "positions", s.handleLater),
		api.Flush.Name:      serve(api.Flush, "positions", s.handleFlush),
		api.Nested.Name:     serve(api.Nested, "positions", s.handleNested),
	}
}

// Four routes share one runner. Two hand it a job that reads the connector,
// two a job that does not.
func (s *Server) handleRunRead() (int, error) {
	s.work.start(func() { _ = s.connector })
	return 1, nil
}

func (s *Server) handleRunClean() (int, error) {
	s.work.start(func() {})
	return 1, nil
}

func (s *Server) handleRelayRead() (int, error) {
	s.work.relay(s.readJob)
	return 1, nil
}

func (s *Server) handleRelayClean() (int, error) {
	s.work.relay(s.cleanJob)
	return 1, nil
}

func (s *Server) readJob() { _ = s.connector }

func (s *Server) cleanJob() {}

// handleHook hands a runner a job it did not make.
func (s *Server) handleHook() (int, error) {
	runHook(s.hook)
	return 1, nil
}

// handleLater leaves a job behind that handleFlush runs.
func (s *Server) handleLater() (int, error) {
	s.later(s.readJob)
	return 1, nil
}

func (s *Server) handleFlush() (int, error) {
	if s.pending != nil {
		s.pending()
	}
	return 1, nil
}

// handleNested runs a closure whose own callback was made by New.
func (s *Server) handleNested() (int, error) {
	s.nested()
	return 1, nil
}

// handleLookup builds the route table, as the coverage lookup does, and runs
// none of its handlers.
func (s *Server) handleLookup() (int, error) { return len(s.routeTable()), nil }

func (s *Server) handleClean() (int, error) { return 1, nil }

func (s *Server) handleDirect() (int, error) {
	if s.gatewayConnector() == nil {
		return 0, nil
	}
	return 1, nil
}

// handleCallback reads the connector only inside a function the standard
// library calls back.
func (s *Server) handleCallback() (int, error) {
	xs := []int{2, 1}
	slices.SortFunc(xs, func(a, b int) int {
		if s.connector != nil {
			return a - b
		}
		return b - a
	})
	return xs[0], nil
}

// handleSeamed reads through the seam: the reads, and the session seam that
// answers ready or not without arming a reconnect.
func (s *Server) handleSeamed() (int, error) {
	if s.brokerReads() == nil || s.brokerSession() == nil {
		return 0, nil
	}
	return 1, nil
}

func (s *Server) handleOrder() (int, error) {
	c := s.gatewayConnector()
	if c == nil {
		return 0, nil
	}
	// The write path's wire guard re-reads the connector before the frame.
	guard := func() error {
		if s.gatewayConnector() == nil {
			return nil
		}
		return nil
	}
	return 1, c.wire.SendGuarded(guard)
}

// handleSend sends a frame through the seam with no guard of its own; the
// connector's guard call is the write path's callback, not this route's read.
func (s *Server) handleSend() (int, error) {
	c := s.brokerReads()
	if c == nil {
		return 0, nil
	}
	return 1, c.wire.Send()
}

func (s *Server) gatewayConnector() *conn {
	if s.connector == nil {
		s.triggerReconnect()
	}
	return s.connector
}

func (s *Server) brokerReads() *conn { return s.adapterFor(s.gatewayConnector()) }

func (s *Server) brokerSession() *conn { return s.adapterFor(s.connector) }

func (s *Server) adapterFor(c *conn) *conn { return c }

func (s *Server) triggerReconnect() { s.connector = &conn{} }

type ibkrScope struct{ s *Server }

func (i ibkrScope) Scope() string { return i.s.connector.account }

var _ = ibkrScope{}.Scope
