// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// IBKR offers no read of an account's trading permissions, so Canary learns
// them from the broker's answer to a preview: a WhatIf the broker accepts
// shows the class enabled, one it refuses for want of permission shows it not
// enabled. The daemon checks futures itself, the index hedge's class, at each
// start and then daily, with a WhatIf of one Micro S&P contract that sends no
// order; every other class is learned from the trader's own previews. An
// order or hedge in a class shown not enabled is refused before the broker,
// and the trading status says so.

const (
	// brokerPermissionsKind is the daemon.db state document of the states.
	brokerPermissionsKind = "broker_permissions"
	// brokerPermissionCheckEvery is how often the daemon checks futures
	// again: daily, the owner's choice.
	brokerPermissionCheckEvery = 24 * time.Hour
	// brokerPermissionLoopEvery is how often the loop looks whether a check
	// is due; brokerPermissionRetryAfter is how long a check that got no
	// answer waits before the next attempt.
	brokerPermissionLoopEvery  = time.Minute
	brokerPermissionRetryAfter = 10 * time.Minute

	brokerPermissionSourceCheck   = "Canary's daily check"
	brokerPermissionSourcePreview = "your preview"
	brokerPermissionCheckOrderRef = "canary-permission-check"
)

var _ = corestore.StoredAs[map[string]brokerPermissionRecord](brokerPermissionsKind)

type brokerPermissionRecord struct {
	State     string    `json:"state"`
	CheckedAt time.Time `json:"checked_at"`
	Source    string    `json:"source"`
	Detail    string    `json:"detail,omitempty"`
}

// brokerPermissionStore keeps the states per broker scope and class in
// daemon.db, so a restart remembers them; the checks of this process are
// kept in memory, so every start checks futures once.
type brokerPermissionStore struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	records  map[string]brokerPermissionRecord
	checked  map[string]time.Time
}

func brokerPermissionKey(scope stateio.BrokerScope, class string) string {
	return scope.KeyAccount() + "|" + scope.Mode + "|" + class
}

func (p *brokerPermissionStore) bindCore(ctx context.Context, core *corestore.Store) error {
	if core == nil {
		return errors.New("broker permission store is not attached")
	}
	records, revision, err := loadBrokerPermissions(ctx, core)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.core, p.revision, p.records = core, revision, records
	p.mu.Unlock()
	return nil
}

func loadBrokerPermissions(ctx context.Context, core *corestore.Store) (map[string]brokerPermissionRecord, int64, error) {
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, brokerPermissionsKind)
	if err != nil || !ok {
		return map[string]brokerPermissionRecord{}, 0, err
	}
	records := map[string]brokerPermissionRecord{}
	if err := json.Unmarshal(doc.JSON, &records); err != nil {
		return nil, 0, fmt.Errorf("decode broker permissions: %w", err)
	}
	return records, doc.Revision, nil
}

// brokerPermissionClass names a contract's permission class, or "" for a
// contract Canary does not track.
func brokerPermissionClass(c rpc.ContractParams) string {
	switch strings.ToUpper(strings.TrimSpace(c.SecType)) {
	case "FUT", rpc.SecTypeFuture:
		return rpc.BrokerPermissionFutures
	case "OPT", rpc.SecTypeOption:
		return rpc.BrokerPermissionOptions
	case "STK", "ETF":
		return rpc.BrokerPermissionStocks
	case "BOND", "BILL":
		return rpc.BrokerPermissionBonds
	}
	return ""
}

// brokerPermissionRefusal reports whether a broker refusal is for want of
// trading permission. IBKR words these several ways; a market-data
// permission is not a trading one.
func brokerPermissionRefusal(message string) bool {
	m := strings.ToUpper(message)
	if strings.Contains(m, "MARKET DATA") {
		return false
	}
	for _, s := range []string{"PERMISSION", "NOT PERMITTED", "NOT ALLOWED TO TRADE", "NOT ELIGIBLE TO TRADE"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func brokerPermissionDetail(message string) string {
	m := strings.Join(strings.Fields(message), " ")
	if r := []rune(m); len(r) > 240 {
		m = string(r[:240]) + "…"
	}
	return m
}

// observe records what one WhatIf showed. An acceptance shows the class
// enabled and a permission refusal not enabled. Any other answer from the
// daily check leaves an enabled state as it was and, while none is known,
// says why; from the trader's preview it shows nothing. A refusal for
// another reason does not confirm a stored denial: the broker weighed the
// order and named no permission. It returns the denial to unknown, so the
// next opening preview reaches the broker again; kept, the denial refused
// every hedge before the broker, and a check the broker keeps refusing on
// price could never lift it.
func (p *brokerPermissionStore) observe(ctx context.Context, scope stateio.BrokerScope, class, source string, w rpc.OrderWhatIfResult, at time.Time) error {
	if class == "" {
		return nil
	}
	rec := brokerPermissionRecord{CheckedAt: at.UTC(), Source: source}
	switch {
	case w.Status == rpc.OrderWhatIfStatusAccepted:
		rec.State = rpc.BrokerPermissionEnabled
	case w.Status == rpc.OrderWhatIfStatusRejected && brokerPermissionRefusal(w.Message):
		rec.State, rec.Detail = rpc.BrokerPermissionNotEnabled, brokerPermissionDetail(w.Message)
	case source != brokerPermissionSourceCheck:
		return nil
	default:
		rec.State, rec.Detail = rpc.BrokerPermissionUnknown, "the check got no answer on permission: "+brokerPermissionDetail(nonEmptyString(w.Message, "no broker answer"))
	}
	key := brokerPermissionKey(scope, class)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.records == nil {
		p.records = map[string]brokerPermissionRecord{}
	}
	// A daily request may finish after a newer explicit preview. Its
	// older evidence must not erase that preview's refusal or acceptance.
	if prev, ok := p.records[key]; ok && rec.CheckedAt.Before(prev.CheckedAt) {
		return nil
	}
	if prev, ok := p.records[key]; ok && rec.State == rpc.BrokerPermissionUnknown && prev.State != rpc.BrokerPermissionUnknown {
		if prev.State != rpc.BrokerPermissionNotEnabled || w.Status != rpc.OrderWhatIfStatusRejected {
			return nil
		}
		rec.Detail = "IBKR refused the check for another reason, so its earlier permission refusal is no longer confirmed: " + brokerPermissionDetail(w.Message)
	}
	p.records[key] = rec
	if p.core == nil {
		return nil
	}
	for range 3 {
		raw, err := json.Marshal(p.records)
		if err != nil {
			return err
		}
		doc, err := p.core.SaveStateDocument(ctx, at, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: brokerPermissionsKind, ExpectedRevision: p.revision, JSON: raw})
		if err == nil {
			p.revision = doc.Revision
			return nil
		}
		if _, conflict := errors.AsType[*corestore.RevisionConflictError](err); !conflict {
			return err
		}
		stored, revision, err := loadBrokerPermissions(ctx, p.core)
		if err != nil {
			return err
		}
		for k, r := range stored {
			if mine, ok := p.records[k]; !ok || r.CheckedAt.After(mine.CheckedAt) {
				p.records[k] = r
			}
		}
		p.revision = revision
	}
	return errors.New("broker permissions kept changing during the write")
}

// view lists the scope's states: futures always, another class once seen.
func (p *brokerPermissionStore) view(scope stateio.BrokerScope) []rpc.BrokerPermission {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []rpc.BrokerPermission
	for _, class := range []string{rpc.BrokerPermissionFutures, rpc.BrokerPermissionOptions, rpc.BrokerPermissionStocks, rpc.BrokerPermissionBonds} {
		rec, ok := p.records[brokerPermissionKey(scope, class)]
		if !ok && class != rpc.BrokerPermissionFutures {
			continue
		}
		out = append(out, brokerPermissionView(class, rec, ok))
	}
	return out
}

func brokerPermissionView(class string, rec brokerPermissionRecord, ok bool) rpc.BrokerPermission {
	v := rpc.BrokerPermission{Class: class, State: rpc.BrokerPermissionUnknown}
	if ok {
		v.State, v.CheckedAt, v.Source, v.Detail = rec.State, rec.CheckedAt, rec.Source, rec.Detail
	}
	switch {
	case v.State == rpc.BrokerPermissionNotEnabled:
		v.Action = "Enable " + class + " under Settings › Trading Permissions in IBKR's account settings; "
		if class == rpc.BrokerPermissionFutures {
			v.Action += "Canary checks again at its next start or within a day."
		} else {
			v.Action += "then request another order preview in Canary to check again."
		}
	case v.State == rpc.BrokerPermissionUnknown && class == rpc.BrokerPermissionFutures:
		v.Action = "Canary checks with a preview once the gateway is connected and trading is on."
	}
	return v
}

// state is one class's state in the scope.
func (p *brokerPermissionStore) state(scope stateio.BrokerScope, class string) rpc.BrokerPermission {
	p.mu.Lock()
	rec, ok := p.records[brokerPermissionKey(scope, class)]
	p.mu.Unlock()
	return brokerPermissionView(class, rec, ok)
}

// due reports whether the daemon should check class now: not yet in this
// process, or a day after its last check.
func (p *brokerPermissionStore) due(scope stateio.BrokerScope, class string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.checked[brokerPermissionKey(scope, class)]
	return !ok || now.Sub(last) >= brokerPermissionCheckEvery
}

// markRetry makes class due again brokerPermissionRetryAfter from now.
func (p *brokerPermissionStore) markRetry(scope stateio.BrokerScope, class string, now time.Time) {
	p.markChecked(scope, class, now.Add(brokerPermissionRetryAfter-brokerPermissionCheckEvery))
}

func (p *brokerPermissionStore) markChecked(scope stateio.BrokerScope, class string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.checked == nil {
		p.checked = map[string]time.Time{}
	}
	p.checked[brokerPermissionKey(scope, class)] = now
}

// brokerPermissionBlocker refuses an order in a class IBKR refused for want
// of permission; nil otherwise, unknown included, since a preview is how the
// state is learned.
func (s *Server) brokerPermissionBlocker(contract rpc.ContractParams) *rpc.TradingBlocker {
	class := brokerPermissionClass(contract)
	if class == "" {
		return nil
	}
	st := s.orders.brokerPermissions.state(s.currentBrokerStateScope(), class)
	if st.State != rpc.BrokerPermissionNotEnabled {
		return nil
	}
	msg := fmt.Sprintf("%s trading is not enabled at IBKR (%s, %s)", strings.ToUpper(class[:1])+class[1:], st.Source, st.CheckedAt.Format(time.RFC3339))
	if st.Detail != "" {
		msg += ": " + st.Detail
	}
	return &rpc.TradingBlocker{Code: rpc.BrokerPermissionNotEnabledCode, Message: msg, Action: st.Action}
}

// noteBrokerPermissionPreview records the class evidence of the trader's own
// preview, attributed to the scope captured before its broker request. An
// accepted reduce or close shows nothing: IBKR lets an account close what it
// holds in a class it may no longer open, so the acceptance cannot show the
// class enabled.
func (s *Server) noteBrokerPermissionPreview(ctx context.Context, scope stateio.BrokerScope, draft rpc.OrderDraft, effect string, w rpc.OrderWhatIfResult, at time.Time) {
	if w.Status == rpc.OrderWhatIfStatusAccepted && (effect == rpc.OrderPositionEffectReduce || effect == rpc.OrderPositionEffectClose) {
		return
	}
	if err := s.orders.brokerPermissions.observe(ctx, scope, brokerPermissionClass(draft.Contract), brokerPermissionSourcePreview, w, at); err != nil {
		s.warnf("broker permissions: %v", err)
	}
}

// An accepted opening preview is class evidence only while its reviewed
// position still proves that direction opens. Unproven evidence leaves the
// remembered class state unchanged; the order's own token and admission gates
// remain authoritative. A rejection needs no opening-position inference.
func (s *Server) noteBoundBrokerPermissionPreview(ctx context.Context, status rpc.TradingStatus, draft rpc.OrderDraft, position orderPositionAuthority, authority *orderPreviewBrokerAuthority, orders protectionOrderSnapshotBinding, w rpc.OrderWhatIfResult, at time.Time) {
	if brokerPermissionClass(draft.Contract) == "" {
		return
	}
	scope := stateio.RecordScope(status.Broker, strings.TrimSpace(status.Account), statusMode(status))
	keep := func() error {
		s.noteBrokerPermissionPreview(ctx, scope, draft, position.Impact.Effect, w, at)
		return nil
	}
	if w.Status != rpc.OrderWhatIfStatusAccepted || orderbook.IsRiskReducing(position.Impact.Effect) {
		_ = keep()
		return
	}
	if authority != nil || s.testSeams.reduceFillSnapshotForTest != nil {
		if err := s.brokerPermissionPositionReceipt(ctx, orders, draft.Contract, position.Impact.Before); err != nil {
			return
		}
	}
	if authority != nil {
		current, ok := authority.connector.CaptureBrokerEvidence()
		if !ok || current.Session != authority.session || current.OrderLifecycleGeneration != orders.generation || current.PortfolioProjectionGeneration != position.Generation {
			return
		}
		_, _ = s.withStableBrokerEvidence(daemonBrokerEvidenceBinding{
			scope: scope, connector: authority.connector, connectorEpoch: authority.connectorEpoch, broker: current,
		}, keep)
		return
	}
	// An explicit test position reader has no physical broker frontier.
	// Re-read that same account and direction to model the bound receipt.
	current, err := s.capturePreviewOrderPositionAuthority(ctx, status, draft.Contract, draft.Action, draft.Quantity)
	if err != nil || current.Generation != position.Generation || !sameOrderPositionImpact(current.Impact, position.Impact) || orders.generation != s.reduceFillBinding().generation {
		return
	}
	_ = keep()
}

// Both daily and requested opening previews corroborate their stream quantity
// with the existing request-correlated, exact-account positions receipt.
func (s *Server) brokerPermissionPositionReceipt(ctx context.Context, binding protectionOrderSnapshotBinding, contract rpc.ContractParams, before float64) error {
	receipt, err := s.orderFillPositionsReceipt(ctx, binding, int(orderPreviewDefaultWait.Milliseconds()))
	if err != nil {
		return err
	}
	quantity, err := exactRiskPositionQuantity(receipt, contract)
	if err != nil || !cachedPositionsMatchBrokerScope(receipt, binding.scope) || math.IsNaN(quantity) || math.IsInf(quantity, 0) || quantity != before {
		return fmt.Errorf("the held position has not caught up with the broker's positions receipt")
	}
	return nil
}

// startBrokerPermissionChecks runs the futures check at start and daily.
func (s *Server) startBrokerPermissionChecks(ctx context.Context) {
	if !s.storage.productionStateDatabase {
		return
	}
	s.storage.macroLoopWG.Go(func() {
		ticker := time.NewTicker(brokerPermissionLoopEvery)
		defer ticker.Stop()
		for {
			if status := s.currentTradingStatus(); status.CanPreview {
				s.checkBrokerPermissions(ctx, status)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

// checkBrokerPermissions checks futures when due: a WhatIf to buy one Micro
// S&P contract at half its price, a limit that cannot fill, that the broker
// evaluates and never works; with a short held, to sell one at twice it. It reports whether it checked.
func (s *Server) checkBrokerPermissions(ctx context.Context, status rpc.TradingStatus) bool {
	scope, now := s.currentBrokerStateScope(), s.nowUTC()
	class := rpc.BrokerPermissionFutures
	if !s.orders.brokerPermissions.due(scope, class, now) {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// unanswered keeps why the check got no answer, logs it once per
	// attempt and retries later: a silent miss would leave futures "not
	// checked yet" with no reason.
	unanswered := func(why string) bool {
		s.orders.brokerPermissions.markRetry(scope, class, now)
		s.infof("broker permissions: futures check got no answer; next attempt in %s: %s", brokerPermissionRetryAfter, why)
		if err := s.orders.brokerPermissions.observe(ctx, scope, class, brokerPermissionSourceCheck, rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusUnavailable, Message: why}, now); err != nil {
			s.warnf("broker permissions: %v", err)
		}
		return false
	}
	authority, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return unanswered(err.Error())
	}
	checkBinding := s.reduceFillBinding()
	if !sameBrokerScope(scope, checkBinding.scope) {
		return unanswered("the broker account or session changed before the permission check")
	}
	if authority != nil {
		statusScope := stateio.RecordScope(status.Broker, strings.TrimSpace(status.Account), statusMode(status))
		if authority.connector != checkBinding.connector || authority.connectorEpoch != checkBinding.connectorEpoch || authority.session != checkBinding.session || !sameBrokerScope(scope, statusScope) {
			return unanswered("the broker account or session changed before the permission check")
		}
	}
	contract, quote, err := s.reduceHedgeFuture(readCtx)
	if err != nil || contract.ConID == 0 {
		return unanswered(fmt.Sprintf("no Micro S&P contract read: %v", err))
	}
	// The check must open: IBKR accepts a close the account may no longer
	// open, so with a short held the buy would show futures enabled
	// whatever the permission. A sale adds to the short instead.
	action, price := rpc.OrderActionBuy, brokerPermissionCheckPrice(hedgeQuotePrice(quote))
	var position orderPositionAuthority
	if authority != nil {
		position, err = s.captureBoundOrderPositionAuthority(readCtx, authority.connector, authority.session, status, contract, action, 1)
	} else {
		position, err = s.capturePreviewOrderPositionAuthority(readCtx, status, contract, action, 1)
	}
	if err != nil {
		return unanswered(fmt.Sprintf("the held %s position could not be read: %v", contract.LocalSymbol, err))
	}
	// A completed fill can precede its streaming portfolio update. Require
	// an exact-account, request-correlated quantity before choosing the
	// opening direction; the existing lifecycle binding also fences a fill
	// arriving during the receipt or the WhatIf. WhatIf callbacks themselves
	// are excluded from that lifecycle frontier by Connector.
	if authority != nil || s.testSeams.reduceFillSnapshotForTest != nil {
		if err := s.brokerPermissionPositionReceipt(readCtx, checkBinding, contract, position.Impact.Before); err != nil {
			return unanswered(err.Error())
		}
	}
	if orderbook.IsRiskReducing(position.Impact.Effect) {
		action, price = rpc.OrderActionSell, brokerPermissionCheckSellPrice(hedgeQuotePrice(quote))
	}
	draft := rpc.OrderDraft{Action: action, Contract: contract, Quantity: 1, OrderType: rpc.OrderTypeLMT,
		LimitPrice: price, TIF: rpc.OrderTIFDay, OrderRef: brokerPermissionCheckOrderRef}
	w, err := s.fetchPreviewWhatIfBound(readCtx, status, draft, orderPreviewDefaultWait, authority)
	if err != nil {
		return unanswered(err.Error())
	}
	if w.Status != rpc.OrderWhatIfStatusAccepted && w.Status != rpc.OrderWhatIfStatusRejected {
		return unanswered(nonEmptyString(w.Message, "the broker returned no preview"))
	}
	// The direction proves opening permission only while the account,
	// socket and structural position receipt remain the ones it was chosen
	// from. Publish under the existing evidence barrier, so a fill cannot
	// turn the probe into a close between this validation and persistence.
	if !s.reduceFillBindingCurrent(checkBinding) {
		return unanswered("the broker account, session or orders changed during the permission check")
	}
	keep := func() error {
		return s.orders.brokerPermissions.observe(ctx, scope, class, brokerPermissionSourceCheck, w, now)
	}
	if authority != nil {
		current, ok := authority.connector.CaptureBrokerEvidence()
		if !ok || current.Session != authority.session || current.OrderLifecycleGeneration != checkBinding.generation || current.PortfolioProjectionGeneration != position.Generation {
			return unanswered("the held position changed during the permission check")
		}
		kept, keepErr := s.withStableBrokerEvidence(daemonBrokerEvidenceBinding{
			scope: scope, connector: authority.connector, connectorEpoch: authority.connectorEpoch, broker: current,
		}, keep)
		if !kept && keepErr == nil {
			return unanswered("the broker account, session or held position changed during the permission check")
		}
		err = keepErr
	} else {
		// Only explicit in-process test seams can have no broker authority.
		// Re-read their receipt in the same direction used for the first read.
		current, readErr := s.capturePreviewOrderPositionAuthority(readCtx, status, contract, rpc.OrderActionBuy, 1)
		if readErr != nil || current.Generation != position.Generation || !sameOrderPositionImpact(current.Impact, position.Impact) {
			return unanswered("the held position changed during the permission check")
		}
		err = keep()
	}
	s.orders.brokerPermissions.markChecked(scope, class, now)
	s.infof("broker permissions: futures check %s: %s", w.Status, brokerPermissionDetail(nonEmptyString(w.Message, "no broker text")))
	if err != nil {
		s.warnf("broker permissions: %v", err)
	}
	return true
}

// brokerPermissionCheckPrice is half the future's price on its 0.25 tick,
// at least one tick: a buy limit far below the market.
func brokerPermissionCheckPrice(price float64) float64 {
	return max(0.25, math.Floor(price/2/0.25)*0.25)
}

// brokerPermissionCheckSellPrice is twice the future's price on its 0.25
// tick: a sell limit far above the market.
func brokerPermissionCheckSellPrice(price float64) float64 {
	return max(0.25, math.Ceil(price*2/0.25)*0.25)
}
