// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/daemon/alertshadow"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	orderHistoryDefaultLookback  = 7 * 24 * time.Hour
	orderHistoryDefaultLimit     = 50
	orderHistoryMaxLimit         = 500
	orderHistoryDefaultEvents    = 20
	orderHistoryMaxEvents        = 200
	portfolioStreamReceiptMaxAge = 5 * time.Minute
)

type orderIntegrityEvaluation struct {
	AsOf   time.Time
	Status string
	// StatusArm names the first condition that forced an unavailable Status,
	// for transition logging only; it never reaches a wire contract.
	StatusArm             string
	EvidenceAsOf          time.Time
	Scope                 stateio.BrokerScope
	Orders                []rpc.OrderView
	connector             *ibkrlib.Connector
	connectorEpoch        uint64
	brokerEvidence        ibkrlib.BrokerEvidenceBinding
	orderJournal          *orderJournalStore
	orderAuthorityHeadSeq int64
}

type orderIntegrityCachedPositionsRead func(context.Context) ([]*ibkrlib.RawPosition, ibkrlib.PortfolioStreamHealth, error)

func (s *Server) handleOrdersOpen(ctx context.Context, req *rpc.Request) (*rpc.OrdersOpenResult, error) {
	var p rpc.OrdersOpenParams
	if err := decodeFor(api.OrdersOpen, req.Params, &p); err != nil {
		return nil, err
	}
	views, eventsByKey, integrity, err := s.loadOrderViewsReconciledWithHealth(ctx)
	if err != nil {
		return nil, err
	}
	scope := integrity.Scope
	out := make([]rpc.OrderView, 0, len(views))
	for _, v := range views {
		if !orderViewMatchesBrokerScope(v, scope) {
			continue
		}
		if v.Open {
			out = append(out, v)
		}
	}
	sortOrderViews(out)
	s.attachTrailStops(ctx, out, scope)
	result := &rpc.OrdersOpenResult{
		Orders:             out,
		AsOf:               s.orderNow(),
		Account:            scope.Account,
		Mode:               scope.Mode,
		LastLocalEventAt:   latestScopedOrderEventAt(views, eventsByKey, scope),
		NotBrokerStatement: s.orderHistoryNotBrokerStatement(),
		Limitations:        orderHistoryLimitations(),
	}
	result.Untracked, result.UntrackedStatus, result.UntrackedAsOf = s.untrackedBrokerOrders(ctx, views, scope)
	result.UntrackedControl = s.twsOrderControlAvailability(scope.Mode).Status
	integrity.Orders = append([]rpc.OrderView(nil), out...)
	s.observeOrderIntegrityAlertShadow(ctx, integrity)
	return result, nil
}

func (s *Server) handleOrdersHistory(_ context.Context, req *rpc.Request) (*rpc.OrdersHistoryResult, error) {
	var p rpc.OrdersHistoryParams
	if err := decodeFor(api.OrdersHistory, req.Params, &p); err != nil {
		return nil, err
	}
	now := s.orderNow()
	since, until, err := orderHistoryRange(p, now)
	if err != nil {
		return nil, err
	}
	limit, err := orderHistoryLimit(p.Limit)
	if err != nil {
		return nil, err
	}
	eventLimit, err := orderHistoryEventLimit(p.EventLimit)
	if err != nil {
		return nil, err
	}
	scope := s.currentBrokerStateScope()
	journalEvents, err := s.loadScopedOrderHistoryEvents(since, until, scope)
	if err != nil {
		return nil, err
	}
	views := buildOrderViews(journalEvents)
	eventsByKey := buildOrderEventsByKey(journalEvents)
	inferDayOrderExpiry(views, eventsByKey, now)
	rows := make([]rpc.OrdersHistoryRow, 0, len(views))
	for _, view := range views {
		if !orderViewMatchesBrokerScope(view, scope) {
			continue
		}
		events := eventsByKey[orderViewKey(view)]
		if len(events) == 0 {
			continue
		}
		totalEvents := len(events)
		events, eventsTruncated := limitOrderHistoryEvents(events, eventLimit)
		rows = append(rows, rpc.OrdersHistoryRow{
			Order:            view,
			Events:           events,
			EventsCount:      len(events),
			TotalEventsCount: totalEvents,
			EventsTruncated:  eventsTruncated,
		})
	}
	sortOrderHistoryRows(rows)
	totalCount := len(rows)
	truncated := false
	if len(rows) > limit {
		rows = rows[:limit]
		truncated = true
	}
	eventsCount := 0
	totalEventsCount := 0
	eventsTruncated := false
	for _, row := range rows {
		eventsCount += row.EventsCount
		totalEventsCount += row.TotalEventsCount
		eventsTruncated = eventsTruncated || row.EventsTruncated
	}
	return &rpc.OrdersHistoryResult{
		Orders:             rows,
		AsOf:               now,
		Since:              since,
		Until:              until,
		Account:            scope.Account,
		Mode:               scope.Mode,
		Count:              len(rows),
		TotalCount:         totalCount,
		EventsCount:        eventsCount,
		TotalEventsCount:   totalEventsCount,
		Limit:              limit,
		EventLimit:         eventLimit,
		Truncated:          truncated,
		EventsTruncated:    eventsTruncated,
		NotBrokerStatement: s.orderHistoryNotBrokerStatement(),
		Limitations:        orderHistoryLimitations(),
	}, nil
}

func (s *Server) handleOrderStatus(ctx context.Context, req *rpc.Request) (*rpc.OrderStatusResult, error) {
	var p rpc.OrderStatusParams
	if err := decodeFor(api.OrderStatus, req.Params, &p); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return nil, errBadRequest("order status id is required")
	}
	views, eventsByKey, err := s.loadOrderViewsReconciled(ctx)
	if err != nil {
		return nil, err
	}
	scope := s.currentBrokerStateScope()
	for _, view := range views {
		if view.EntryLink != nil && id == view.PreviewTokenID {
			continue
		}
		if !orderViewMatchesID(view, id) {
			continue
		}
		if !orderViewMatchesBrokerScope(view, scope) {
			continue
		}
		var child *rpc.OrderView
		if view.AttachedStop != nil {
			for _, candidate := range views {
				if candidate.EntryLink != nil && candidate.EntryLink.ParentRef == view.OrderRef && candidate.EntryLink.ParentID == view.ReservedOrderID && candidate.Endpoint == view.Endpoint && candidate.Account == view.Account && candidate.ClientID == view.ClientID && candidate.Mode == view.Mode {
					if child != nil {
						child = nil
						break
					}
					copy := candidate
					child = &copy
				}
			}
		}
		events := append([]rpc.OrderEvent{}, eventsByKey[orderViewKey(view)]...)
		lastLocalEventAt := latestOrderEventAt(events)
		rows := []rpc.OrderView{view}
		if child != nil {
			rows = append(rows, *child)
		}
		s.attachTrailStops(ctx, rows, scope)
		view = rows[0]
		if child != nil {
			*child = rows[1]
		}
		return &rpc.OrderStatusResult{
			Found:              true,
			Order:              view,
			AttachedStop:       child,
			Events:             events,
			AsOf:               s.orderNow(),
			Account:            scope.Account,
			Mode:               scope.Mode,
			LastLocalEventAt:   lastLocalEventAt,
			NotBrokerStatement: s.orderHistoryNotBrokerStatement(),
			Limitations:        orderHistoryLimitations(),
		}, nil
	}
	return &rpc.OrderStatusResult{
		Found:              false,
		AsOf:               s.orderNow(),
		Account:            scope.Account,
		Mode:               scope.Mode,
		LastLocalEventAt:   latestScopedOrderEventAt(views, eventsByKey, scope),
		NotBrokerStatement: s.orderHistoryNotBrokerStatement(),
		Limitations:        orderHistoryLimitations(),
	}, nil
}

func orderHistoryRange(p rpc.OrdersHistoryParams, now time.Time) (time.Time, time.Time, error) {
	now = now.UTC()
	until := now
	if raw := strings.TrimSpace(p.Until); raw != "" {
		parsed, dateOnly, err := parseOrderHistoryTime(raw)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		until = parsed
		if dateOnly {
			until = until.Add(24 * time.Hour)
		}
	}
	since := until.Add(-orderHistoryDefaultLookback)
	if raw := strings.TrimSpace(p.Since); raw != "" {
		parsed, _, err := parseOrderHistoryTime(raw)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		since = parsed
	}
	if !since.Before(until) {
		return time.Time{}, time.Time{}, errBadRequest("orders history: since must be before until")
	}
	return since.UTC(), until.UTC(), nil
}

func parseOrderHistoryTime(raw string) (time.Time, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, errBadRequest("orders history: empty time boundary")
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), false, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, time.UTC); err == nil {
		return t.UTC(), true, nil
	}
	return time.Time{}, false, errBadRequest("orders history: time boundaries must be YYYY-MM-DD or RFC3339")
}

func orderHistoryLimit(limit int) (int, error) {
	if limit == 0 {
		return orderHistoryDefaultLimit, nil
	}
	if limit < 0 || limit > orderHistoryMaxLimit {
		return 0, errBadRequest(fmt.Sprintf("orders history: limit must be between 1 and %d", orderHistoryMaxLimit))
	}
	return limit, nil
}

func orderHistoryEventLimit(limit int) (int, error) {
	if limit == 0 {
		return orderHistoryDefaultEvents, nil
	}
	if limit < 0 || limit > orderHistoryMaxEvents {
		return 0, errBadRequest(fmt.Sprintf("orders history: event_limit must be between 1 and %d", orderHistoryMaxEvents))
	}
	return limit, nil
}

func (s *Server) loadScopedOrderHistoryEvents(since, until time.Time, scope stateio.BrokerScope) ([]orderJournalEvent, error) {
	if s == nil || s.orders.orderJournal == nil {
		return nil, fmt.Errorf("%w: order journal is unavailable", ErrTradingDisabled)
	}
	// daemon.db is the sole authority. The exact Go predicates remain the
	// semantics-defining range/scope filter over event_seq-ordered rows.
	events, err := s.orders.orderJournal.LoadEvents(0)
	if err != nil {
		return nil, err
	}
	out := make([]orderJournalEvent, 0, len(events))
	for _, ev := range events {
		if !orderJournalEventMatchesBrokerScope(ev, scope) || !orderJournalEventInRange(ev, since, until) {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

func orderJournalEventMatchesBrokerScope(ev orderJournalEvent, scope stateio.BrokerScope) bool {
	return brokerScopedAccountMatches(ev.Account, scope) &&
		stateio.BrokerScopedModeMatches(ev.Mode, scope.Mode)
}

func orderJournalEventInRange(ev orderJournalEvent, since, until time.Time) bool {
	at := ev.At.UTC()
	return !at.IsZero() && !at.Before(since) && at.Before(until)
}

func limitOrderHistoryEvents(events []rpc.OrderEvent, limit int) ([]rpc.OrderEvent, bool) {
	if limit <= 0 || len(events) <= limit {
		return events, false
	}
	if limit == 1 {
		return append([]rpc.OrderEvent(nil), events[0]), true
	}
	head := limit / 2
	tail := limit - head
	out := make([]rpc.OrderEvent, 0, limit)
	out = append(out, events[:head]...)
	out = append(out, events[len(events)-tail:]...)
	return out, true
}

func sortOrderHistoryRows(rows []rpc.OrdersHistoryRow) {
	slices.SortStableFunc(rows, func(a, b rpc.OrdersHistoryRow) int {
		cmp := b.Order.UpdatedAt.Compare(a.Order.UpdatedAt)
		if cmp != 0 {
			return cmp
		}
		return latestOrderHistoryEventAt(b).Compare(latestOrderHistoryEventAt(a))
	})
}

func latestOrderHistoryEventAt(row rpc.OrdersHistoryRow) time.Time {
	if len(row.Events) == 0 {
		return time.Time{}
	}
	return row.Events[len(row.Events)-1].At
}

func latestScopedOrderEventAt(views []rpc.OrderView, eventsByKey map[string][]rpc.OrderEvent, scope stateio.BrokerScope) time.Time {
	var latest time.Time
	for _, view := range views {
		if !orderViewMatchesBrokerScope(view, scope) {
			continue
		}
		if at := latestOrderEventAt(eventsByKey[orderViewKey(view)]); at.After(latest) {
			latest = at
		}
	}
	return latest
}

func latestOrderEventAt(events []rpc.OrderEvent) time.Time {
	if len(events) == 0 {
		return time.Time{}
	}
	return events[len(events)-1].At
}

func (s *Server) orderHistoryNotBrokerStatement() string {
	if s != nil && s.opendBroker.opend != nil {
		return "local order journal only; not a broker statement, trade confirmation, execution report, or historical broker audit"
	}
	return "local order journal only; not an IBKR Activity Statement, trade confirmation, execution report, or historical broker audit"
}

func orderHistoryLimitations() []string {
	return []string{
		"Reduced from the daemon's local append-only order journal for the current broker account/mode only.",
		"May miss manual orders, other-client orders, broker activity while the daemon was offline, and rows outside the selected account/mode scope.",
		"Broker callbacks remain authoritative when journaled; absence of a local event is not proof that no broker activity occurred.",
	}
}

// loadOrderViewList returns the order list alone, for the readers that never
// look at an order's events. loadOrderViews hands each caller its own copy of
// every stored event of every order; on the live journal that copy, made on
// each brief, positions read, proposal refresh and alert heartbeat, was where
// half the daemon's busy threads stood in debugger snapshots.
func (s *Server) loadOrderViewList() ([]rpc.OrderView, error) {
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return nil, err
	}
	return projection.viewsAt(s.orderNow()), nil
}

func (s *Server) loadOrderViews() ([]rpc.OrderView, map[string][]rpc.OrderEvent, error) {
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return nil, nil, err
	}
	events := make(map[string][]rpc.OrderEvent, len(projection.eventsByKey))
	for key, retained := range projection.eventsByKey {
		rows := slices.Clone(retained)
		for i := range rows {
			rows[i].Trail = cloneTrailSpec(rows[i].Trail)
		}
		events[key] = rows
	}
	return projection.viewsAt(s.orderNow()), events, nil
}

func (s *Server) loadOrderViewsReconciled(ctx context.Context) ([]rpc.OrderView, map[string][]rpc.OrderEvent, error) {
	views, eventsByKey, _, err := s.loadOrderViewsReconciledWithHealth(ctx)
	return views, eventsByKey, err
}

func (s *Server) loadOrderViewsReconciledWithHealth(ctx context.Context) ([]rpc.OrderView, map[string][]rpc.OrderEvent, orderIntegrityEvaluation, error) {
	binding, bindingOK := s.captureOrderIntegrityEvidenceBinding()
	views, eventsByKey, head, err := s.loadOrderViewsAtStableHead()
	if err != nil {
		return nil, nil, orderIntegrityEvaluation{}, err
	}
	evaluation := s.reconcileOrderViewsFromCachedPositionsBound(ctx, views, s.readOrderIntegrityCachedPositions, binding, bindingOK)
	if !bindingOK {
		evaluation.Status = alertshadow.OrderIntegrityHealthUnavailable
		evaluation.StatusArm = "broker_evidence_binding_unavailable"
	}
	evaluation.orderJournal = s.orders.orderJournal
	evaluation.orderAuthorityHeadSeq = head
	return views, eventsByKey, evaluation, nil
}

func (s *Server) captureOrderIntegrityEvidenceBinding() (daemonBrokerEvidenceBinding, bool) {
	if s == nil {
		return daemonBrokerEvidenceBinding{}, false
	}
	s.mu.Lock()
	connector, connectorEpoch := s.connector, s.connectorEpoch
	s.mu.Unlock()
	scope := s.currentBrokerStateScope()
	if connector == nil || !brokerScopeConcrete(scope) {
		return daemonBrokerEvidenceBinding{}, false
	}
	broker, ok := connector.CaptureBrokerEvidence()
	if !ok {
		return daemonBrokerEvidenceBinding{}, false
	}
	return daemonBrokerEvidenceBinding{scope: scope, connector: connector, connectorEpoch: connectorEpoch, broker: broker}, true
}

// readOrderIntegrityCachedPositions is deliberately narrower than the
// positions RPC. It reads the atomic portfolio cache and receipt only: no
// quote/history/Greeks/FX/account/PnL enrichment belongs in the 30-second
// integrity cadence.
func (s *Server) readOrderIntegrityCachedPositions(ctx context.Context) ([]*ibkrlib.RawPosition, ibkrlib.PortfolioStreamHealth, error) {
	if err := ctx.Err(); err != nil {
		return nil, ibkrlib.PortfolioStreamHealth{}, err
	}
	c := s.gatewayConnector()
	if c == nil {
		return nil, ibkrlib.PortfolioStreamHealth{}, s.gatewayUnavailableError()
	}
	return c.CachedPositionsWithHealth()
}

func (s *Server) reconcileOrderViewsFromCachedPositionsBound(ctx context.Context, views []rpc.OrderView, read orderIntegrityCachedPositionsRead, binding daemonBrokerEvidenceBinding, bindingOK bool) orderIntegrityEvaluation {
	scope := binding.scope
	if !bindingOK {
		scope = s.currentBrokerStateScope()
	}
	evaluation := orderIntegrityEvaluation{Status: alertshadow.OrderIntegrityHealthUnavailable, StatusArm: "request_context_or_scope_unavailable", Scope: scope, Orders: []rpc.OrderView{}}
	if bindingOK {
		evaluation.connector = binding.connector
		evaluation.connectorEpoch = binding.connectorEpoch
		evaluation.brokerEvidence = binding.broker
	}
	if ctx == nil || ctx.Err() != nil || read == nil || !brokerScopeConcrete(scope) {
		evaluation.AsOf = s.orderNow().UTC()
		return evaluation
	}

	raw, health, err := read(ctx)
	completedAt := s.orderNow().UTC()
	evaluation.AsOf = completedAt
	if err != nil || ctx.Err() != nil || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		evaluation.StatusArm = "portfolio_read_failed_or_scope_moved"
		return evaluation
	}
	evaluation.EvidenceAsOf = portfolioStreamEvidenceAsOf(health)
	if bindingOK {
		evaluation.brokerEvidence.PortfolioProjectionGeneration = health.ProjectionGeneration
	}
	positions, scoped := orderIntegrityPositionsFromCache(raw, scope, completedAt)
	if !scoped {
		evaluation.StatusArm = "cached_rows_outside_scope"
		return evaluation
	}
	reconcileFlatPositionProtectiveOrders(views, positions, completedAt)
	evaluation.Status, evaluation.StatusArm = classifyPortfolioStreamHealthArm(scope, health, completedAt)
	return evaluation
}

// orderIntegrityPositionsFromCache projects only the identity fields read by
// positionViewMatchesOrderView plus quantity. Any non-zero row from another
// account makes the atomic cache unusable for a scoped negative.
func orderIntegrityPositionsFromCache(raw []*ibkrlib.RawPosition, scope stateio.BrokerScope, asOf time.Time) (*rpc.PositionsResult, bool) {
	result := &rpc.PositionsResult{AsOf: asOf.UTC(), Stocks: []rpc.PositionView{}, Options: []rpc.PositionView{}}
	if !cachedPositionsMatchBrokerScope(raw, scope) {
		return result, false
	}
	for _, position := range raw {
		if position == nil || position.Position == 0 {
			continue
		}
		view := rpc.PositionView{
			Symbol: strings.ToUpper(strings.TrimSpace(position.Contract.Symbol)), SecType: positionSecType(position.Contract.SecType),
			ConID: position.Contract.ConID, Exchange: position.Contract.Exchange, Currency: position.Contract.Currency,
			LocalSymbol: position.Contract.LocalSymbol, TradingClass: position.Contract.TradingClass, Quantity: position.Position,
		}
		if strings.EqualFold(position.Contract.SecType, "OPT") {
			view.Expiry, view.Right, view.Strike = position.Contract.Expiry, position.Contract.Right, position.Contract.Strike
			result.Options = append(result.Options, view)
		} else {
			result.Stocks = append(result.Stocks, view)
		}
	}
	return result, true
}

// cachedPositionsMatchBrokerScope is the shared fail-closed boundary for
// unattended consumers of the streaming portfolio cache. The connector keeps
// foreign rows as conflict evidence; a strict consumer must reject the whole
// projection instead of filtering those rows into an apparently clean book.
func cachedPositionsMatchBrokerScope(raw []*ibkrlib.RawPosition, scope stateio.BrokerScope) bool {
	if !brokerScopeConcrete(scope) {
		return false
	}
	for _, position := range raw {
		if position != nil && heldOutsideBrokerScope(position.Account, position.Position, scope) {
			return false
		}
	}
	return true
}

// positionsMatchBrokerScope is the same boundary for rows read through the
// broker seam (the positions handler).
func positionsMatchBrokerScope(positions []broker.Position, scope stateio.BrokerScope) bool {
	if !brokerScopeConcrete(scope) {
		return false
	}
	for _, position := range positions {
		if heldOutsideBrokerScope(position.Account, position.Quantity, scope) {
			return false
		}
	}
	return true
}

// heldOutsideBrokerScope is the rule both share: a held quantity on an
// account outside the scope is conflict evidence; a flat row is not.
func heldOutsideBrokerScope(account string, quantity float64, scope stateio.BrokerScope) bool {
	return quantity != 0 && !brokerScopedAccountMatches(account, scope)
}

// classifyPortfolioStreamHealth is the shared trust boundary for any complete
// portfolio projection whose empty result may clear an alert episode. Receipt
// completion, broker-account match, freshness, and non-future time are all
// required; cached rows alone are never proof of a current negative.
func classifyPortfolioStreamHealth(scope stateio.BrokerScope, health ibkrlib.PortfolioStreamHealth, now time.Time) string {
	status, _ := classifyPortfolioStreamHealthArm(scope, health, now)
	return status
}

// classifyPortfolioStreamHealthArm is classifyPortfolioStreamHealth plus the
// name of the first failing condition (empty when current) so heartbeat
// transition logs can say which arm opened an unavailable window; the arm
// carries no account identity. The positions read maps it to a typed reason
// (positionsAccountDataReason); the arm string itself never reaches a wire
// contract.
func classifyPortfolioStreamHealthArm(scope stateio.BrokerScope, health ibkrlib.PortfolioStreamHealth, now time.Time) (string, string) {
	evidenceAt := health.InitialCompletedAt.UTC()
	if health.LastUpdateAt.After(evidenceAt) {
		evidenceAt = health.LastUpdateAt.UTC()
	}
	switch {
	case !health.ScopeConflictAt.IsZero():
		return alertshadow.OrderIntegrityHealthUnavailable, "stream_scope_conflict_latched"
	case !health.InvalidPayloadAt.IsZero():
		return alertshadow.OrderIntegrityHealthUnavailable, "stream_invalid_payload"
	case !brokerScopeConcrete(scope):
		return alertshadow.OrderIntegrityHealthUnavailable, "daemon_scope_not_concrete"
	case !stateio.BrokerScopeAccountConcrete(health.Account):
		return alertshadow.OrderIntegrityHealthUnavailable, "stream_account_unbound"
	case !strings.EqualFold(health.Account, scope.Account):
		return alertshadow.OrderIntegrityHealthUnavailable, "stream_account_mismatch"
	case !health.DownloadShortAt.IsZero():
		return alertshadow.OrderIntegrityHealthUnavailable, "download_short_of_gross_position_value"
	case health.InitialCompletedAt.IsZero():
		return alertshadow.OrderIntegrityHealthUnavailable, "initial_download_incomplete"
	case evidenceAt.After(now.UTC()):
		return alertshadow.OrderIntegrityHealthUnavailable, "evidence_time_in_future"
	case now.UTC().Sub(evidenceAt) > portfolioStreamReceiptMaxAge:
		return alertshadow.OrderIntegrityHealthStale, "receipt_stale"
	default:
		return alertshadow.OrderIntegrityHealthCurrent, ""
	}
}

func portfolioStreamEvidenceAsOf(health ibkrlib.PortfolioStreamHealth) time.Time {
	evidenceAt := health.InitialCompletedAt.UTC()
	if health.LastUpdateAt.After(evidenceAt) {
		evidenceAt = health.LastUpdateAt.UTC()
	}
	if health.ScopeConflictAt.After(evidenceAt) {
		evidenceAt = health.ScopeConflictAt.UTC()
	}
	if health.InvalidPayloadAt.After(evidenceAt) {
		evidenceAt = health.InvalidPayloadAt.UTC()
	}
	return evidenceAt
}

func reconcileFlatPositionProtectiveOrders(views []rpc.OrderView, pos *rpc.PositionsResult, now time.Time) {
	if pos == nil {
		return
	}
	for i := range views {
		view := &views[i]
		if !view.Open || !orderViewIsCloseProtective(*view) {
			continue
		}
		current := positionQuantityForOrderView(pos, *view)
		remaining := orderViewRemainingQuantity(*view)
		var message string
		if units, known := comboCloseUnitsHeld(pos, *view); known {
			// A combination has no position line of its own: it closes
			// what its legs hold. Read as a line it always held nothing, so
			// every resting combination close was flagged as a short entry.
			// The guard stands on the legs: units the held legs no longer
			// support are still a mismatch.
			if remaining > 0 && units >= remaining {
				continue
			}
			current = units
			if strings.EqualFold(strings.TrimSpace(view.Action), rpc.OrderActionBuy) {
				current = -units
			}
			message = fmt.Sprintf("the held legs support %.4g units of this combination close, which has %.4g remaining; broker reconciliation required", units, remaining)
		} else {
			if orderViewActionCanCloseQuantity(*view, current, remaining) {
				continue
			}
			message = fmt.Sprintf("current position %.4g no longer supports close-only protective order remaining %.4g; broker reconciliation required", current, remaining)
		}
		view.ModifyEligible = false
		view.LifecycleStatus = rpc.OrderLifecycleUnknownReconcileRequired
		view.ReconciliationState = "position_mismatch"
		view.BrokerTruthAsOf = now
		view.LastMessage = message
		classifyProtectiveMismatch(view, current, remaining)
	}
}

// classifyProtectiveMismatch grades a position_mismatch by its consequence.
// coverage is the position magnitude available in the order's closing
// direction; whatever the order's remaining quantity exceeds it by would open
// a position in the opposite direction on trigger. Both kinds are critical —
// the damaging event is the same — they differ only in the offered fix:
// no coverage → cancel; partial coverage → reduce to exactly the coverage.
func classifyProtectiveMismatch(view *rpc.OrderView, current, remaining float64) {
	coverage := protectiveCloseCoverage(*view, current)
	view.ReconciliationSeverity = rpc.OrderReconciliationSeverityCritical
	if coverage > 0 && coverage < remaining {
		view.ReconciliationKind = rpc.OrderReconciliationKindShortEntryExcess
		view.ShortRiskQuantity = remaining - coverage
		view.ReduceToQuantity = coverage
		return
	}
	view.ReconciliationKind = rpc.OrderReconciliationKindShortEntryFull
	view.ShortRiskQuantity = remaining
}

// protectiveCloseCoverage is the position quantity available in the order's
// closing direction: long shares for a SELL close, short magnitude for a BUY
// cover. Zero or negative means the position cannot absorb any part of the
// order.
func protectiveCloseCoverage(view rpc.OrderView, current float64) float64 {
	switch strings.ToUpper(strings.TrimSpace(view.Action)) {
	case rpc.OrderActionSell:
		return current
	case rpc.OrderActionBuy:
		return -current
	default:
		return 0
	}
}

func orderViewIsCloseProtective(view rpc.OrderView) bool {
	if view.EntryLink != nil {
		return view.EntryState == "active" && view.OrderType == "STP"
	}
	if !strings.EqualFold(view.OpenClose, "C") && !strings.EqualFold(view.Source, proposalOrderSource) {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(view.OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT, rpc.OrderTypeLMT:
		return true
	default:
		return false
	}
}

func orderViewRemainingQuantity(view rpc.OrderView) float64 {
	if view.Remaining > 0 {
		return view.Remaining
	}
	if view.Quantity > 0 && view.Filled < view.Quantity {
		return view.Quantity - view.Filled
	}
	return view.Quantity
}

func orderViewActionCanCloseQuantity(view rpc.OrderView, current, remaining float64) bool {
	if remaining <= 0 {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(view.Action)) {
	case rpc.OrderActionSell:
		return current > 0 && current+1e-9 >= remaining
	case rpc.OrderActionBuy:
		return current < 0 && math.Abs(current)+1e-9 >= remaining
	default:
		return false
	}
}

// comboCloseUnitsHeld is how many units of a combination close the held
// legs support: for each leg, the position on its side of the close (long
// for a leg the order sells, short for one it buys back) over its ratio,
// and the smallest of those. known is false for an order that is no
// combination, or whose legs are not all named by contract ID: such a row
// is judged as before.
func comboCloseUnitsHeld(pos *rpc.PositionsResult, view rpc.OrderView) (units float64, known bool) {
	if pos == nil || !orderViewIsCombination(view) || view.Combination == nil || len(view.Combination.Legs) == 0 {
		return 0, false
	}
	units = math.Inf(1)
	for _, leg := range view.Combination.Legs {
		ratio := float64(absOrderRatio(leg.Ratio))
		if leg.ConID <= 0 || ratio <= 0 {
			return 0, false
		}
		held := 0.0
		for _, rows := range [][]rpc.PositionView{pos.Options, pos.Stocks} {
			for _, row := range rows {
				if row.ConID == leg.ConID {
					held += row.Quantity
				}
			}
		}
		switch strings.ToUpper(strings.TrimSpace(leg.Action)) {
		case rpc.OrderActionSell:
		case rpc.OrderActionBuy:
			held = -held
		default:
			return 0, false
		}
		units = math.Min(units, math.Floor(math.Max(held, 0)/ratio+1e-9))
	}
	return units, true
}

func positionQuantityForOrderView(pos *rpc.PositionsResult, view rpc.OrderView) float64 {
	if pos == nil {
		return 0
	}
	if strings.EqualFold(view.SecType, "OPT") || strings.EqualFold(view.SecType, "OPTION") {
		for _, row := range pos.Options {
			if positionViewMatchesOrderView(row, view) {
				return row.Quantity
			}
		}
		return 0
	}
	var qty float64
	for _, row := range pos.Stocks {
		if positionViewMatchesOrderView(row, view) {
			qty += row.Quantity
		}
	}
	return qty
}

func positionViewMatchesOrderView(row rpc.PositionView, view rpc.OrderView) bool {
	if view.ConID != 0 && row.ConID != 0 {
		return view.ConID == row.ConID
	}
	if !strings.EqualFold(row.Symbol, view.Symbol) {
		return false
	}
	if strings.EqualFold(view.SecType, "OPT") || strings.EqualFold(view.SecType, "OPTION") {
		if !strings.EqualFold(row.SecType, "OPT") && !strings.EqualFold(row.SecType, "OPTION") {
			return false
		}
		return strings.EqualFold(row.Expiry, view.Expiry) &&
			strings.EqualFold(row.Right, view.Right) &&
			math.Abs(row.Strike-view.Strike) < 1e-9
	}
	return equivalentStockSecType(row.SecType, view.SecType)
}

// inferDayOrderExpiry marks non-terminal stock/ETF DAY orders whose effective
// session closed well in the past as expired_inferred. It complements the
// broker open-order snapshot reconcile (order_reconcile.go): calendar
// inference closes DAY rows immediately after their session, without waiting
// for the next snapshot sweep, and works even while disconnected. The state
// is local calendar inference, never broker-confirmed: rows are closed for
// display and duplicate-suppression but stay cancel-ineligible.
func inferDayOrderExpiry(views []rpc.OrderView, eventsByKey map[string][]rpc.OrderEvent, now time.Time) {
	cal := marketcal.New()
	for i := range views {
		view := &views[i]
		if !view.Open || !strings.EqualFold(view.TIF, rpc.OrderTIFDay) {
			continue
		}
		if !strings.EqualFold(view.SecType, "STK") && !strings.EqualFold(view.SecType, "ETF") {
			continue
		}
		placed := orderViewPlacedAt(*view, eventsByKey)
		if placed.IsZero() {
			continue
		}
		deadline, ok := dayOrderSessionDeadline(cal, *view, placed)
		// One hour of margin past the close absorbs late broker callbacks.
		if !ok || now.Before(deadline.Add(time.Hour)) {
			continue
		}
		view.LifecycleStatus = rpc.OrderLifecycleExpiredInferred
		view.Open = false
		view.ModifyEligible = false
		view.CancelEligible = false
		view.LastMessage = "DAY order is past its session close; expiry inferred locally (not broker-confirmed)"
	}
}

func orderViewPlacedAt(view rpc.OrderView, eventsByKey map[string][]rpc.OrderEvent) time.Time {
	if view.OrderRef != "" {
		if events := eventsByKey["ref:"+view.OrderRef]; len(events) > 0 {
			return events[0].At
		}
	}
	return view.UpdatedAt
}

// dayOrderSessionDeadline returns the close of the first session whose close
// follows placement; a US stock order allowed outside regular hours ends
// instead at the first 20:00 New York trade-day end after placement. An order
// placed off-hours works the *next* session, so placement-day inference would
// mark it dead prematurely and let the duplicate-suppression layer place a
// doubled order at the open.
func dayOrderSessionDeadline(cal *marketcal.Calendar, view rpc.OrderView, placed time.Time) (time.Time, bool) {
	market := quoteMarketForStockContract(rpc.ContractParams{
		Exchange:    view.Exchange,
		PrimaryExch: view.PrimaryExch,
		Currency:    view.Currency,
	})
	// A US stock order marked to work outside regular hours is the broker's
	// until the trade day ends at 20:00 New York, not until the 16:00 close.
	if view.OutsideRTH && market == marketcal.MarketUSEquity {
		return cal.USEquityExtendedEnd(placed)
	}
	ses, err := cal.SessionAt(market, placed)
	if err != nil {
		return time.Time{}, false
	}
	if !ses.Close.IsZero() && placed.Before(ses.Close) {
		return ses.Close, true
	}
	if ses.NextClose != nil {
		return *ses.NextClose, true
	}
	return time.Time{}, false
}
