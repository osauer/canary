// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ExerciseReservation commits with the exercise attempt and token consumption. A
// flushed frame is not completion: capacity remains reserved after restart.
type ExerciseReservation struct {
	Option              rpc.ContractParams `json:"option"`
	Underlying          rpc.ContractParams `json:"underlying"`
	Quantity            int                `json:"quantity"`
	UnderlyingAction    string             `json:"underlying_action"`
	UnderlyingBefore    float64            `json:"underlying_before"`
	UnderlyingAfter     float64            `json:"underlying_after"`
	OptionBefore        float64            `json:"option_before"`
	PortfolioGeneration uint64             `json:"portfolio_generation"`
}

const (
	orderJournalFileVersion = 1

	OrderJournalEventPreviewed          = "previewed"
	OrderJournalEventTokenConfirmed     = "token-confirmed"
	OrderJournalEventSendAttempted      = "send-attempted"
	OrderJournalEventSendCompleted      = "send-completed"
	OrderJournalEventSendError          = "send-error"
	OrderJournalEventBrokerError        = "broker-error"
	OrderJournalEventBrokerAcknowledged = "broker-acknowledged"
	OrderJournalEventStatusUpdated      = "status-updated"
	OrderJournalEventModifyRequested    = "modify-requested"
	OrderJournalEventCancelRequested    = "cancel-requested"
	OrderJournalEventReconciledUnknown  = "reconciled-unknown"
	OrderJournalEventReconciledAbsent   = "reconciled-absent"

	orderSendStateReserved           = "reserved"
	OrderSendStateSendAttempted      = "send_attempted"
	OrderSendStateBrokerAcknowledged = "broker_acknowledged"
	OrderSendStateUncertainSend      = "uncertain_send"
	OrderSendStateTerminal           = "terminal"

	legacyPurgeExecuteSource = "purge"
	legacyPurgeRestoreSource = "purge_restore"
)

var ErrOrderPreviewTokenAlreadyUsed = errors.New("preview token already used")

type OrderJournalStore struct {
	Path string
	mu   sync.RWMutex
	// evidenceMu gives Order Integrity and Protection alert-registry commits
	// one instant with no local mutation of the authoritative order-event
	// frontier in flight: they take the write side for the head check alone,
	// after the broker evidence check (withCheckedBrokerAndOrderEvidence), and
	// commit outside it; ordinary journal writers take the read side.
	evidenceMu sync.RWMutex
	authority  *corestore.Store

	answers brokerAnswers

	historyMu sync.Mutex
	history   OrderJournalHistory
	// trims counts the cleanups that deleted events (HistoryTrimmed).
	trims atomic.Int64
}

type OrderJournalEvent struct {
	ExerciseReservation *ExerciseReservation     `json:"exercise_reservation,omitempty"`
	AttachedStop        *rpc.AttachedStockStop   `json:"attached_stop,omitempty"`
	EntryLink           *rpc.StockEntryLink      `json:"entry_link,omitempty"`
	FixedStopPrice      float64                  `json:"fixed_stop_price,omitempty"`
	BrokerParentID      *int                     `json:"broker_parent_id,omitempty"`
	Deactivated         *bool                    `json:"deactivated,omitempty"`
	AlgoStrategy        string                   `json:"algo_strategy,omitempty"`
	AlgoKnown           bool                     `json:"algo_known,omitempty"`
	AdaptivePriority    string                   `json:"adaptive_priority,omitempty"`
	AddWarningsAccepted bool                     `json:"add_warnings_accepted,omitempty"`
	Add                 *rpc.AddReview           `json:"add,omitempty"`
	Version             int                      `json:"version"`
	At                  time.Time                `json:"at"`
	Type                string                   `json:"type"`
	OrderRef            string                   `json:"order_ref,omitempty"`
	PreviewTokenID      string                   `json:"preview_token_id,omitempty"`
	ReservedOrderID     int                      `json:"reserved_order_id,omitempty"`
	ClientID            int                      `json:"client_id,omitempty"`
	PermID              int                      `json:"perm_id,omitempty"`
	Account             string                   `json:"account,omitempty"`
	Endpoint            string                   `json:"endpoint,omitempty"`
	Mode                string                   `json:"mode,omitempty"`
	Source              string                   `json:"source,omitempty"`
	Origin              string                   `json:"origin,omitempty"`
	PurgeID             string                   `json:"purge_id,omitempty"`
	LegID               string                   `json:"leg_id,omitempty"`
	BypassPreview       bool                     `json:"bypass_preview,omitempty"`
	Symbol              string                   `json:"symbol,omitempty"`
	SecType             string                   `json:"sec_type,omitempty"`
	ConID               int                      `json:"con_id,omitempty"`
	Exchange            string                   `json:"exchange,omitempty"`
	PrimaryExch         string                   `json:"primary_exch,omitempty"`
	Currency            string                   `json:"currency,omitempty"`
	LocalSymbol         string                   `json:"local_symbol,omitempty"`
	TradingClass        string                   `json:"trading_class,omitempty"`
	Expiry              string                   `json:"expiry,omitempty"`
	Strike              float64                  `json:"strike,omitempty"`
	Right               string                   `json:"right,omitempty"`
	Multiplier          int                      `json:"multiplier,omitempty"`
	Action              string                   `json:"action,omitempty"`
	OrderType           string                   `json:"order_type,omitempty"`
	TIF                 string                   `json:"tif,omitempty"`
	TriggerMethod       int                      `json:"trigger_method,omitempty"`
	OutsideRTH          bool                     `json:"outside_rth,omitempty"`
	Quantity            float64                  `json:"quantity,omitempty"`
	LimitPrice          float64                  `json:"limit_price,omitempty"`
	Trail               *rpc.OrderTrailSpec      `json:"trail,omitempty"`
	OpenClose           string                   `json:"open_close,omitempty"`
	OCAGroup            string                   `json:"oca_group,omitempty"`
	OCAType             int                      `json:"oca_type,omitempty"`
	Status              string                   `json:"status,omitempty"`
	Filled              float64                  `json:"filled,omitempty"`
	Remaining           float64                  `json:"remaining,omitempty"`
	AvgFillPrice        float64                  `json:"avg_fill_price,omitempty"`
	LastFillPrice       float64                  `json:"last_fill_price,omitempty"`
	WhyHeld             string                   `json:"why_held,omitempty"`
	MktCapPrice         float64                  `json:"mkt_cap_price,omitempty"`
	ExecID              string                   `json:"exec_id,omitempty"`
	ExecTime            string                   `json:"exec_time,omitempty"`
	ExecShares          float64                  `json:"exec_shares,omitempty"`
	ExecSide            string                   `json:"exec_side,omitempty"`
	ErrorCode           int                      `json:"error_code,omitempty"`
	SendState           string                   `json:"send_state,omitempty"`
	AttemptID           string                   `json:"attempt_id,omitempty"`
	ActionKind          corestore.ActionKind     `json:"action_kind,omitempty"`
	TransmitOrigin      corestore.TransmitOrigin `json:"transmit_origin,omitempty"`
	SendDisposition     ibkrlib.SendDisposition  `json:"send_disposition,omitempty"`
	Message             string                   `json:"message,omitempty"`
	StrategyGroup       *rpc.StrategyOrderDraft  `json:"strategy_group,omitempty"`
	// Roll is on the reviewed event of a staged roll: the two contracts its
	// combination trades, which no later event names. An older build reads the
	// order as a combination with unknown legs.
	Roll        *rpc.OptionRoll     `json:"roll,omitempty"`
	Bond        *rpc.OrderBondTerms `json:"bond,omitempty"`
	FeeUpper    *float64            `json:"fee_upper,omitempty"`
	FeeCurrency string              `json:"fee_currency,omitempty"`
	// Quote is the exact-contract quote the event was priced on or read for:
	// the preview quote on previewed and send-attempted events. Fill quotes
	// live in the fill-quote store keyed by exec id (fill_quotes.go).
	Quote *rpc.FillQuote `json:"quote,omitempty"`

	// ClientIDPresent records whether a decoded legacy JSON object actually
	// carried client_id. Zero is a valid IBKR client ID, so the numeric Go
	// value alone cannot distinguish an explicit zero from an omitted field.
	// It is importer metadata only and never becomes part of the event JSON.
	ClientIDPresent bool `json:"-"`
}

type OrderJournalSummary struct {
	OpenOrders int
	LastEvent  string
}

func DefaultOrderJournalPath() (string, error) {
	return stateio.DefaultTradingStatePath("order-journal.jsonl")
}

func NewOrderJournalStore(path string) *OrderJournalStore {
	return &OrderJournalStore{Path: path}
}

// UseCoreStore switches every live order read and write to daemon.db. Path is
// retained only for the explicit legacy importer; it is never a fallback.
func (s *OrderJournalStore) UseCoreStore(store *corestore.Store) error {
	if s == nil || store == nil {
		return fmt.Errorf("order journal authority is unavailable")
	}
	if !store.Health().Ready {
		return fmt.Errorf("order journal authority is blocked")
	}
	s.evidenceMu.RLock()
	s.mu.Lock()
	s.authority = store
	s.mu.Unlock()
	s.evidenceMu.RUnlock()
	return nil
}

func (s *OrderJournalStore) CoreStore() (*corestore.Store, error) {
	if s == nil {
		return nil, fmt.Errorf("order journal authority is unavailable")
	}
	s.mu.RLock()
	store := s.authority
	s.mu.RUnlock()
	if store == nil {
		return nil, fmt.Errorf("order journal authority is unavailable")
	}
	if !store.Health().Ready {
		return nil, fmt.Errorf("order journal authority is blocked")
	}
	return store, nil
}

func (s *OrderJournalStore) Append(ev OrderJournalEvent) error {
	return s.AppendAll([]OrderJournalEvent{ev})
}

func (s *OrderJournalStore) AppendAll(events []OrderJournalEvent) error {
	return s.appendAllAtHead(events, -1)
}

func (s *OrderJournalStore) AppendAllAtHead(events []OrderJournalEvent, expectedLastEventSeq int64) error {
	if expectedLastEventSeq < 0 {
		return fmt.Errorf("expected order event head must not be negative")
	}
	return s.appendAllAtHead(events, expectedLastEventSeq)
}

func (s *OrderJournalStore) appendAllAtHead(events []OrderJournalEvent, expectedLastEventSeq int64) error {
	if len(events) == 0 {
		return nil
	}
	return s.withEvidenceMutation(func() error {
		return s.appendAllAtHeadLocked(events, expectedLastEventSeq)
	})
}

func (s *OrderJournalStore) appendAllAtHeadLocked(events []OrderJournalEvent, expectedLastEventSeq int64) error {
	store, err := s.CoreStore()
	if err != nil {
		return err
	}
	records := make([]corestore.OrderEventRecord, 0, len(events))
	for _, ev := range events {
		record, _, err := coreOrderEventRecord(ev, "", "")
		if err != nil {
			return err
		}
		records = append(records, record)
	}
	var appendErr error
	if expectedLastEventSeq >= 0 {
		_, appendErr = store.AppendOrderEventsAtHead(context.Background(), expectedLastEventSeq, records)
	} else {
		_, appendErr = store.AppendOrderEvents(context.Background(), records)
	}
	if appendErr != nil {
		return fmt.Errorf("append authoritative order event: %w", appendErr)
	}
	return nil
}

func (s *OrderJournalStore) AuthorityHead() (corestore.AuthorityHead, error) {
	store, err := s.CoreStore()
	if err != nil {
		return corestore.AuthorityHead{}, err
	}
	return store.AuthorityHead(context.Background())
}

// LoadEvents returns the latest limit order events, or all of them for 0, in
// order. The caller owns the slice; what an event points to is shared with
// other readers and is never edited.
func (s *OrderJournalStore) LoadEvents(limit int) ([]OrderJournalEvent, error) {
	history, err := s.ReadHistory(context.Background())
	if err != nil {
		return nil, err
	}
	rows := history.Rows
	if limit > 0 && len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	return JournalEventsOf(rows), nil
}

// OrderJournalHistory is the order events decoded so far from one store and
// authority epoch.
type OrderJournalHistory struct {
	store *corestore.Store
	epoch string
	Rows  []TimedRow[OrderJournalEvent]
	seq   int64
	trims int64 // OrderJournalStore.trims when the first event was read
	// origin is made anew whenever the events are decoded from the start, so a
	// reader that folded some of them can tell a longer history from another.
	origin *historyOrigin
}

// historyOrigin has a size, so no two origins share an address.
type historyOrigin struct{ _ byte }

// HistoryTrimmed says that a cleanup deleted order events from the store: the
// next read decodes the history from the start, once, and what was deleted
// leaves memory. The cleanup calls it after its last delete, because a read
// that is under way may still hold events deleted meanwhile.
func (s *OrderJournalStore) HistoryTrimmed() {
	if s != nil {
		s.trims.Add(1)
	}
}

// ReadHistory returns every order event the store holds now. Between cleanups
// the journal is append-only within an authority epoch, so each read asks the
// store for the events after the last one it decoded, and decodes only those.
func (s *OrderJournalStore) ReadHistory(ctx context.Context) (OrderJournalHistory, error) {
	store, err := s.CoreStore()
	if err != nil {
		return OrderJournalHistory{}, err
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	head, err := store.AuthorityHead(ctx)
	if err != nil {
		return OrderJournalHistory{}, fmt.Errorf("read order authority head: %w", err)
	}
	next, trims := s.history, s.trims.Load()
	if next.store != store || next.epoch != head.AuthorityEpoch || head.LastEventSeq < next.seq || next.trims != trims {
		next = OrderJournalHistory{store: store, epoch: head.AuthorityEpoch, trims: trims, origin: new(historyOrigin)}
	}
	// One page at a time, so a long journal is never in memory as stored rows.
	const pageSize = 2_000
	for {
		page, err := store.LoadOrderEvents(ctx, corestore.OrderQuery{AfterEventSeq: next.seq, Limit: pageSize})
		if err != nil {
			return OrderJournalHistory{}, fmt.Errorf("load authoritative order events: %w", err)
		}
		for _, record := range page {
			ev, err := DecodeCoreOrderEvent(record)
			if err != nil {
				return OrderJournalHistory{}, err
			}
			next.Rows = appendJournalRow(next.Rows, ev)
			next.seq = record.EventSeq
		}
		if len(page) < pageSize {
			break
		}
	}
	s.history = next
	return next, nil
}

// StagePreTransmit atomically consumes the global preview-token tombstone (if
// present), binds the complete route, advances global and scoped floors, and
// appends every ordered intent event before the caller may touch the broker.
func (s *OrderJournalStore) StagePreTransmit(tokenID, authorityEpoch string, signerGeneration int64, requestedFloor int, action corestore.ActionKind, origin corestore.TransmitOrigin, events []OrderJournalEvent) error {
	return s.withEvidenceMutation(func() error {
		_, err := s.stagePreTransmitLocked(tokenID, authorityEpoch, signerGeneration, requestedFloor, action, origin, events, nil)
		return err
	})
}

// StageModifyPreTransmit atomically requires the exact per-order frontier that
// validation observed and returns the modify event's durable sequence. The
// caller carries that sequence to the first-byte guard; any cancel or broker
// lifecycle event committed in between invalidates the pending modify.
func (s *OrderJournalStore) StageModifyPreTransmit(tokenID, authorityEpoch string, signerGeneration int64, requestedFloor int, origin corestore.TransmitOrigin, expectedOrderEventSeq int64, events []OrderJournalEvent) (int64, error) {
	if s == nil {
		return 0, fmt.Errorf("order journal evidence mutation is unavailable")
	}
	s.evidenceMu.RLock()
	defer s.evidenceMu.RUnlock()
	result, err := s.stagePreTransmitLocked(tokenID, authorityEpoch, signerGeneration, requestedFloor, corestore.ActionModify, origin, events, &expectedOrderEventSeq)
	if err != nil {
		return 0, err
	}
	if len(result.EventSeqs) == 0 {
		return 0, fmt.Errorf("modify pre-transmit stage returned no durable event sequence")
	}
	return result.EventSeqs[len(result.EventSeqs)-1], nil
}

func (s *OrderJournalStore) stagePreTransmitLocked(tokenID, authorityEpoch string, signerGeneration int64, requestedFloor int, action corestore.ActionKind, origin corestore.TransmitOrigin, events []OrderJournalEvent, expectedOrderEventSeq *int64) (corestore.PreTransmitResult, error) {
	store, err := s.CoreStore()
	if err != nil {
		return corestore.PreTransmitResult{}, err
	}
	if len(events) == 0 {
		return corestore.PreTransmitResult{}, fmt.Errorf("pre-transmit order events are required")
	}
	records := make([]corestore.OrderEventRecord, 0, len(events))
	var scope corestore.BrokerScope
	reserved := requestedFloor
	for _, ev := range events {
		record, normalized, err := coreOrderEventRecord(ev, action, origin)
		if err != nil {
			return corestore.PreTransmitResult{}, err
		}
		if scope == (corestore.BrokerScope{}) {
			scope = record.Scope
		} else if record.Scope != scope {
			return corestore.PreTransmitResult{}, corestore.ErrBrokerScopeCollision
		}
		if normalized.ReservedOrderID > reserved {
			reserved = normalized.ReservedOrderID
		}
		records = append(records, record)
	}
	request := corestore.PreTransmitRequest{
		Scope: scope, AuthorityEpoch: authorityEpoch, SignerGeneration: signerGeneration,
		RequestedOrderIDFloor: int64(requestedFloor), ReservedOrderID: int64(reserved),
		ExpectedOrderEventSeq: expectedOrderEventSeq, Action: action, Origin: origin, Events: records,
	}
	if tokenID != "" {
		request.TokenDigest = corestore.HashPreviewTokenID(tokenID)
	}
	result, err := store.StagePreTransmit(context.Background(), request)
	if err != nil {
		if errors.Is(err, corestore.ErrPreviewTokenConsumed) {
			return corestore.PreTransmitResult{}, fmt.Errorf("%w: %s was already consumed", ErrOrderPreviewTokenAlreadyUsed, tokenID)
		}
		return corestore.PreTransmitResult{}, fmt.Errorf("stage authoritative pre-transmit intent: %w", err)
	}
	return result, nil
}

func (s *OrderJournalStore) LatestOrderEventSeq(ev OrderJournalEvent) (int64, error) {
	store, err := s.CoreStore()
	if err != nil {
		return 0, err
	}
	scope, err := coreBrokerScopeFromEvent(ev)
	if err != nil {
		return 0, err
	}
	return store.LatestOrderEventSeq(context.Background(), scope, int64(ev.ReservedOrderID))
}

func (s *OrderJournalStore) withEvidenceMutation(mutate func() error) error {
	if s == nil || mutate == nil {
		return fmt.Errorf("order journal evidence mutation is unavailable")
	}
	s.evidenceMu.RLock()
	defer s.evidenceMu.RUnlock()
	return mutate()
}

// WithStableAuthorityHead executes commit while all local order-journal
// mutations are excluded. False with nil error means a journal event landed
// after the caller's stable read, so commit was not called.
func (s *OrderJournalStore) WithStableAuthorityHead(expectedLastEventSeq int64, commit func() error) (bool, error) {
	if s == nil || expectedLastEventSeq < 0 || commit == nil {
		return false, nil
	}
	s.evidenceMu.Lock()
	defer s.evidenceMu.Unlock()
	head, err := s.AuthorityHead()
	if err != nil {
		return false, err
	}
	if head.LastEventSeq != expectedLastEventSeq {
		return false, nil
	}
	if err := commit(); err != nil {
		return false, err
	}
	return true, nil
}

func coreOrderEventRecord(ev OrderJournalEvent, action corestore.ActionKind, origin corestore.TransmitOrigin) (corestore.OrderEventRecord, OrderJournalEvent, error) {
	if ev.At.IsZero() {
		ev.At = time.Now().UTC()
	} else {
		ev.At = ev.At.UTC()
	}
	if ev.Version == 0 {
		ev.Version = orderJournalFileVersion
	}
	ev.Endpoint = strings.TrimSpace(ev.Endpoint)
	ev.Account = strings.ToUpper(strings.TrimSpace(ev.Account))
	ev.Mode = strings.ToLower(strings.TrimSpace(ev.Mode))
	if err := validateOrderJournalEvent(ev); err != nil {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, err
	}
	scope, err := coreBrokerScopeFromEvent(ev)
	if err != nil {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, err
	}
	if action == "" {
		action = ev.ActionKind
	}
	if action == "" {
		action = coreOrderActionForEvent(ev)
	}
	if action == "" {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, fmt.Errorf("order event %q requires an explicit broker action kind", ev.Type)
	}
	if ev.ActionKind != "" && ev.ActionKind != action {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, fmt.Errorf("order event action %q does not match durable action %q", ev.ActionKind, action)
	}
	ev.ActionKind = action
	if origin == "" {
		origin = ev.TransmitOrigin
	}
	if origin == "" {
		origin = CoreOrderOrigin(ev.Origin)
	}
	if ev.TransmitOrigin != "" && ev.TransmitOrigin != origin {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, fmt.Errorf("order event origin %q does not match durable origin %q", ev.TransmitOrigin, origin)
	}
	ev.TransmitOrigin = origin
	raw, err := json.Marshal(ev)
	if err != nil {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, fmt.Errorf("marshal order event: %w", err)
	}
	eventID, err := stateio.RandomTokenID()
	if err != nil {
		return corestore.OrderEventRecord{}, OrderJournalEvent{}, fmt.Errorf("generate order event key: %w", err)
	}
	return corestore.OrderEventRecord{
		Scope: scope, EventKey: "order-" + eventID, AtMS: ev.At.UnixMilli(), Type: ev.Type,
		Action: action, Origin: origin, OrderRef: ev.OrderRef, PreviewTokenID: ev.PreviewTokenID,
		ReservedOrderID: int64(ev.ReservedOrderID), PermID: int64(ev.PermID), Status: ev.Status, RawJSON: raw,
	}, ev, nil
}

func coreBrokerScopeFromEvent(ev OrderJournalEvent) (corestore.BrokerScope, error) {
	if strings.TrimSpace(ev.Endpoint) == "" || strings.TrimSpace(ev.Account) == "" || ev.ClientID < 0 {
		return corestore.BrokerScope{}, fmt.Errorf("order event requires complete endpoint/client/account/mode identity")
	}
	mode := strings.ToLower(strings.TrimSpace(ev.Mode))
	if mode != "paper" && mode != "live" {
		return corestore.BrokerScope{}, fmt.Errorf("order event broker mode %q is invalid", ev.Mode)
	}
	route := orderJournalRouteIdentity(ev.Endpoint, ev.ClientID, ev.Account, mode)
	digest := sha256.Sum256([]byte(route))
	return corestore.BrokerScope{
		ScopeKey: "broker-" + hex.EncodeToString(digest[:]), Endpoint: strings.TrimSpace(ev.Endpoint),
		ClientID: ev.ClientID, Account: strings.ToUpper(strings.TrimSpace(ev.Account)), Mode: mode,
	}, nil
}

func coreOrderActionForEvent(ev OrderJournalEvent) corestore.ActionKind {
	if ev.ActionKind != "" {
		return ev.ActionKind
	}
	switch ev.Source {
	case legacyPurgeExecuteSource:
		return corestore.ActionPurge
	case legacyPurgeRestoreSource:
		return corestore.ActionRestore
	case "opportunity":
		return corestore.ActionExercise
	}
	switch ev.Type {
	case OrderJournalEventModifyRequested:
		return corestore.ActionModify
	case OrderJournalEventCancelRequested:
		return corestore.ActionCancel
	case OrderJournalEventSendCompleted, OrderJournalEventSendError:
		// A local send outcome is meaningless without its exact staged action.
		// Legacy import supplies its historical place-only interpretation at the
		// importer boundary; normal append must never infer it here.
		return ""
	default:
		return corestore.ActionPlace
	}
}

func CoreOrderOrigin(origin string) corestore.TransmitOrigin {
	if strings.TrimSpace(origin) == "" {
		return corestore.OriginDaemon
	}
	switch KnownOrigin(origin) {
	case rpc.OrderOriginHumanTTY, rpc.OrderOriginPairedDevice:
		return corestore.OriginHumanCLI
	case rpc.OrderOriginAgent, "": // an origin nobody declared is an agent's
		return corestore.OriginAgentCLI
	default:
		return corestore.OriginDaemon
	}
}

func DecodeCoreOrderEvent(record corestore.OrderEventRecord) (OrderJournalEvent, error) {
	ev, err := decodeOrderJournalLine(record.RawJSON)
	if err != nil {
		return OrderJournalEvent{}, fmt.Errorf("decode authoritative order event seq %d: %w", record.EventSeq, err)
	}
	want, err := coreBrokerScopeFromEvent(ev)
	if err != nil {
		return OrderJournalEvent{}, fmt.Errorf("validate authoritative order event seq %d: %w", record.EventSeq, err)
	}
	if ev.ActionKind == "" {
		// Rows written before per-attempt payload provenance still have immutable
		// event_log.action_kind. Hydrate only that legacy omission; typed rows must
		// match exactly below.
		ev.ActionKind = record.Action
	} else if ev.ActionKind != record.Action {
		return OrderJournalEvent{}, fmt.Errorf("authoritative order event seq %d action projection does not match payload", record.EventSeq)
	}
	if ev.TransmitOrigin == "" {
		// Rows written before payload provenance carried the immutable event-log
		// origin only. Hydrate that legacy omission; typed rows must match exactly.
		ev.TransmitOrigin = record.Origin
	} else if ev.TransmitOrigin != record.Origin {
		return OrderJournalEvent{}, fmt.Errorf("authoritative order event seq %d origin projection does not match payload", record.EventSeq)
	}
	if want != record.Scope || ev.Type != record.Type || ev.OrderRef != record.OrderRef || ev.PreviewTokenID != record.PreviewTokenID || int64(ev.ReservedOrderID) != record.ReservedOrderID || int64(ev.PermID) != record.PermID || ev.Status != record.Status {
		return OrderJournalEvent{}, fmt.Errorf("authoritative order event seq %d projection does not match payload", record.EventSeq)
	}
	return ev, nil
}

func decodeOrderJournalLine(raw []byte) (OrderJournalEvent, error) {
	var ev OrderJournalEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return OrderJournalEvent{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return OrderJournalEvent{}, err
	}
	if rawClientID, present := fields["client_id"]; present {
		var clientID *int
		if err := json.Unmarshal(rawClientID, &clientID); err != nil || clientID == nil {
			return OrderJournalEvent{}, fmt.Errorf("client_id must be an integer")
		}
		ev.ClientID = *clientID
		ev.ClientIDPresent = true
	}
	if ev.Version != orderJournalFileVersion {
		return OrderJournalEvent{}, fmt.Errorf("unsupported order journal version %d", ev.Version)
	}
	if err := validateOrderJournalEvent(ev); err != nil {
		return OrderJournalEvent{}, err
	}
	return ev, nil
}

func (s *OrderJournalStore) Summary() (OrderJournalSummary, error) {
	events, err := s.LoadEvents(0)
	if err != nil {
		return OrderJournalSummary{}, err
	}
	var last OrderJournalEvent
	for _, ev := range events {
		last = ev
	}
	var summary OrderJournalSummary
	for _, view := range BuildOrderViews(events) {
		if view.Open {
			summary.OpenOrders++
		}
	}
	if !last.At.IsZero() {
		summary.LastEvent = fmt.Sprintf("%s %s at %s", last.Type, orderJournalEventLabel(last), last.At.Format(time.RFC3339))
	}
	return summary, nil
}

func validateOrderJournalEvent(ev OrderJournalEvent) error {
	if ev.Type == "" {
		return fmt.Errorf("order journal event type is required")
	}
	if ev.Version != orderJournalFileVersion {
		return fmt.Errorf("unsupported order journal version %d", ev.Version)
	}
	if len(ev.AttemptID) > 128 || strings.TrimSpace(ev.AttemptID) != ev.AttemptID {
		return fmt.Errorf("order journal attempt id is invalid")
	}
	if ev.ActionKind != "" && !validOrderActionKind(ev.ActionKind) {
		return fmt.Errorf("order journal action kind %q is invalid", ev.ActionKind)
	}
	if ev.TransmitOrigin != "" && !validOrderTransmitOrigin(ev.TransmitOrigin) {
		return fmt.Errorf("order journal transmit origin %q is invalid", ev.TransmitOrigin)
	}
	if ev.AttemptID != "" && ev.ActionKind == "" {
		return fmt.Errorf("order journal attempt %q requires an action kind", ev.AttemptID)
	}
	if ev.SendDisposition != "" {
		if ev.Type != OrderJournalEventSendError || ev.AttemptID == "" || !validOrderSendDisposition(ev.SendDisposition) {
			return fmt.Errorf("order journal send disposition is invalid")
		}
	}
	if (ev.Type == OrderJournalEventSendCompleted || ev.Type == OrderJournalEventSendError) && ev.AttemptID != "" && ev.ActionKind == "" {
		return fmt.Errorf("typed order send outcome requires an action kind")
	}
	return nil
}

func validOrderActionKind(action corestore.ActionKind) bool {
	switch action {
	case corestore.ActionPlace, corestore.ActionModify, corestore.ActionCancel,
		corestore.ActionPurge, corestore.ActionRestore, corestore.ActionExercise,
		corestore.ActionSmokeCleanup:
		return true
	default:
		return false
	}
}

func validOrderTransmitOrigin(origin corestore.TransmitOrigin) bool {
	switch origin {
	case corestore.OriginAgentCLI, corestore.OriginHumanCLI, corestore.OriginDaemon:
		return true
	default:
		return false
	}
}

func validOrderSendDisposition(disposition ibkrlib.SendDisposition) bool {
	switch disposition {
	case ibkrlib.SendDispositionDefinitelyUnsent,
		ibkrlib.SendDispositionMayHaveWritten,
		ibkrlib.SendDispositionUnknown:
		return true
	default:
		return false
	}
}

func orderJournalEventLabel(ev OrderJournalEvent) string {
	if ev.OrderRef != "" {
		return ev.OrderRef
	}
	if ev.ReservedOrderID != 0 {
		return "order:" + strconv.Itoa(ev.ReservedOrderID)
	}
	if ev.PermID != 0 {
		return "perm:" + strconv.Itoa(ev.PermID)
	}
	return "unknown-order"
}

// KnownOrigin returns a request origin the journal keeps, and nothing for any
// other. This is the one list: the write path journals an origin outside it as
// an agent's (normalizedWriteOrigin), and a read surface shows none instead of
// guessing.
func KnownOrigin(origin string) string {
	switch origin {
	case rpc.OrderOriginAgent, rpc.OrderOriginHumanTTY, rpc.OrderOriginPairedDevice, rpc.OrderOriginDaemonPreAuthorised, rpc.OrderOriginDaemonOwnerQueued,
		rpc.OrderOriginDaemonProtectiveGuard, rpc.OrderOriginDeskAutomatic:
		return origin
	default:
		return ""
	}
}
