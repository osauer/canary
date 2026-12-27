// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

const maxRevisionSubscribers = 8

// revisionBookPause is the least time between two book comparisons a moving
// display causes. The display changes with every broker message, and one
// comparison copies the book and reads the order journal.
const revisionBookPause = 250 * time.Millisecond

type revisionRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}
}

type revisionRuntime struct {
	mu       sync.Mutex
	stopping bool
	runs     map[*revisionRun]struct{}
	surfaces map[string]uint64
}

var trackedRevisionSurfaces = []string{
	"account",
	"positions",
	"orders",
	"proposals",
	"opportunities",
	"rules",
	"brief",
	"watchlist",
	"policy",
}

func (s *Server) ensureRevisionMapLocked() {
	if s.revisions.surfaces != nil {
		return
	}
	s.revisions.surfaces = make(map[string]uint64, len(trackedRevisionSurfaces))
	for _, name := range trackedRevisionSurfaces {
		s.revisions.surfaces[name] = 1
	}
}

func (s *Server) snapshotRevisions() map[string]uint64 {
	s.revisions.mu.Lock()
	defer s.revisions.mu.Unlock()
	s.ensureRevisionMapLocked()
	return maps.Clone(s.revisions.surfaces)
}

func (s *Server) noteSurfaceRevision(names ...string) {
	if len(names) == 0 {
		return
	}
	s.revisions.mu.Lock()
	s.ensureRevisionMapLocked()
	changed := false
	for _, name := range names {
		if _, ok := s.revisions.surfaces[name]; ok {
			s.revisions.surfaces[name]++
			changed = true
		}
	}
	if changed {
		for run := range s.revisions.runs {
			select {
			case run.wake <- struct{}{}:
			default:
			}
		}
	}
	s.revisions.mu.Unlock()
}

// noteMethodRevision bumps the surfaces affected by a successful daemon mutation.
// Read-only methods bump nothing.
func (s *Server) noteMethodRevision(method string) {
	switch method {
	case rpc.MethodOrderPlace, rpc.MethodOrderModify, rpc.MethodOrderCancel,
		rpc.MethodOrderTWSCancel, rpc.MethodOrderTWSModify, rpc.MethodOrderStage,
		rpc.MethodStagingSet, rpc.MethodStagingClear,
		rpc.MethodDeskExecutionSubmit,
		rpc.MethodTradeProposalsSubmit, rpc.MethodTradeProposalsSubmitBundle,
		rpc.MethodTradeProposalsReduceSubmit, rpc.MethodTradeProposalsReducePortfolioSubmit,
		rpc.MethodTradeProposalsQueueArm, rpc.MethodTradeProposalsQueueCancel,
		rpc.MethodTradeProposalsRequestStop,
		rpc.MethodOpportunitiesSubmitExercise, rpc.MethodOpportunitiesReconcileExercise:
		s.noteSurfaceRevision("orders", "positions", "account", "proposals", "opportunities", "rules", "brief")
	case rpc.MethodTradeProposalsRefresh, rpc.MethodTradeProposalsIgnore,
		rpc.MethodTradeProposalsVeto, rpc.MethodTradeProposalsVetoWindow:
		s.noteSurfaceRevision("proposals", "brief")
	case rpc.MethodOpportunitiesRefresh, rpc.MethodOpportunitiesIgnore:
		s.noteSurfaceRevision("opportunities", "brief")
	case rpc.MethodWatchlistReplace, rpc.MethodWatchlistAdd, rpc.MethodWatchlistRemove:
		s.noteSurfaceRevision("watchlist", "opportunities")
		s.wakeDisplaysForWatchlist()
	case rpc.MethodHoldingLocksReplace:
		s.noteSurfaceRevision("positions", "proposals")
	case rpc.MethodCashPolicyApply, rpc.MethodCashSweepPrioritySet, rpc.MethodSettingsUpdate,
		rpc.MethodRiskPolicyCapitalEvent, rpc.MethodRiskPolicyOverride,
		rpc.MethodRiskPolicyResetDrawdown, rpc.MethodRiskPolicyCorrectPeak,
		rpc.MethodReconDismiss, rpc.MethodDeskAuthorityConfirm, rpc.MethodDeskAuthorityControl,
		rpc.MethodDeskOverrideConfirm:
		s.noteSurfaceRevision("policy", "rules", "brief", "proposals")
	}
}

func (s *Server) stopRevisions() {
	s.revisions.mu.Lock()
	s.revisions.stopping = true
	runs := make([]*revisionRun, 0, len(s.revisions.runs))
	for run := range s.revisions.runs {
		run.cancel()
		runs = append(runs, run)
	}
	s.revisions.mu.Unlock()
	for _, run := range runs {
		<-run.done
	}
}

func (s *Server) handleRevisionsSubscribe(parent context.Context, req *rpc.Request, conn net.Conn, r *bufio.Reader) {
	enc := json.NewEncoder(conn)
	defer recoverHandler(s.logger, enc, req)
	if err := rpc.CheckParams(req.Method, req.Params); err != nil {
		writeError(enc, req.ID, rpc.CodeBadRequest, "decode params: "+err.Error())
		return
	}
	ctx, cancel := context.WithCancel(parent)
	run := &revisionRun{
		cancel: cancel,
		done:   make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}
	s.revisions.mu.Lock()
	if s.revisions.stopping || len(s.revisions.runs) >= maxRevisionSubscribers {
		s.revisions.mu.Unlock()
		cancel()
		writeError(enc, req.ID, rpc.CodeBadRequest, "revision reader limit or shutdown")
		return
	}
	s.ensureRevisionMapLocked()
	if s.revisions.runs == nil {
		s.revisions.runs = map[*revisionRun]struct{}{}
	}
	s.revisions.runs[run] = struct{}{}
	s.revisions.mu.Unlock()
	defer func() {
		s.revisions.mu.Lock()
		delete(s.revisions.runs, run)
		close(run.done)
		s.revisions.mu.Unlock()
	}()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	eof := make(chan struct{})
	go func() {
		defer close(eof)
		_, _ = r.ReadByte()
		cancel()
	}()
	defer func() {
		cancel()
		stop()
		_ = conn.Close()
		<-eof
	}()

	var random [16]byte
	_, _ = rand.Read(random[:])
	generation := hex.EncodeToString(random[:])
	sequence := uint64(0)
	book := s.currentBookRevision()
	var lastSent map[string]uint64
	var lastScope rpc.AccountDataScope

	emit := func(current map[string]uint64, changed []string, scope rpc.AccountDataScope) bool {
		sequence++
		frame := rpc.SurfaceRevisionFrame{
			Version:    1,
			Generation: generation,
			Sequence:   sequence,
			Scope:      scope,
			Surfaces:   current,
			Changed:    changed,
			EmittedAt:  time.Now().UTC(),
		}
		raw, err := json.Marshal(frame)
		if err != nil {
			return false
		}
		if conn.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil {
			return false
		}
		return enc.Encode(rpc.Response{ID: req.ID, Ok: true, Stream: true, Frame: raw}) == nil
	}

	initial := s.snapshotRevisions()
	initialScope := s.currentRevisionScope()
	if !emit(initial, nil, initialScope) {
		return
	}
	lastSent = initial
	lastScope = initialScope

	probe := time.NewTicker(2 * time.Second)
	defer probe.Stop()

	for ctx.Err() == nil {
		var displayChanged <-chan struct{}
		if c := s.gatewayConnector(); c != nil {
			displayChanged = c.DisplayChanges()
		}
		select {
		case <-ctx.Done():
			return
		case <-run.wake:
		case <-displayChanged:
			pause := time.NewTimer(revisionBookPause)
			select {
			case <-ctx.Done():
				pause.Stop()
				return
			case <-pause.C:
			}
			next := s.currentBookRevision()
			changed := next.changedSince(book)
			if len(changed) == 0 {
				continue
			}
			book = next
			s.noteSurfaceRevision(changed...)
		case <-probe.C:
			next := s.currentBookRevision()
			s.noteSurfaceRevision(next.changedSince(book)...)
			book = next
		}

		// Coalesce rapid multi-surface bursts into one invalidation frame.
		timer := time.NewTimer(75 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		select {
		case <-run.wake:
		default:
		}

		current := s.snapshotRevisions()
		scope := s.currentRevisionScope()
		var changed []string
		for _, name := range trackedRevisionSurfaces {
			if current[name] != lastSent[name] {
				changed = append(changed, name)
			}
		}
		if len(changed) == 0 && scope == lastScope {
			continue
		}
		if !emit(current, changed, scope) {
			return
		}
		lastSent = current
		lastScope = scope
	}
}

func (s *Server) currentRevisionScope() rpc.AccountDataScope {
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return rpc.AccountDataScope{}
	}
	return accountDataScope(scope)
}

// bookRevision is what revisions.subscribe compares to tell which surfaces
// changed without a method call saying so.
type bookRevision struct {
	// book hashes the inventory and the open-order state, not quotes, so a
	// market-data tick is no change.
	book string
	// proposalsAsOf moves with every refresh of the proposal engine, about
	// twice a minute whether or not the book moved.
	proposalsAsOf time.Time
	briefCounts   briefProposalCounts
}

// briefProposalCounts is what the brief states of the proposals
// (briefReadyProposals). The served counts also carry money sums behind
// pointers, which every refresh allocates anew, so they never compare equal.
type briefProposalCounts struct{ total, actionable, covered, queued int }

// changedSince names the surfaces that differ from prev. A proposal refresh is
// news to readers of the proposals; the brief states only their counts.
func (b bookRevision) changedSince(prev bookRevision) []string {
	switch {
	case b.book != prev.book:
		return []string{"account", "positions", "orders", "proposals", "rules", "brief"}
	case b.briefCounts != prev.briefCounts:
		return []string{"proposals", "brief"}
	case !b.proposalsAsOf.Equal(prev.proposalsAsOf):
		return []string{"proposals"}
	}
	return nil
}

func (s *Server) currentBookRevision() bookRevision {
	out := bookRevision{book: s.currentBookDigest()}
	if e := s.engines.tradeProposals; e != nil {
		out.proposalsAsOf, out.briefCounts = e.servedRevision()
	}
	return out
}

func (s *Server) currentBookDigest() string {
	if hook := s.testSeams.revisionBookCheckForTest; hook != nil {
		hook()
	}
	h := sha256.New()
	scope := s.currentRevisionScope()
	_, _ = h.Write([]byte(scope.Broker + "|" + scope.AccountID + "|" + scope.AccountMode + "\n"))
	if c := s.gatewayConnector(); c != nil {
		if snap, ok := c.CaptureDisplay(); ok {
			rows := append([]*ibkr.RawPosition(nil), snap.Positions...)
			slices.SortFunc(rows, func(a, b *ibkr.RawPosition) int {
				if a.Contract.ConID != b.Contract.ConID {
					return a.Contract.ConID - b.Contract.ConID
				}
				return strings.Compare(a.Contract.Symbol, b.Contract.Symbol)
			})
			for _, p := range rows {
				if p.Account != snap.Health.Account {
					continue
				}
				raw, _ := json.Marshal(struct {
					Account string
					ConID   int
					Symbol  string
					Pos     float64
					AvgCost float64
				}{p.Account, p.Contract.ConID, p.Contract.Symbol, p.Position, p.AverageCost})
				_, _ = h.Write(raw)
			}
		}
	}
	if s.orders.orderJournal != nil {
		if views, err := s.loadOrderViewList(); err == nil {
			for _, v := range views {
				raw, _ := json.Marshal(struct {
					OrderID int
					PermID  int
					Status  string
					Open    bool
					Filled  float64
					Rem     float64
					Lmt     float64
					Stop    float64
				}{v.ReservedOrderID, v.PermID, v.Status, v.Open, v.Filled, v.Remaining, v.LimitPrice, v.FixedStopPrice})
				_, _ = h.Write(raw)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
