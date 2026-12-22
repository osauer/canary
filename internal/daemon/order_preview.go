// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	orderPreviewTokenVersion = 4
	orderPreviewTokenPrefix  = "ibkrp4"
	orderPreviewTokenTTL     = 10 * time.Minute
	orderPreviewKeyBytes     = 32
	orderPreviewDefaultWait  = 5 * time.Second
	orderPreviewMaxWait      = 3 * time.Minute
)

type orderPreviewTokenPayload struct {
	OptionExitEconomics *rpc.OptionExitEconomicEvidence `json:"option_exit_economics,omitempty"`
	Version             int                             `json:"version"`
	AuthorityEpoch      string                          `json:"authority_epoch"`
	SignerGeneration    int64                           `json:"signer_generation"`
	TokenID             string                          `json:"token_id"`
	Scope               string                          `json:"scope"`
	IssuedAt            time.Time                       `json:"issued_at"`
	ExpiresAt           time.Time                       `json:"expires_at"`
	Mode                string                          `json:"mode"`
	Account             string                          `json:"account"`
	Endpoint            string                          `json:"endpoint"`
	ClientID            int                             `json:"client_id"`
	Draft               rpc.OrderDraft                  `json:"draft"`
	Quote               rpc.OrderQuoteSnapshot          `json:"quote"`
	Position            rpc.OrderPositionImpact         `json:"position"`
	// HandPlaced marks a preview the owner asked for by hand; the send and
	// the modify ask the uncovered-short rule again for it.
	HandPlaced               bool                                  `json:"hand_placed,omitempty"`
	PortfolioGeneration      uint64                                `json:"portfolio_generation"`
	PortfolioAccount         string                                `json:"portfolio_account"`
	PortfolioEvidenceAt      time.Time                             `json:"portfolio_evidence_at"`
	BaseCurrency             string                                `json:"base_currency"`
	BaseCurrencyProvenance   ibkrlib.AccountBaseCurrencyProvenance `json:"base_currency_provenance"`
	TradingControlGeneration uint64                                `json:"trading_control_generation"`
	Notional                 float64                               `json:"notional"`
	NotionalAuthority        orderNotionalAuthority                `json:"notional_authority"`
	WhatIf                   rpc.OrderWhatIfResult                 `json:"what_if"`
	WhatIfStatus             string                                `json:"what_if_status,omitempty"`
	Replace                  orderPreviewReplaceTarget             `json:"replace"`
	ExerciseKey              string                                `json:"exercise_key,omitempty"`
	ExerciseRevision         string                                `json:"exercise_revision,omitempty"`
	ExerciseUnderlying       rpc.ContractParams                    `json:"exercise_underlying,omitzero"`
}

type orderPreviewReplaceTarget struct {
	EntryLink       *rpc.StockEntryLink `json:"entry_link,omitempty"`
	FixedStopPrice  float64             `json:"fixed_stop_price,omitempty"`
	OrderRef        string              `json:"order_ref,omitempty"`
	ReservedOrderID int                 `json:"reserved_order_id,omitempty"`
	PermID          int                 `json:"perm_id,omitempty"`
	ClientID        int                 `json:"client_id,omitempty"`
	Account         string              `json:"account,omitempty"`
	Endpoint        string              `json:"endpoint,omitempty"`
	Mode            string              `json:"mode,omitempty"`
	Status          string              `json:"status,omitempty"`
	LifecycleStatus string              `json:"lifecycle_status,omitempty"`
	ConID           int                 `json:"con_id,omitempty"`
	Symbol          string              `json:"symbol,omitempty"`
	SecType         string              `json:"sec_type,omitempty"`
	Exchange        string              `json:"exchange,omitempty"`
	PrimaryExch     string              `json:"primary_exchange,omitempty"`
	Currency        string              `json:"currency,omitempty"`
	LocalSymbol     string              `json:"local_symbol,omitempty"`
	TradingClass    string              `json:"trading_class,omitempty"`
	Expiry          string              `json:"expiry,omitempty"`
	Strike          float64             `json:"strike,omitempty"`
	Right           string              `json:"right,omitempty"`
	Multiplier      int                 `json:"multiplier,omitempty"`
	OrderType       string              `json:"order_type,omitempty"`
	TIF             string              `json:"tif,omitempty"`
	TriggerMethod   int                 `json:"trigger_method,omitempty"`
	Quantity        float64             `json:"quantity,omitempty"`
	Filled          float64             `json:"filled,omitempty"`
	Remaining       float64             `json:"remaining,omitempty"`
	LimitPrice      float64             `json:"limit_price,omitempty"`
	Trail           *rpc.OrderTrailSpec `json:"trail,omitempty"`
	OutsideRTH      bool                `json:"outside_rth,omitempty"`
}

type orderTokenSigner struct {
	key              []byte
	now              func() time.Time
	mu               sync.RWMutex
	authorityEpoch   string
	signerGeneration int64
}

// orderTokenKeyPathForDatabase keeps test/offline authorities self-contained:
// a custom daemon.db can never create or read the production state-root key.
// The production default database naturally resolves to the same XDG sibling.
func orderTokenKeyPathForDatabase(databasePath string) (string, error) {
	databasePath = strings.TrimSpace(databasePath)
	if databasePath == "" {
		return "", fmt.Errorf("daemon authority database path is empty")
	}
	return filepath.Join(filepath.Dir(databasePath), "order-preview-key-v2"), nil
}

func newOrderTokenSigner(path string, now func() time.Time) (*orderTokenSigner, error) {
	key, err := loadOrCreateOrderTokenKey(path)
	if err != nil {
		return nil, err
	}
	// Standalone construction is used by focused unit tests. The daemon binds
	// these fields to daemon.db's head before it serves any preview request.
	return &orderTokenSigner{key: key, now: now, authorityEpoch: "standalone", signerGeneration: 1}, nil
}

func (s *orderTokenSigner) bindAuthority(authorityEpoch string, signerGeneration int64) error {
	if s == nil || len(s.key) == 0 {
		return fmt.Errorf("order preview token signer is not configured")
	}
	authorityEpoch = strings.TrimSpace(authorityEpoch)
	if authorityEpoch == "" || signerGeneration < 1 {
		return fmt.Errorf("order preview token authority identity is invalid")
	}
	s.mu.Lock()
	s.authorityEpoch = authorityEpoch
	s.signerGeneration = signerGeneration
	s.mu.Unlock()
	return nil
}

func (s *orderTokenSigner) authorityIdentity() (string, int64) {
	if s == nil {
		return "", 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.authorityEpoch, s.signerGeneration
}

func loadOrCreateOrderTokenKey(path string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("order preview token key path is empty")
	}
	data, err := os.ReadFile(path)
	if err == nil {
		key, decErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(data)))
		if decErr != nil {
			return nil, fmt.Errorf("decode order preview token key: %w", decErr)
		}
		if len(key) != orderPreviewKeyBytes {
			return nil, fmt.Errorf("order preview token key has %d bytes, want %d", len(key), orderPreviewKeyBytes)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read order preview token key: %w", err)
	}
	key := make([]byte, orderPreviewKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate order preview token key: %w", err)
	}
	encoded := []byte(base64.RawURLEncoding.EncodeToString(key) + "\n")
	if err := stateio.WritePrivateStateAtomic(path, encoded); err != nil {
		return nil, fmt.Errorf("write order preview token key: %w", err)
	}
	return key, nil
}

func (s *orderTokenSigner) mint(payload orderPreviewTokenPayload) (token string, tokenID string, expiresAt time.Time, err error) {
	if s == nil || len(s.key) == 0 {
		return "", "", time.Time{}, fmt.Errorf("order preview token signer is not configured")
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	tokenID = payload.TokenID
	if tokenID == "" {
		tokenID, err = randomTokenID()
		if err != nil {
			return "", "", time.Time{}, err
		}
	}
	payload.Version = orderPreviewTokenVersion
	payload.AuthorityEpoch, payload.SignerGeneration = s.authorityIdentity()
	if payload.AuthorityEpoch == "" || payload.SignerGeneration < 1 {
		return "", "", time.Time{}, fmt.Errorf("order preview token authority identity is unavailable")
	}
	payload.TokenID = tokenID
	if payload.Scope == "" {
		payload.Scope = rpc.OrderTokenScopePlace
	}
	switch payload.Scope {
	case rpc.OrderTokenScopePlace, rpc.OrderTokenScopeModify, rpc.OrderTokenScopeExercise, rpc.OrderTokenScopeStrategy, rpc.OrderTokenScopeProtectedAdd, rpc.OrderTokenScopeStage:
	default:
		return "", "", time.Time{}, fmt.Errorf("unsupported order preview token scope %q", payload.Scope)
	}
	payload.IssuedAt = now
	if payload.ExpiresAt.IsZero() {
		payload.ExpiresAt = now.Add(orderPreviewTokenTTL)
	}
	expiresAt = payload.ExpiresAt
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("marshal order preview token: %w", err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(body))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return orderPreviewTokenPrefix + "." + body + "." + sig, tokenID, expiresAt, nil
}

func (s *orderTokenSigner) verify(token string) (orderPreviewTokenPayload, error) {
	if s == nil || len(s.key) == 0 {
		return orderPreviewTokenPayload{}, fmt.Errorf("order preview token signer is not configured")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != orderPreviewTokenPrefix {
		return orderPreviewTokenPayload{}, fmt.Errorf("invalid order preview token shape")
	}
	body := parts[1]
	wantMAC := hmac.New(sha256.New, s.key)
	wantMAC.Write([]byte(body))
	wantSig := wantMAC.Sum(nil)
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return orderPreviewTokenPayload{}, fmt.Errorf("decode order preview token signature: %w", err)
	}
	if !hmac.Equal(gotSig, wantSig) {
		return orderPreviewTokenPayload{}, fmt.Errorf("invalid order preview token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return orderPreviewTokenPayload{}, fmt.Errorf("decode order preview token payload: %w", err)
	}
	var payload orderPreviewTokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return orderPreviewTokenPayload{}, fmt.Errorf("decode order preview token payload: %w", err)
	}
	if payload.Version != orderPreviewTokenVersion {
		return orderPreviewTokenPayload{}, fmt.Errorf("unsupported order preview token version %d", payload.Version)
	}
	authorityEpoch, signerGeneration := s.authorityIdentity()
	if payload.AuthorityEpoch != authorityEpoch || payload.SignerGeneration != signerGeneration {
		return orderPreviewTokenPayload{}, fmt.Errorf("order preview token belongs to signer generation %d in a different authority epoch", payload.SignerGeneration)
	}
	switch payload.Scope {
	case rpc.OrderTokenScopePlace, rpc.OrderTokenScopeModify, rpc.OrderTokenScopeExercise, rpc.OrderTokenScopeStrategy, rpc.OrderTokenScopeProtectedAdd, rpc.OrderTokenScopeStage:
	default:
		return orderPreviewTokenPayload{}, fmt.Errorf("unsupported order preview token scope %q", payload.Scope)
	}
	if payload.WhatIf.Status == "" && payload.WhatIfStatus != "" {
		payload.WhatIf.Status = payload.WhatIfStatus
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	if !payload.ExpiresAt.IsZero() && !now.Before(payload.ExpiresAt) {
		return orderPreviewTokenPayload{}, fmt.Errorf("order preview token expired at %s", payload.ExpiresAt.Format(time.RFC3339))
	}
	return payload, nil
}

// randomTokenID returns 16 random bytes as base64url. It never starts with a
// dash: IDs travel as bare command-line arguments, where a leading dash reads
// as a flag and the record it names could not be cancelled.
func randomTokenID() (string, error) {
	for {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("generate order preview token id: %w", err)
		}
		if id := base64.RawURLEncoding.EncodeToString(b[:]); id[0] != '-' {
			return id, nil
		}
	}
}

func (s *Server) handleOrderPreview(ctx context.Context, req *rpc.Request) (*rpc.OrderPreviewResult, error) {
	var p rpc.OrderPreviewParams
	if err := decodeFor(api.OrderPreview, req.Params, &p); err != nil {
		return nil, err
	}
	p.HandPlaced = true
	return s.previewOrder(ctx, p)
}

func (s *Server) previewOrder(ctx context.Context, p rpc.OrderPreviewParams) (*rpc.OrderPreviewResult, error) {
	if s == nil {
		return nil, ErrTradingDisabled
	}
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	status := s.tradingStatus(ep)
	if p.Stage {
		// A staging review runs on the staging gate: the account staging is
		// tied to stands in where config.toml does not enable trading.
		var err error
		if status, err = s.stagingStatusForReview(ep); err != nil {
			return nil, refusePreviewCode(orderStagingRefusedCode, err)
		}
	}
	if status.Mode == config.TradingModeDisabled {
		return nil, refusePreviewCode("trading_disabled", fmt.Errorf("%w: set [trading].mode to paper or live before order preview", ErrTradingDisabled))
	}
	if status.Blocked {
		return nil, refusePreview(fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(status.Blockers)), status.Blockers...)
	}
	if s.orders.orderTokens == nil {
		return nil, refusePreviewCode(previewTokenUnavailableCode, fmt.Errorf("%w: order preview token signer is unavailable", ErrTradingDisabled))
	}
	scope := rpc.OrderTokenScopePlace
	var replaceView rpc.OrderView
	replaceID := strings.TrimSpace(p.ReplaceID)
	if replaceID != "" {
		if !status.CanWrite {
			return nil, fmt.Errorf("%w: broker modify is not available", ErrTradingDisabled)
		}
		view, err := s.openOrderViewForWrite(replaceID, status)
		if err != nil {
			return nil, err
		}
		if !view.ModifyEligible {
			return nil, errBadRequest("replacement preview target is not modify-eligible")
		}
		if view.ConID <= 0 {
			return nil, errBadRequest("replacement preview target has no exact positive contract identity")
		}
		scope = rpc.OrderTokenScopeModify
		replaceView = view
	}
	if p.Stage {
		if scope != rpc.OrderTokenScopePlace {
			return nil, errBadRequest("a staged order is always a new order; change an existing one in TWS")
		}
		if err := validateStageOrderRequest(p); err != nil {
			return nil, err
		}
		scope = rpc.OrderTokenScopeStage
	}

	_, tradingControlGeneration := s.effectiveTradingControlSnapshot()
	action, err := normalizeOrderAction(p.Action)
	if err != nil {
		return nil, err
	}
	// A bond named by identifier (bond-orders.md) resolves its contract and
	// quantity from the line on the broker session below.
	var bondRequest *previewBondRequest
	var contract rpc.ContractParams
	if p.BondOrder != nil {
		req, err := validatePreviewBondRequest(p, scope == rpc.OrderTokenScopeModify)
		if err != nil {
			return nil, err
		}
		bondRequest = &req
		contract = rpc.ContractParams{SecType: req.secType, Exchange: "SMART", Currency: req.currency}
	} else {
		contract, err = normalizePreviewContract(p.Contract)
		if err != nil {
			return nil, err
		}
		if p.Quantity <= 0 {
			return nil, errBadRequest("quantity must be positive")
		}
	}
	isBond := ibkrlib.IsBillOrBond(contract.SecType)
	if isBond && bondRequest == nil {
		if err := validatePreviewBondParams(p, scope == rpc.OrderTokenScopeModify); err != nil {
			return nil, err
		}
	}
	isFX := strings.EqualFold(contract.SecType, "CASH")
	switch {
	case isFX:
		if err := validatePreviewFXParams(p, scope == rpc.OrderTokenScopeModify); err != nil {
			return nil, err
		}
	case p.FX != nil:
		return nil, errBadRequest("conversion terms apply to a CASH preview only")
	}
	if scope == rpc.OrderTokenScopeModify {
		contract = modifyContractForView(replaceView, contract)
	}
	if err := s.previewMarketClosedRefusal(contract, p.OrderType, p.Strategy, p.LimitPrice, p.Trail, s.orderNow()); err != nil {
		return nil, err
	}
	if err := s.outsideHoursRefusal(contract, p.OrderType, p.OutsideRTH || (scope == rpc.OrderTokenScopeModify && replaceView.OutsideRTH), s.orderNow()); err != nil {
		return nil, err
	}
	if isFX {
		if err := currencyLevelingSessionRefusal(s.orderNow()); err != nil {
			return nil, err
		}
	}
	isFuture := strings.EqualFold(contract.SecType, "FUT")
	if isFuture {
		if err := s.indexFutureSessionRefusal(s.orderNow()); err != nil {
			return nil, err
		}
	}
	timeout := orderPreviewTimeout(p.TimeoutMs)
	previewAuthority, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return nil, previewStageRefusal("gateway_unavailable", err)
	}
	var bondTerms *rpc.OrderBondTerms
	var bondRules ibkrlib.BondOrderRules
	if isBond {
		var terms rpc.OrderBondTerms
		var session *rpc.BondSession
		if bondRequest != nil {
			var quantity int
			contract, terms, bondRules, session, quantity, err = s.resolvePreviewBondRequest(ctx, previewAuthority, action, *bondRequest, min(timeout, bondDetailsWait))
			p.Quantity = quantity
		} else {
			contract, terms, bondRules, session, err = s.resolvePreviewBondContract(ctx, previewAuthority, contract, *p.Bond, min(timeout, bondDetailsWait))
		}
		if err != nil {
			return nil, previewStageRefusal(previewContractUnresolvedCode, err)
		}
		if err := bondSessionRefusal(session, s.orderNow()); err != nil {
			return nil, err
		}
		terms.FaceValue = float64(p.Quantity) * terms.FacePerUnit
		bondTerms = &terms
	} else {
		contract, err = s.resolvePreviewOrderContract(ctx, previewAuthority, contract, min(timeout, previewMinTickTimeout))
		if err != nil {
			return nil, previewStageRefusal(previewContractUnresolvedCode, err)
		}
		if err := s.outsideHoursRefusal(contract, p.OrderType, p.OutsideRTH || (scope == rpc.OrderTokenScopeModify && replaceView.OutsideRTH), s.orderNow()); err != nil {
			return nil, err
		}
	}
	if contract.MinTick <= 0 && previewAuthority == nil && !isBond {
		// Socket-free unit seams retain the historical helper. Production uses
		// the min tick returned by the exact session-bound resolver and lets
		// pricing's static grid handle an explicitly omitted broker MinTick.
		contract.MinTick = s.resolveContractMinTick(ctx, contract, previewMinTickTimeout)
	}
	// Position impact resolves before the size caps so sell-side apparent exits
	// can also pass the worst-case short/STO gates. The notional and option
	// quantity caps are applied by validateOrderRiskAuthority, which also
	// grants the only exemptions from them. A delta-reducing exit, a
	// protective stock exit, a cash-sweep bill up to the sweep's own cap and
	// an index future that passes its own rule are exempt from the notional
	// cap; only the delta-reducing exit is also exempt from the option
	// quantity cap. The two exit exemptions hold only when a current
	// all-client open-order snapshot (reqAllOpenOrders) shows this order and
	// every other working order in its direction staying within the held
	// line.
	permissionBinding := s.reduceFillBinding()
	var positionAuthority orderPositionAuthority
	if previewAuthority != nil {
		positionAuthority, err = s.captureBoundOrderPositionAuthority(ctx, previewAuthority.connector, previewAuthority.session, status, contract, action, p.Quantity)
	} else {
		positionAuthority, err = s.capturePreviewOrderPositionAuthority(ctx, status, contract, action, p.Quantity)
	}
	if err != nil {
		return nil, previewStageRefusal(previewPositionUnavailableCode, err)
	}
	position := positionAuthority.Impact
	orderType := strings.ToUpper(strings.TrimSpace(p.OrderType))
	if orderType == "" {
		orderType = rpc.OrderTypeLMT
	}
	fixedChild := scope == rpc.OrderTokenScopeModify && orderType == "STP" && replaceView.EntryLink != nil && replaceView.EntryState == "active"
	if !previewSupportedOrderType(orderType) && !fixedChild {
		return nil, errBadRequest("order preview supports LMT, TRAIL, and TRAIL LIMIT orders only")
	}
	if p.AdaptivePriority != "" && (orderType != rpc.OrderTypeLMT || !slices.Contains([]string{"Normal", "Patient", "Urgent"}, p.AdaptivePriority)) {
		return nil, errBadRequest("Adaptive requires a limit order and Normal, Patient, or Urgent priority")
	}
	if refusal := adaptiveRefusal(contract); p.AdaptivePriority != "" && refusal != "" {
		return nil, errBadRequest(refusal)
	}
	tif := strings.ToUpper(strings.TrimSpace(p.TIF))
	if tif == "" && scope == rpc.OrderTokenScopeModify {
		// Modify previews freeze TIF to the open order; defaulting to DAY here
		// would reject every GTC protective-trail replacement at the draft gate.
		tif = strings.ToUpper(strings.TrimSpace(replaceView.TIF))
	}
	if tif == "" {
		tif = rpc.OrderTIFDay
	}
	if tif != rpc.OrderTIFDay && !(tif == rpc.OrderTIFGTC && (isTrailOrderType(orderType) || fixedChild)) {
		return nil, errBadRequest("order preview supports DAY time-in-force, or GTC for TRAIL and TRAIL LIMIT orders")
	}
	triggerMethod, err := previewOrderTriggerMethod(orderType, contract, p.TriggerMethod)
	if err != nil {
		return nil, err
	}
	if scope == rpc.OrderTokenScopeModify && p.TriggerMethod == rpc.OrderTriggerMethodDefault {
		triggerMethod = replaceView.TriggerMethod
	}
	if isFuture {
		if err := indexFuturePreviewRefusal(p, scope, action, orderType, tif, position); err != nil {
			return nil, err
		}
	}
	if isFuture {
		if b := s.brokerPermissionBlocker(contract); b != nil && position.Effect != rpc.OrderPositionEffectReduce && position.Effect != rpc.OrderPositionEffectClose {
			return nil, refusePreview(errBadRequest(b.Message), *b)
		}
	}

	var quote rpc.OrderQuoteSnapshot
	switch {
	case isFX:
		quote, err = s.fetchPreviewFXQuote(ctx, previewAuthority, contract, timeout)
	case !fixedChild && !isBond && previewPricesFromSides(p):
		quote, err = s.fetchPreviewSidesQuote(ctx, contract, timeout, previewAuthority)
	default:
		quote, err = s.fetchPreviewQuoteBound(ctx, contract, timeout, previewAuthority)
	}
	if err != nil {
		return nil, previewStageRefusal(previewQuoteUnavailableCode, err)
	}
	var strategy string
	var limit, notionalPrice float64
	var trail *rpc.OrderTrailSpec
	var fxTerms *rpc.OrderFXTerms
	var allowance *rpc.OrderAllowanceLimit
	switch {
	case fixedChild:
		if p.LimitPrice != nil || p.Trail != nil || p.Bounded != nil || p.Allowance != nil {
			return nil, errBadRequest("attached stop replacement changes quantity only")
		}
		strategy = rpc.OrderStrategyBrokerTrail
		notionalPrice, err = trailQuoteReferencePrice(action, quote)
	case isFX:
		strategy = rpc.OrderStrategyBoundedLimit
		limit, err = fxBoundedLimitPrice(action, contract.MinTick, quote, p.FX.MaxSlippageBP)
		notionalPrice = limit
		fxTerms = rpc.CloneOrderFXTerms(p.FX)
		fxTerms.Bid, fxTerms.Ask = cloneFloat64Ptr(quote.Bid), cloneFloat64Ptr(quote.Ask)
	case isBond:
		strategy = rpc.OrderStrategyPatientLimit
		limit, err = bondPatientLimitPrice(action, contract.MinTick, quote)
		notionalPrice = limit
	case p.Allowance != nil || strings.EqualFold(strings.TrimSpace(p.Strategy), rpc.OrderStrategyAllowanceLimit):
		if orderType != rpc.OrderTypeLMT || p.Trail != nil || p.Bounded != nil {
			err = errBadRequest("allowance-limit strategy prices LMT orders only")
			break
		}
		strategy = rpc.OrderStrategyAllowanceLimit
		var reference float64
		limit, reference, err = allowanceLimitPrice(action, p.Allowance, p.LimitPrice, contract, quote)
		notionalPrice = limit
		if err == nil {
			allowance = &rpc.OrderAllowanceLimit{Pct: p.Allowance.Pct, Reference: reference}
		}
	case p.Bounded == nil && !strings.EqualFold(strings.TrimSpace(p.Strategy), rpc.OrderStrategyBoundedLimit):
		strategy, limit, trail, notionalPrice, err = previewOrderPricing(action, orderType, p.Strategy, p.LimitPrice, p.Trail, contract, quote)
	case orderType != rpc.OrderTypeLMT || p.Trail != nil:
		err = errBadRequest("bounded-limit strategy prices LMT orders only")
	default:
		strategy = rpc.OrderStrategyBoundedLimit
		limit, err = boundedLimitPrice(action, p.Bounded, p.LimitPrice, contract, quote)
		notionalPrice = limit
	}
	if err != nil {
		return nil, err
	}
	notional := float64(p.Quantity) * notionalPrice * float64(contractMultiplier(contract))
	if isBond {
		// Built through the one bond order shape, which refuses a quantity off
		// the line's size grid or a price off its minimum tick.
		if _, _, err := ibkrlib.NewBondLimitOrder(*previewIBKRContract(contract), bondRules, action, p.Quantity, limit); err != nil {
			return nil, refusePreviewCode(previewBondOrderInvalidCode, errBadRequest(err.Error()))
		}
		// A buy named by identifier also pays accrued interest, bounded by
		// one year of coupon (zero on a sweep row and on a sale).
		notional = bondOrderNotional(p.Quantity, bondTerms, limit) + bondTerms.AccruedBound
		if action == rpc.OrderActionBuy {
			if err := bondBuyYieldRefusal(limit, bondTerms, s.orderNow()); err != nil {
				return nil, err
			}
			bondBuyRateRisk(bondTerms, limit, contract.Currency, s.orderNow())
		}
	}

	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	draft := rpc.OrderDraft{
		AttachedStop:     p.AttachedStop,
		AdaptivePriority: p.AdaptivePriority,
		Action:           action,
		Contract:         contract,
		Quantity:         p.Quantity,
		OrderType:        orderType,
		LimitPrice:       limit,
		Trail:            trail,
		TriggerMethod:    triggerMethod,
		TIF:              tif,
		OutsideRTH:       p.OutsideRTH,
		Strategy:         strategy,
		OrderRef:         previewOrderRef(now),
		OpenClose:        orderOpenCloseForEffect(position.Effect),
		Source:           strings.TrimSpace(p.Source),
		RegisterEntry:    p.RegisterEntry,
		Bond:             bondTerms,
		FX:               fxTerms,
		Allowance:        allowance,
	}
	if fixedChild {
		draft.EntryLink = replaceView.EntryLink
		draft.FixedStopPrice = replaceView.FixedStopPrice
		draft.OpenClose = "C"
	}
	if scope == rpc.OrderTokenScopeModify {
		if err := s.validateModifyDraft(replaceView, draft); err != nil {
			return nil, err
		}
		// Position-mismatch gate: position.Before is this preview's fresh
		// positions read (the preview already failed closed above if
		// positions were unavailable).
		if err := s.validateProtectiveModifyQuantity(replaceView, draft, position.Before); err != nil {
			return nil, err
		}
	}
	notionalAuthority, err := s.captureOrderNotionalAuthority(ctx, previewAuthority, notional, contract.Currency, positionAuthority.BaseCurrency, timeout)
	if err != nil {
		return nil, previewStageRefusal(previewNotionalUnavailableCode, err)
	}
	var replaceTarget orderPreviewReplaceTarget
	if scope == rpc.OrderTokenScopeModify {
		replaceTarget = replaceTargetFromView(replaceView)
	}
	exitInventory := s.captureProtectiveExitInventory(ctx, status, draft, position, replaceTarget)
	limits := s.orderLimitsInForceForPreview(ctx, positionAuthority.BaseCurrency)
	if err := s.uncoveredShortRefusal(ctx, status, draft, position, p.HandPlaced, replaceTarget); err != nil {
		return nil, err
	}
	deltaEvidence := s.captureDeltaReductionEvidence(ctx, status, draft, position, limits, notionalAuthority)
	if err := validateOrderRiskAuthority(limits, draft, position, notionalAuthority, positionAuthority.BaseCurrency, exitInventory, deltaEvidence); err != nil {
		return nil, refusePreview(errBadRequest(err.Error()), orderRiskLimitBlocker(limits, err))
	}
	mandateDraft := draft
	if scope == rpc.OrderTokenScopeModify {
		mandateDraft.OrderRef = replaceView.OrderRef
	}
	// Read broker inventory and correlated fill quantities outside the wire lock.
	if _, err := s.prepareMandatePremium(ctx, mandateDraft, position); err != nil {
		return nil, refusePreview(errBadRequest("Mandate premium: "+err.Error()), rpc.TradingBlocker{Code: rpc.MandatePremiumBlockerCode, Message: "Mandate premium: " + err.Error(), Action: "Refresh orders and positions before adding option premium."})
	}
	brake, brakeWarnings := s.riskPolicyBrakeFor(mandateDraft, position, scope == rpc.OrderTokenScopeStage)
	if brake != nil {
		return nil, refusePreview(errBadRequest(brake.Message), *brake)
	}
	mandateBlocker, mandateWarning := s.mandateBudgetJudgement(mandateDraft, position)
	if mandateBlocker != nil {
		return nil, refusePreview(errBadRequest(mandateBlocker.Message), *mandateBlocker)
	}
	permissionAt := s.nowUTC()
	var whatIf rpc.OrderWhatIfResult
	if scope == rpc.OrderTokenScopeModify {
		whatIf, err = s.fetchModifyPreviewWhatIfBound(ctx, status, replaceView, draft, timeout, previewAuthority)
	} else {
		whatIf, err = s.fetchPreviewWhatIfBound(ctx, status, draft, timeout, previewAuthority)
	}
	if err != nil {
		return nil, previewStageRefusal(previewWhatIfFailedCode, err)
	}
	if scope == rpc.OrderTokenScopeStage {
		if err := validateStageOrderDraft(draft); err != nil {
			return nil, err
		}
		if waiting, ok := s.orders.orderStaging.snapshot().waitingFor(draft.Contract.Symbol, draft.Contract.Currency, status.Account, s.orderNow()); ok {
			return nil, refusePreviewCode(orderStagingRefusedCode, errStagedSameUnderlying(waiting))
		}
	} else if stagedRefusalApplies(p.HandPlaced, scope, draft.Source) {
		if err := s.handPlacedStagedRefusal(draft, scope, replaceView.Quantity); err != nil {
			return nil, refusePreviewCode(stagedOrderWaitingCode, errBadRequest(err.Error()))
		}
	}
	if previewAuthority != nil && !s.orderPreviewBrokerAuthorityCurrent(previewAuthority) {
		return nil, refusePreviewCode(previewBrokerSessionChangedCode, fmt.Errorf("%w: broker session changed during permission preview", ErrTradingDisabled))
	}
	// Non-futures permissions are learned only from requested previews. Let
	// their fresh WhatIf answer replace an old denial before applying it;
	// an inconclusive answer keeps the denial and cannot mint a token.
	// Modification previews supply the same permission evidence; an
	// accepted reduce or close supplies none.
	s.noteBoundBrokerPermissionPreview(ctx, status, draft, positionAuthority, previewAuthority, permissionBinding, whatIf, permissionAt)
	if b := s.brokerPermissionBlocker(contract); b != nil && position.Effect != rpc.OrderPositionEffectReduce && position.Effect != rpc.OrderPositionEffectClose {
		return nil, refusePreview(errBadRequest(b.Message), *b)
	}
	if bondRequest != nil && action == rpc.OrderActionBuy && whatIf.Status == rpc.OrderWhatIfStatusAccepted {
		// The order unit is an assumption (A5); the broker's own margin figure
		// must agree with the order's value before a token is minted.
		if message, ok := bondWhatIfUnitCheck(whatIf, bondTerms, notional, notionalAuthority.BaseNotional, contract.Currency, positionAuthority.BaseCurrency); !ok {
			return nil, refusePreview(errBadRequest(message), rpc.TradingBlocker{Code: previewBondUnitMismatchCode, Message: message,
				Action: "Do not buy: the bond's order unit may not be what Canary assumes. Keep the preview output for the fix."})
		}
	}
	if p.Add || s.stockAddRequired(draft, position) {
		if scope != rpc.OrderTokenScopePlace && scope != rpc.OrderTokenScopeStage {
			return nil, errBadRequest("An Add order needs a new exact review; modification is not supported")
		}
		evidence, addErr := s.validateStockAddDraft(ctx, draft, whatIf)
		if addErr != nil {
			return nil, refusePreviewCode("stock_add_held", addErr)
		}
		if evidence.input.CurrentQuantity != position.Before {
			return nil, refusePreviewCode("stock_add_changed", fmt.Errorf("position changed while preparing Add"))
		}
		draft.Add = &evidence.review
		if scope == rpc.OrderTokenScopeStage && len(draft.Add.Plan.Warnings) > 0 {
			// A placed Add needs its warnings acknowledged by the person; a
			// staged one has nobody to ask before it is written.
			return nil, refusePreviewCode(orderStagingRefusedCode, fmt.Errorf("%w: this buy adds to a position and its review carries warnings; place it yourself in TWS", errStagingRefused))
		}
	}
	if p.AttachedStop != nil {
		if scope != rpc.OrderTokenScopePlace || draft.Add == nil {
			return nil, errBadRequest("attached stop requires a new stock Add review")
		}
		if err := s.validateProtectedStockAdd(ctx, previewAuthority, draft); err != nil {
			return nil, err
		}
		scope = rpc.OrderTokenScopeProtectedAdd
	}
	if previewAuthority != nil && !s.orderPreviewBrokerAuthorityCurrent(previewAuthority) {
		return nil, refusePreviewCode(previewBrokerSessionChangedCode, fmt.Errorf("%w: broker session changed before preview token mint", ErrTradingDisabled))
	}
	if _, currentControlGeneration := s.effectiveTradingControlSnapshot(); currentControlGeneration != tradingControlGeneration {
		return nil, refusePreviewCode(tradingControlsChangedBlockerCode, fmt.Errorf("%w: trading controls changed during preview; refresh and retry", ErrTradingDisabled))
	}
	token, tokenID, expiresAt, err := s.orders.orderTokens.mint(orderPreviewTokenPayload{
		Scope:                    scope,
		Mode:                     status.Mode,
		Account:                  status.Account,
		Endpoint:                 status.Endpoint,
		ClientID:                 status.ClientID,
		Draft:                    draft,
		Quote:                    quote,
		Position:                 position,
		HandPlaced:               p.HandPlaced,
		PortfolioGeneration:      positionAuthority.Generation,
		PortfolioAccount:         positionAuthority.Health.Account,
		PortfolioEvidenceAt:      positionAuthority.EvidenceAt,
		BaseCurrency:             positionAuthority.BaseCurrency,
		BaseCurrencyProvenance:   positionAuthority.BaseCurrencyProvenance,
		TradingControlGeneration: tradingControlGeneration,
		Notional:                 notional,
		NotionalAuthority:        notionalAuthority,
		WhatIf:                   whatIf,
		WhatIfStatus:             whatIf.Status,
		Replace:                  replaceTargetFromView(replaceView),
	})
	if err != nil {
		return nil, refusePreviewCode(previewTokenUnavailableCode, fmt.Errorf("%w: %v", ErrTradingDisabled, err))
	}
	if err := s.orders.orderJournal.Append(orderJournalEvent{
		At:               now,
		Type:             orderJournalEventPreviewed,
		AdaptivePriority: draft.AdaptivePriority,
		Add:              rpc.CloneAddReview(draft.Add),
		OrderRef:         draft.OrderRef,
		PreviewTokenID:   tokenID,
		ClientID:         status.ClientID,
		Account:          status.Account,
		Endpoint:         status.Endpoint,
		Mode:             status.Mode,
		Symbol:           draft.Contract.Symbol,
		SecType:          draft.Contract.SecType,
		ConID:            draft.Contract.ConID,
		Exchange:         draft.Contract.Exchange,
		PrimaryExch:      draft.Contract.PrimaryExch,
		Currency:         draft.Contract.Currency,
		LocalSymbol:      draft.Contract.LocalSymbol,
		TradingClass:     draft.Contract.TradingClass,
		Expiry:           draft.Contract.Expiry,
		Strike:           draft.Contract.Strike,
		Right:            draft.Contract.Right,
		Multiplier:       draft.Contract.Multiplier,
		Action:           draft.Action,
		OrderType:        draft.OrderType,
		TIF:              draft.TIF,
		TriggerMethod:    draft.TriggerMethod,
		OutsideRTH:       draft.OutsideRTH,
		Quantity:         float64(draft.Quantity),
		LimitPrice:       draft.LimitPrice,
		Trail:            cloneTrailSpec(draft.Trail),
		OpenClose:        draft.OpenClose,
		Source:           draft.Source,
		Message:          previewWhatIfJournalMessage(whatIf),
		Quote:            fillQuoteAtEvent(quote, now),
	}); err != nil {
		return nil, refusePreviewCode("order_journal_unavailable", fmt.Errorf("%w: append preview journal: %v", ErrTradingDisabled, err))
	}

	warnings := append([]rpc.DataWarning{}, quote.Warnings...)
	if draft.Add != nil {
		for _, warning := range draft.Add.Plan.Warnings {
			warnings = append(warnings, rpc.DataWarning{Code: "add_" + warning.Code, Severity: "warning", Message: warning.Message})
		}
	}
	warnings = append(warnings, previewWhatIfWarnings(whatIf)...)
	if p.OutsideRTH {
		warnings = append(warnings, rpc.DataWarning{
			Code:     "outside_rth_requested",
			Severity: "info",
			Message:  "outside_rth=true was explicitly requested. On a US stock the order works before the open and after the close today and ends at 20:00 New York; it is not sent while it would work in the night session.",
		})
	}
	warnings = append(warnings, rulebookPreviewWarnings(s.rulesForPreview(ctx), draft, position)...)
	warnings = append(warnings, brakeWarnings...)
	if mandateWarning != nil {
		warnings = append(warnings, *mandateWarning)
	}
	tokenMinted := token != "" && tokenID != ""
	submitEligible := tokenMinted && whatIf.Status == rpc.OrderWhatIfStatusAccepted && !whatIf.RequiredForSubmit

	maxNotional := limits.CapBase
	return &rpc.OrderPreviewResult{
		PreviewToken:          token,
		PreviewTokenID:        tokenID,
		PreviewTokenScope:     scope,
		PreviewTokenExpiresAt: expiresAt,
		TokenMinted:           tokenMinted,
		SubmitEligible:        submitEligible,
		Executable:            submitEligible,
		Mode:                  status.Mode,
		Account:               status.Account,
		Endpoint:              status.Endpoint,
		ClientID:              status.ClientID,
		Draft:                 draft,
		Quote:                 quote,
		Position:              position,
		Notional:              notional,
		NotionalCurrency:      notionalAuthority.ContractCurrency,
		NotionalBase:          notionalAuthority.BaseNotional,
		BaseCurrency:          notionalAuthority.BaseCurrency,
		FXRate:                notionalAuthority.BasePerContract,
		FXEvidenceAt:          notionalAuthority.EvidenceAt,
		FXDataType:            notionalAuthority.DataType,
		FXSource:              notionalAuthority.Source,
		MaxNotional:           maxNotional,
		WhatIf:                whatIf,
		Warnings:              warnings,
		AsOf:                  now,
	}, nil
}

//lint:ignore U1000 used by trading-tag order placement paths
func (s *Server) fetchPreviewQuote(ctx context.Context, contract rpc.ContractParams, timeout time.Duration) (rpc.OrderQuoteSnapshot, error) {
	return s.fetchPreviewQuoteBound(ctx, contract, timeout, nil)
}

// previewPricesFromSides reports a draft priced from the bid and ask alone
// (bounded-limit or patient-limit): its quote is judged by when both sides arrived, never by
// the last trade, which for a thinly traded option is hours old while its
// market is live (judged by the last trade, every pre-authorised cut once
// refused quote_stale).
func previewPricesFromSides(p rpc.OrderPreviewParams) bool {
	if p.Bounded != nil || strings.EqualFold(strings.TrimSpace(p.Strategy), rpc.OrderStrategyBoundedLimit) {
		return true
	}
	orderType := strings.ToUpper(strings.TrimSpace(p.OrderType))
	return (orderType == "" || orderType == rpc.OrderTypeLMT) && p.Trail == nil && p.Allowance == nil &&
		normalizePreviewStrategy(p.Strategy, p.LimitPrice) == rpc.OrderStrategyPatientLimit
}

// fetchPreviewSidesQuote is fetchPreviewQuoteBound for a draft priced from
// both sides: on the exact broker session it waits for a live bid and ask
// received after the request and dates the quote by them.
func (s *Server) fetchPreviewSidesQuote(ctx context.Context, contract rpc.ContractParams, timeout time.Duration, authority *orderPreviewBrokerAuthority) (rpc.OrderQuoteSnapshot, error) {
	if s.testSeams.orderPreviewSidesQuoteForTest != nil {
		return s.testSeams.orderPreviewSidesQuoteForTest(ctx, contract, timeout)
	}
	if s.testSeams.orderPreviewQuote != nil || authority == nil {
		return s.fetchPreviewQuoteBound(ctx, contract, timeout, authority)
	}
	return s.exactPreviewQuote(ctx, authority, contract, timeout, true)
}

func (s *Server) fetchPreviewQuoteBound(ctx context.Context, contract rpc.ContractParams, timeout time.Duration, authority *orderPreviewBrokerAuthority) (rpc.OrderQuoteSnapshot, error) {
	if s.testSeams.orderPreviewQuote != nil {
		return s.testSeams.orderPreviewQuote(ctx, contract, timeout)
	}
	if authority != nil {
		return s.previewExactSessionQuote(ctx, authority, contract, timeout)
	}
	return s.previewQuote(ctx, contract, timeout)
}

func orderPreviewTimeout(timeoutMs int) time.Duration {
	timeout := time.Duration(timeoutMs) * time.Millisecond
	if timeout <= 0 {
		return orderPreviewDefaultWait
	}
	return min(timeout, orderPreviewMaxWait)
}

func (s *Server) fetchPreviewWhatIfBound(ctx context.Context, status rpc.TradingStatus, draft rpc.OrderDraft, timeout time.Duration, authority *orderPreviewBrokerAuthority) (rpc.OrderWhatIfResult, error) {
	whatIfCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if s.testSeams.orderPreviewWhatIf != nil {
		return s.testSeams.orderPreviewWhatIf(whatIfCtx, draft)
	}
	var c *ibkrlib.Connector
	if authority != nil {
		c = authority.connector
	} else {
		c = s.gatewayConnector()
	}
	if c == nil {
		return previewWhatIfUnavailableWithMessage("Broker WhatIf unavailable: gateway connector is not ready."), nil
	}
	var result ibkrlib.OrderWhatIfResult
	var err error
	if authority != nil {
		result, err = c.PreviewOrderWhatIfForSession(whatIfCtx, authority.session, previewIBKRStrategyContract(draft), previewIBKROrderForStatus(draft, status))
	} else {
		result, err = c.PreviewOrderWhatIf(whatIfCtx, previewIBKRStrategyContract(draft), previewIBKROrderForStatus(draft, status))
	}
	if err != nil {
		return rpc.OrderWhatIfResult{}, err
	}
	if authority != nil && !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return previewWhatIfUnavailableWithMessage("Broker WhatIf unavailable: broker session changed during preview."), nil
	}
	return rpcWhatIfResultFromBroker(result), nil
}

func (s *Server) fetchModifyPreviewWhatIfBound(ctx context.Context, status rpc.TradingStatus, view rpc.OrderView, draft rpc.OrderDraft, timeout time.Duration, authority *orderPreviewBrokerAuthority) (rpc.OrderWhatIfResult, error) {
	whatIfCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	order, err := modifyPreviewWhatIfOrder(view, draft, status)
	if draft.EntryLink != nil {
		order, err = attachedStockStopModifyOrder(view, draft, status)
	}
	if err != nil {
		return rpc.OrderWhatIfResult{}, err
	}
	if s.testSeams.orderPreviewWhatIf != nil {
		wireDraft := draft
		wireDraft.Quantity = order.TotalQty
		return s.testSeams.orderPreviewWhatIf(whatIfCtx, wireDraft)
	}
	var c *ibkrlib.Connector
	if authority != nil {
		c = authority.connector
	} else {
		c = s.gatewayConnector()
	}
	if c == nil {
		return previewWhatIfUnavailableWithMessage("Broker WhatIf unavailable: gateway connector is not ready."), nil
	}
	var result ibkrlib.OrderWhatIfResult
	if authority != nil {
		result, err = c.PreviewOrderWhatIfWithOrderIDForSession(whatIfCtx, authority.session, previewIBKRStrategyContract(draft), order, view.ReservedOrderID)
	} else {
		result, err = c.PreviewOrderWhatIfWithOrderID(whatIfCtx, previewIBKRStrategyContract(draft), order, view.ReservedOrderID)
	}
	if err != nil {
		return rpc.OrderWhatIfResult{}, err
	}
	if result.WorkingOrderUncertain {
		// The library has drained pre-preview inventory before its fresh read.
		// Reconciliation owns absence and clears the daemon uncertainty latch
		// only after its normal same-session/head/failure-generation checks.
		s.reconcileOrderJournalWithBroker(ctx)
	}
	if authority != nil && !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return previewWhatIfUnavailableWithMessage("Broker WhatIf unavailable: broker session changed during preview."), nil
	}
	return rpcWhatIfResultFromBroker(result), nil
}

// modifyPreviewWhatIfOrder is the what-if order of a change of view. The
// what-if claims the order's own ID, so it names the order it changes as the
// modify does (#120, ibkrlib.OrderChangeIdentity); without that an order an
// earlier process placed cannot be previewed, and so not changed.
func modifyPreviewWhatIfOrder(view rpc.OrderView, draft rpc.OrderDraft, status rpc.TradingStatus) (*ibkrlib.RawOrder, error) {
	// The signed draft is remaining intent; TWS expects the cumulative
	// quantity, including fills, for both WhatIf and actual replacements.
	total, err := protectionModifyTotal(draft.Quantity, view.Filled)
	if err != nil {
		return nil, err
	}
	order := previewIBKROrderForStatus(draft, status)
	order.TotalQty = total
	order.Changes = orderChangeIdentity(view)
	return order, nil
}

func previewIBKRContract(contract rpc.ContractParams) *ibkrlib.Contract {
	secType := strings.ToUpper(strings.TrimSpace(contract.SecType))
	if secType == "" {
		secType = "STK"
	}
	exchange := strings.TrimSpace(contract.Exchange)
	if exchange == "" {
		exchange = "SMART"
	}
	currency := strings.ToUpper(strings.TrimSpace(contract.Currency))
	if currency == "" {
		currency = "USD"
	}
	multiplier := contract.Multiplier
	if secType != "OPT" && secType != "FUT" {
		multiplier = 0
	}
	if ibkrlib.IsBillOrBond(secType) {
		// A bill or bond is ordered by contract id alone; no listing fields ride
		// along, not even the symbol. IBKR's bond details carry none, and the
		// CUSIP a quote uses as its symbol conflicts with IBKR's own (error 478:
		// "requested symbol 91282CRM5, in contract US-T").
		return &ibkrlib.Contract{ConID: contract.ConID, SecType: secType, Exchange: exchange, Currency: currency}
	}
	out := &ibkrlib.Contract{
		ConID:        contract.ConID,
		Symbol:       strings.ToUpper(strings.TrimSpace(contract.Symbol)),
		SecType:      secType,
		Exchange:     exchange,
		PrimaryExch:  strings.TrimSpace(contract.PrimaryExch),
		Currency:     currency,
		LocalSymbol:  strings.TrimSpace(contract.LocalSymbol),
		TradingClass: strings.TrimSpace(contract.TradingClass),
		Expiry:       strings.TrimSpace(contract.Expiry),
		Strike:       contract.Strike,
		Right:        strings.ToUpper(strings.TrimSpace(contract.Right)),
		Multiplier:   multiplier,
	}
	return out
}

// previewIBKRQuoteContract is the contract a quote subscribes with: the order
// contract, except that a bill or bond keeps its symbol (the CUSIP or ISIN
// when IBKR sent none). Canary's market data keys a subscription by symbol,
// and IBKR accepts that symbol with the contract id for a quote but not for an
// order (error 478), so only the order goes by contract id alone.
func previewIBKRQuoteContract(contract rpc.ContractParams) *ibkrlib.Contract {
	out := previewIBKRContract(contract)
	if ibkrlib.IsBillOrBond(out.SecType) {
		out.Symbol = strings.ToUpper(strings.TrimSpace(contract.Symbol))
	}
	return out
}

func previewIBKRStrategyContract(draft rpc.OrderDraft) *ibkrlib.Contract {
	contract := previewIBKRContract(draft.Contract)
	contract.BondRules = previewBondRules(draft)
	if draft.StrategyGroup == nil {
		return contract
	}
	// The legs go as Same (openClose 0, the official default); the order
	// itself says open or close (draft.OpenClose). Tagging each leg buy+open
	// and sell+open, as an add would, is what TWS rule 10123 refuses on
	// accounts that check it.
	contract.ComboLegs = make([]ibkrlib.ComboLeg, 0, len(draft.StrategyGroup.Legs))
	for _, leg := range draft.StrategyGroup.Legs {
		action := rpc.OrderActionBuy
		if leg.Ratio < 0 {
			action = rpc.OrderActionSell
		}
		exchange := strings.ToUpper(strings.TrimSpace(leg.Contract.Exchange))
		if exchange == "" {
			exchange = "SMART"
		}
		contract.ComboLegs = append(contract.ComboLegs, ibkrlib.ComboLeg{
			ConID: leg.Contract.ConID, Ratio: absOrderRatio(leg.Ratio), Action: action, Exchange: exchange,
		})
	}
	return contract
}

func absOrderRatio(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func previewIBKROrder(draft rpc.OrderDraft) *ibkrlib.RawOrder {
	order := &ibkrlib.RawOrder{
		AdaptivePriority: draft.AdaptivePriority,
		Action:           strings.ToUpper(strings.TrimSpace(draft.Action)),
		TotalQty:         draft.Quantity,
		OrderType:        strings.ToUpper(strings.TrimSpace(draft.OrderType)),
		LmtPrice:         draft.LimitPrice,
		LmtPriceSet:      strings.EqualFold(strings.TrimSpace(draft.OrderType), rpc.OrderTypeLMT),
		TIF:              strings.ToUpper(strings.TrimSpace(draft.TIF)),
		TriggerMethod:    draft.TriggerMethod,
		OrderRef:         draft.OrderRef,
		OutsideRth:       draft.OutsideRTH,
		OpenClose:        strings.ToUpper(strings.TrimSpace(draft.OpenClose)),
		OcaGroup:         draft.OCAGroup,
		OcaType:          draft.OCAType,
	}
	if draft.EntryLink != nil {
		order.ParentID = draft.EntryLink.ParentID
		order.AuxPrice = draft.FixedStopPrice
	}
	if draft.Trail != nil {
		order.TrailStopPrice = draft.Trail.InitialStopPrice
		if draft.Trail.TrailingPercent != nil {
			order.TrailingPercent = *draft.Trail.TrailingPercent
		}
		if draft.Trail.TrailingAmount != nil {
			order.AuxPrice = *draft.Trail.TrailingAmount
		}
		if draft.Trail.LimitOffset != nil {
			order.LmtPriceOffset = *draft.Trail.LimitOffset
		}
	}
	return order
}

func previewIBKROrderForStatus(draft rpc.OrderDraft, status rpc.TradingStatus) *ibkrlib.RawOrder {
	order := previewIBKROrder(draft)
	order.Account = status.Account
	order.ClientID = status.ClientID
	return order
}

func rpcWhatIfResultFromBroker(result ibkrlib.OrderWhatIfResult) rpc.OrderWhatIfResult {
	switch result.Status {
	case ibkrlib.OrderWhatIfStatusAccepted:
		return rpc.OrderWhatIfResult{
			Status:            rpc.OrderWhatIfStatusAccepted,
			RequiredForSubmit: false,
			Available:         true,
			Message:           strings.TrimSpace(result.Message),
			Margin:            rpcMarginFromBroker(result.Margin),
		}
	case ibkrlib.OrderWhatIfStatusRejected:
		msg := strings.TrimSpace(result.Message)
		if msg == "" {
			msg = "Broker WhatIf rejected this order draft."
		}
		return rpc.OrderWhatIfResult{
			Status:             rpc.OrderWhatIfStatusRejected,
			RequiredForSubmit:  true,
			Available:          true,
			Message:            msg,
			AdvancedRejectJSON: strings.TrimSpace(result.AdvancedRejectJSON),
			Action:             "Adjust the draft and run order preview again before any submit attempt.",
			Margin:             rpcMarginFromBroker(result.Margin),
		}
	default:
		msg := strings.TrimSpace(result.Message)
		if msg == "" {
			msg = "Broker WhatIf did not return an accepted preview."
		}
		return previewWhatIfUnavailableWithMessage(msg)
	}
}

func rpcMarginFromBroker(in ibkrlib.OrderWhatIfMargin) *rpc.OrderMarginImpact {
	out := &rpc.OrderMarginImpact{
		Currency:                in.Currency,
		InitialMarginBefore:     cloneFloat64Ptr(in.InitialMarginBefore),
		InitialMarginAfter:      cloneFloat64Ptr(in.InitialMarginAfter),
		MaintenanceMarginBefore: cloneFloat64Ptr(in.MaintenanceMarginBefore),
		MaintenanceMarginAfter:  cloneFloat64Ptr(in.MaintenanceMarginAfter),
		EquityWithLoanBefore:    cloneFloat64Ptr(in.EquityWithLoanBefore),
		EquityWithLoanAfter:     cloneFloat64Ptr(in.EquityWithLoanAfter),
		Commission:              cloneFloat64Ptr(in.Commission),
		MinCommission:           cloneFloat64Ptr(in.MinCommission),
		MaxCommission:           cloneFloat64Ptr(in.MaxCommission),
		CommissionCurrency:      in.CommissionCurrency,
		WarningText:             in.WarningText,
	}
	if out.Currency == "" &&
		out.InitialMarginBefore == nil &&
		out.InitialMarginAfter == nil &&
		out.MaintenanceMarginBefore == nil &&
		out.MaintenanceMarginAfter == nil &&
		out.EquityWithLoanBefore == nil &&
		out.EquityWithLoanAfter == nil &&
		out.Commission == nil &&
		out.MinCommission == nil &&
		out.MaxCommission == nil &&
		out.CommissionCurrency == "" &&
		out.WarningText == "" {
		return nil
	}
	return out
}

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func firstTradingBlockerMessage(blockers []rpc.TradingBlocker) string {
	if len(blockers) == 0 {
		return "trading gate is blocked"
	}
	return blockers[0].Message
}

func normalizeOrderAction(action string) (string, error) {
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case "BUY":
		return rpc.OrderActionBuy, nil
	case "SELL":
		return rpc.OrderActionSell, nil
	default:
		return "", errBadRequest("action must be buy or sell")
	}
}

func normalizePreviewContract(in rpc.ContractParams) (rpc.ContractParams, error) {
	secType := strings.ToUpper(strings.TrimSpace(in.SecType))
	if secType == "" {
		secType = "STK"
	}
	switch secType {
	case "STK", "ETF":
		_, echo, _, err := normaliseStockQuoteContract(rpc.ContractParams{
			ConID:        in.ConID,
			Symbol:       in.Symbol,
			SecType:      secType,
			Market:       in.Market,
			Exchange:     in.Exchange,
			PrimaryExch:  in.PrimaryExch,
			Currency:     in.Currency,
			LocalSymbol:  in.LocalSymbol,
			TradingClass: in.TradingClass,
			Multiplier:   in.Multiplier,
		})
		if err != nil {
			return rpc.ContractParams{}, err
		}
		if echo.Exchange == "" {
			echo.Exchange = "SMART"
		}
		if echo.Currency == "" {
			echo.Currency = "USD"
		}
		echo.SecType = secType
		echo.ConID = in.ConID
		echo.Multiplier = max(in.Multiplier, 1)
		return echo, nil
	case "OPT":
		return normaliseOptionQuoteContract(in)
	case ibkrlib.SecTypeBond, ibkrlib.SecTypeBill:
		// Admitted only with a cash_sweep row's bill terms (previewOrder).
		return normalizePreviewBondContract(in)
	case "CASH":
		// Admitted only with a currency_leveling row's conversion terms
		// (previewOrder).
		return normalizePreviewFXContract(in)
	case "FUT":
		// Admitted only as the index hedge or its close (index_hedge_order.go).
		return normalizePreviewFutureContract(in)
	default:
		return rpc.ContractParams{}, errBadRequest("order preview supports STK/ETF/OPT contracts only")
	}
}

func normalizePreviewStrategy(strategy string, limit *float64) string {
	strategy = strings.ToLower(strings.TrimSpace(strategy))
	if strategy == "" {
		if limit != nil {
			return rpc.OrderStrategyExplicitLimit
		}
		return rpc.OrderStrategyPatientLimit
	}
	return strategy
}

func previewSupportedOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeLMT, rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

func previewOrderTriggerMethod(orderType string, contract rpc.ContractParams, requested int) (int, error) {
	if requested != rpc.OrderTriggerMethodDefault {
		if !isTrailOrderType(orderType) && orderType != "STP" {
			return 0, errBadRequest("trigger_method is supported for TRAIL and TRAIL LIMIT orders only")
		}
		if !validOrderTriggerMethod(requested) {
			return 0, errBadRequest("trigger_method must be one of 1, 2, 3, 4, 7, or 8")
		}
		return requested, nil
	}
	if isTrailOrderType(orderType) && trailTriggerDefaultsToLast(contract) {
		return rpc.OrderTriggerMethodLast, nil
	}
	return rpc.OrderTriggerMethodDefault, nil
}

func validOrderTriggerMethod(method int) bool {
	switch method {
	case rpc.OrderTriggerMethodDoubleBidAsk,
		rpc.OrderTriggerMethodLast,
		rpc.OrderTriggerMethodDoubleLast,
		rpc.OrderTriggerMethodBidAsk,
		rpc.OrderTriggerMethodLastOrBidAsk,
		rpc.OrderTriggerMethodMidpoint:
		return true
	default:
		return false
	}
}

func trailTriggerDefaultsToLast(contract rpc.ContractParams) bool {
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "STOCK", "ETF":
		return true
	default:
		return false
	}
}

func previewOrderPricing(action, orderType, rawStrategy string, explicit *float64, rawTrail *rpc.OrderTrailSpec, contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot) (strategy string, limit float64, trail *rpc.OrderTrailSpec, notionalPrice float64, err error) {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeLMT:
		if rawTrail != nil {
			return "", 0, nil, 0, errBadRequest("LMT order preview must not include trail fields")
		}
		strategy = normalizePreviewStrategy(rawStrategy, explicit)
		limit, err = previewLimitPrice(action, strategy, explicit, contract, quote)
		return strategy, limit, nil, limit, err
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		strategy = strings.ToLower(strings.TrimSpace(rawStrategy))
		if strategy == "" {
			strategy = rpc.OrderStrategyBrokerTrail
		}
		if strategy != rpc.OrderStrategyBrokerTrail {
			return "", 0, nil, 0, errBadRequest("TRAIL order preview requires broker-trail strategy")
		}
		if explicit != nil {
			return "", 0, nil, 0, errBadRequest("TRAIL order preview must not include limit_price")
		}
		trail, err = previewTrailSpec(action, orderType, rawTrail, contract, quote)
		if err != nil {
			return "", 0, nil, 0, err
		}
		notionalPrice = trailNotionalReferencePrice(action, trail, quote)
		return strategy, 0, trail, notionalPrice, nil
	default:
		return "", 0, nil, 0, errBadRequest("unsupported order type")
	}
}

func previewTrailSpec(action, orderType string, raw *rpc.OrderTrailSpec, contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot) (*rpc.OrderTrailSpec, error) {
	if raw == nil {
		return nil, errBadRequest("TRAIL order preview requires trail fields")
	}
	out := cloneTrailSpec(raw)
	// The current stop is the broker's to report on a read row; a request
	// that echoes one back sends only its own terms.
	out.StopPrice, out.StopPriceAt, out.StopPriceSource = 0, time.Time{}, ""
	out.Basis = strings.ToLower(strings.TrimSpace(out.Basis))
	if out.Basis == "" {
		out.Basis = rpc.OrderTrailBasisInstrumentPrice
	}
	if out.Basis != rpc.OrderTrailBasisInstrumentPrice {
		return nil, errBadRequest("trail basis must be instrument_price")
	}
	out.OffsetType = strings.ToLower(strings.TrimSpace(out.OffsetType))
	hasPercent := out.TrailingPercent != nil
	hasAmount := out.TrailingAmount != nil
	switch {
	case hasPercent == hasAmount:
		return nil, errBadRequest("trail requires exactly one of trailing_percent or trailing_amount")
	case hasPercent:
		if !positiveFinite(*out.TrailingPercent) {
			return nil, errBadRequest("trailing_percent must be positive")
		}
		if out.OffsetType == "" {
			out.OffsetType = rpc.OrderTrailOffsetPercent
		}
		if out.OffsetType != rpc.OrderTrailOffsetPercent {
			return nil, errBadRequest("trail offset_type must match trailing_percent")
		}
	case hasAmount:
		if !positiveFinite(*out.TrailingAmount) {
			return nil, errBadRequest("trailing_amount must be positive")
		}
		if out.OffsetType == "" {
			out.OffsetType = rpc.OrderTrailOffsetAmount
		}
		if out.OffsetType != rpc.OrderTrailOffsetAmount {
			return nil, errBadRequest("trail offset_type must match trailing_amount")
		}
		amount := ceilPriceToTick(*out.TrailingAmount, trailMinimumTick(contract, *out.TrailingAmount))
		out.TrailingAmount = &amount
	}
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL:
		if out.LimitOffset != nil {
			return nil, errBadRequest("TRAIL order preview must not include limit_offset")
		}
	case rpc.OrderTypeTRAILLIMIT:
		if out.LimitOffset == nil || !positiveFinite(*out.LimitOffset) {
			return nil, errBadRequest("TRAIL LIMIT order preview requires positive limit_offset")
		}
		offset := ceilPriceToTick(*out.LimitOffset, trailMinimumTick(contract, *out.LimitOffset))
		out.LimitOffset = &offset
	}
	if out.InitialStopPrice <= 0 {
		reference, err := trailQuoteReferencePrice(action, quote)
		if err != nil {
			// The wire validators reject trailStopPrice <= 0, so a draft
			// without a seedable stop can never transmit — surface the real
			// reason (no live reference) instead of a confusing broker
			// "trail stop price required" failure later.
			return nil, fmt.Errorf("%w; provide initial_stop_price explicitly or retry with live bid/ask", err)
		}
		offset := trailOffsetAmount(out, reference)
		out.InitialStopPrice = trailingStopInitialPriceForContract(action, reference, offset, contract)
	} else if !positiveFinite(out.InitialStopPrice) {
		return nil, errBadRequest("initial_stop_price must be positive")
	} else {
		out.InitialStopPrice = roundStopPriceForContract(action, out.InitialStopPrice, contract)
	}
	return out, nil
}

func trailQuoteReferencePrice(action string, quote rpc.OrderQuoteSnapshot) (float64, error) {
	if err := requireFreshPreviewQuote(quote, "broker-trail"); err != nil {
		return 0, err
	}
	if !rpc.IsLiveDataType(quote.DataType) {
		return 0, refusePreviewCode(previewQuoteNotLiveCode, errBadRequest("broker-trail requires live bid/ask data"))
	}
	switch action {
	case rpc.OrderActionSell:
		if quote.Bid == nil || *quote.Bid <= 0 {
			return 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest("broker-trail SELL requires a positive bid"))
		}
		return *quote.Bid, nil
	case rpc.OrderActionBuy:
		if quote.Ask == nil || *quote.Ask <= 0 {
			return 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest("broker-trail BUY requires a positive ask"))
		}
		return *quote.Ask, nil
	default:
		return 0, errBadRequest("action must be buy or sell")
	}
}

func trailOffsetAmount(trail *rpc.OrderTrailSpec, reference float64) float64 {
	if trail == nil {
		return 0
	}
	if trail.TrailingPercent != nil {
		return reference * *trail.TrailingPercent / 100
	}
	if trail.TrailingAmount != nil {
		return *trail.TrailingAmount
	}
	return 0
}

func trailNotionalReferencePrice(action string, trail *rpc.OrderTrailSpec, quote rpc.OrderQuoteSnapshot) float64 {
	if ref, err := trailQuoteReferencePrice(action, quote); err == nil && ref > 0 {
		return ref
	}
	best := 0.0
	if trail != nil && trail.InitialStopPrice > 0 {
		best = trail.InitialStopPrice
	}
	// Never let an artificially small user-supplied InitialStopPrice understate
	// notional below the market when any quote reference price is present.
	for _, ptr := range []*float64{quote.Bid, quote.Ask, quote.Last, quote.Mark, quote.Midpoint} {
		if ptr != nil && positiveFinite(*ptr) && *ptr > best {
			best = *ptr
		}
	}
	return best
}

func positiveFinite(v float64) bool {
	return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func (s *Server) previewQuote(ctx context.Context, contract rpc.ContractParams, timeout time.Duration) (rpc.OrderQuoteSnapshot, error) {
	params := rpc.QuoteSnapshotParams{
		Contract:         contract,
		TimeoutMs:        int(timeout.Milliseconds()),
		IncludeLiquidity: true,
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return rpc.OrderQuoteSnapshot{}, fmt.Errorf("marshal quote params: %w", err)
	}
	q, err := s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
	if err != nil {
		return rpc.OrderQuoteSnapshot{}, err
	}
	if q == nil {
		return rpc.OrderQuoteSnapshot{}, errBadRequest("quote snapshot unavailable")
	}
	return orderQuoteSnapshotFromQuote(q), nil
}

func orderQuoteSnapshotFromQuote(q *rpc.Quote) rpc.OrderQuoteSnapshot {
	if q == nil {
		return rpc.OrderQuoteSnapshot{}
	}
	out := rpc.OrderQuoteSnapshot{
		Symbol:         q.Symbol,
		Bid:            q.Bid,
		Ask:            q.Ask,
		BidSize:        q.BidSize,
		AskSize:        q.AskSize,
		Last:           q.Last,
		Mark:           q.Mark,
		DataType:       q.DataType,
		QuoteQuality:   q.QuoteQuality,
		SpreadPct:      q.SpreadPct,
		PriceAt:        q.PriceAt,
		PriceAsOf:      q.PriceAsOf,
		Stale:          q.Stale,
		StaleReason:    q.StaleReason,
		AsOf:           q.AsOf,
		SessionContext: q.SessionContext,
		Warnings:       append([]rpc.DataWarning{}, q.WarningDetails...),
	}
	if q.Bid != nil && q.Ask != nil && *q.Bid > 0 && *q.Ask > *q.Bid {
		mid := (*q.Bid + *q.Ask) / 2
		out.Midpoint = &mid
	}
	return out
}

func (s *Server) previewExactSessionQuote(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration) (rpc.OrderQuoteSnapshot, error) {
	return s.exactPreviewQuote(ctx, authority, contract, timeout, false)
}

// exactPreviewQuote reads the order's contract on the exact broker session
// of its authority; requireBidAsk waits for, and dates the quote by, a live
// bid and ask received after the request.
func (s *Server) exactPreviewQuote(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration, requireBidAsk bool) (rpc.OrderQuoteSnapshot, error) {
	if s.testSeams.orderPreviewExactQuoteForTest != nil {
		return s.testSeams.orderPreviewExactQuoteForTest(ctx, contract, timeout, requireBidAsk)
	}
	if authority == nil || authority.connector == nil || contract.ConID <= 0 || !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return rpc.OrderQuoteSnapshot{}, fmt.Errorf("%w: exact broker quote authority is unavailable", ErrTradingDisabled)
	}
	return s.previewExactSessionContractQuote(ctx, authority, contract, timeout, requireBidAsk)
}

// previewExactSessionFXQuote captures one direct CASH/IDEALPRO pair from the
// same physical session as the order preview. Currency-pair identity is fully
// specified by Symbol/Currency/SecType/Exchange; unlike stocks and options it
// does not need a contract-details round trip or positive ConID before market
// data can be requested.
func (s *Server) previewExactSessionFXQuote(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration) (rpc.OrderQuoteSnapshot, error) {
	if authority == nil || authority.connector == nil ||
		!strings.EqualFold(strings.TrimSpace(contract.SecType), "CASH") ||
		!strings.EqualFold(strings.TrimSpace(contract.Exchange), "IDEALPRO") ||
		strings.TrimSpace(contract.Symbol) == "" || strings.TrimSpace(contract.Currency) == "" ||
		strings.EqualFold(strings.TrimSpace(contract.Symbol), strings.TrimSpace(contract.Currency)) ||
		!s.orderPreviewBrokerAuthorityCurrent(authority) {
		return rpc.OrderQuoteSnapshot{}, fmt.Errorf("%w: exact broker FX quote authority is unavailable", ErrTradingDisabled)
	}
	return s.previewExactSessionContractQuote(ctx, authority, contract, timeout, true)
}

func (s *Server) previewExactSessionContractQuote(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration, requireBidAsk bool) (rpc.OrderQuoteSnapshot, error) {
	q, _, err := s.exactSessionContractQuote(ctx, authority, contract, timeout, requireBidAsk, false)
	return q, err
}

// exactQuoteSizes are the displayed bid/ask sizes observed on the same
// request-owned subscription as the snapshot's sides, in shares or contracts.
type exactQuoteSizes struct {
	Bid   *int
	Ask   *int
	Model *ibkrlib.OptionRiskMeasurement
}

// exactSessionContractQuote is the exact-contract read behind preview and
// option-exit evidence. waitSizes additionally waits, within the same budget,
// for displayed sizes; when the budget ends with both sides but no sizes the
// snapshot is still returned and the sizes stay nil.
func (s *Server) exactSessionContractQuote(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration, requireBidAsk, waitSizes bool) (rpc.OrderQuoteSnapshot, exactQuoteSizes, error) {
	return s.exactSessionContractQuoteModel(ctx, authority, contract, timeout, requireBidAsk, waitSizes, false)
}

func (s *Server) exactSessionContractQuoteModel(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration, requireBidAsk, waitSizes, waitModel bool) (rpc.OrderQuoteSnapshot, exactQuoteSizes, error) {
	read, err := s.readExactContractQuote(ctx, authority.connector, authority.session, contract, timeout, requireBidAsk, waitSizes, waitModel)
	if err != nil {
		return rpc.OrderQuoteSnapshot{}, exactQuoteSizes{}, err
	}
	if !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return rpc.OrderQuoteSnapshot{}, exactQuoteSizes{}, fmt.Errorf("%w: broker session changed during exact quote", ErrTradingDisabled)
	}
	return s.finishExactContractQuote(read, contract, requireBidAsk), read.sizes, nil
}

// exactContractRead is one exact-contract line as read on a session, before
// the caller has checked that the session it was read on is still current.
type exactContractRead struct {
	q                    *rpc.Quote
	started, priceTickAt time.Time
	bidAt, askAt         time.Time
	sizes                exactQuoteSizes
}

// readExactContractQuote reads one exact contract on c's session: a private
// line, released afterwards, polled until both sides (requireBidAsk), the
// displayed sizes (waitSizes) and the option model (waitModel) arrive or the
// budget ends. The caller checks its own session authority before using it
// (finishExactContractQuote): the order path's preview authority, or the read
// seam's binding (strategy_spreads.go).
func (s *Server) readExactContractQuote(ctx context.Context, c *ibkrlib.Connector, session ibkrlib.ConnectorSessionBinding, contract rpc.ContractParams, timeout time.Duration, requireBidAsk, waitSizes, waitModel bool) (exactContractRead, error) {
	quoteCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()
	key, err := c.SubscribeMarketDataWithContractForSession(quoteCtx, session, *previewIBKRQuoteContract(contract), defaultGenericTicks)
	if err != nil {
		return exactContractRead{}, fmt.Errorf("%w: exact contract quote request failed: %v", ErrTradingDisabled, err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Second)
		defer cleanupCancel()
		_ = c.UnsubscribeMarketDataForSession(cleanupCtx, session, key)
	}()
	out := exactContractRead{q: &rpc.Quote{Symbol: contract.Symbol, Contract: contract, IVStatus: "unavailable", AsOf: s.orderNow()}, started: started}
	q := out.q
	sidesReady := false
	var model *ibkrlib.OptionRiskMeasurement
	if err := pollMarketData(quoteCtx, c, key, started.Add(timeout), func(data *ibkrlib.MarketData) bool {
		fillQuoteMarketData(q, data)
		if data != nil && data.LastPriceTickAt.After(out.priceTickAt) {
			out.priceTickAt = data.LastPriceTickAt
		}
		hasPrice := q.Bid != nil || q.Ask != nil || q.Last != nil || q.Mark != nil
		if hasPrice {
			q.DataType = quoteDataTypeName(data.FeedType, true, false)
			out.bidAt, out.askAt = data.BidAt, data.AskAt
		}
		sidesReady = exactQuoteReady(q, requireBidAsk)
		if waitModel {
			model = c.OptionRiskForSession(session, key)
		}
		// A model computed before the request's feed notice stays unclassified
		// (the connector never upgrades it), so wait for the next computation.
		return sidesReady && (!waitSizes || q.BidSize != nil && q.AskSize != nil) && (!waitModel || model != nil && model.IV != nil && model.Delta != nil && model.DataType != 0)
	}); err != nil && (!(waitSizes || waitModel) || !sidesReady || !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil) {
		return exactContractRead{}, fmt.Errorf("%w: exact contract quote unavailable: %v", ErrTradingDisabled, err)
	}
	out.sizes = exactQuoteSizes{Bid: q.BidSize, Ask: q.AskSize, Model: model}
	return out, nil
}

// finishExactContractQuote dates a read whose session the caller found
// current and turns it into the quote snapshot the order path prices with.
func (s *Server) finishExactContractQuote(read exactContractRead, contract rpc.ContractParams, requireBidAsk bool) rpc.OrderQuoteSnapshot {
	q := read.q
	q.AsOf = s.orderNow()
	if requireBidAsk {
		return s.exactBidAskQuoteSnapshot(q, contract, read.started, read.bidAt, read.askAt)
	}
	s.decorateExactPreviewQuote(q, contract)
	if !read.priceTickAt.IsZero() {
		// Exact-session subscriptions start empty, so this is the receipt time
		// of a price tick observed after this request boundary—not a timestamp
		// relabelled from a shared symbol/Greeks cache.
		q.PriceAt = read.priceTickAt.UTC()
		q.QuotePriceAt = read.priceTickAt.UTC()
		if market, ok := quoteSessionMarketForContract(contract); ok {
			q.PriceAsOf = quotePriceAsOf(q, market)
			q.QuotePriceAsOf = quoteAsOfLabel(q, market, q.QuotePriceAt, q.QuotePriceSource, q.DataType)
		}
	}
	return orderQuoteSnapshotFromQuote(q)
}

// exactQuoteReady waits for the broker's feed classification as well as prices.
// Receiving a bid/ask before its data-type notice never establishes live data.
func exactQuoteReady(q *rpc.Quote, requireBidAsk bool) bool {
	if q == nil || (q.DataType != rpc.MarketDataLive && q.DataType != rpc.MarketDataFrozen && q.DataType != rpc.MarketDataDelayed && q.DataType != rpc.MarketDataDelayedFrozen) {
		return false
	}
	if requireBidAsk {
		return q.Bid != nil && q.Ask != nil
	}
	return q.Bid != nil || q.Ask != nil || q.Last != nil || q.Mark != nil
}

// exactBidAskQuoteSnapshot classifies the executable sides independently of a
// last trade, which can be old even while an option has a current live market.
// Only live, request-owned side receipts establish a bid/ask timestamp; receipt
// of delayed or frozen values does not establish their broker-source freshness.
func (s *Server) exactBidAskQuoteSnapshot(q *rpc.Quote, contract rpc.ContractParams, requestedAt, bidAt, askAt time.Time) rpc.OrderQuoteSnapshot {
	view := *q
	view.Last, view.Mark = nil, nil
	s.decorateExactPreviewQuote(&view, contract)
	view.PriceAt, view.QuotePriceAt = time.Time{}, time.Time{}
	if q.DataType == rpc.MarketDataLive && !requestedAt.IsZero() && !bidAt.IsZero() && !askAt.IsZero() && !bidAt.Before(requestedAt) && !askAt.Before(requestedAt) && !bidAt.After(q.AsOf) && !askAt.After(q.AsOf) {
		view.PriceAt = bidAt
		if askAt.Before(bidAt) {
			view.PriceAt = askAt
		}
		view.QuotePriceAt = view.PriceAt
	}
	if market, ok := quoteSessionMarketForContract(contract); ok {
		view.Stale, view.StaleReason = quoteStaleness(&view, market)
		if view.PriceAt.IsZero() {
			view.Stale, view.StaleReason = true, "bid/ask source timestamp is unavailable"
		}
		view.DataType = quoteEffectiveDataType(&view, market, q.DataType)
		view.PriceAsOf = quotePriceAsOf(&view, market)
		view.QuoteQuality = quoteQuality(&view, market)
		view.WarningDetails = quoteWarningDetails(&view, market)
	}
	out := orderQuoteSnapshotFromQuote(&view)
	out.Last, out.Mark = q.Last, q.Mark
	return out
}

func (s *Server) decorateExactPreviewQuote(q *rpc.Quote, contract rpc.ContractParams) {
	if market, ok := quoteSessionMarketForContract(contract); ok {
		s.attachQuoteSessionContext(q, market)
		s.decorateQuote(q, market)
	}
}

func previewLimitPrice(action, strategy string, explicit *float64, contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot) (float64, error) {
	switch strategy {
	case rpc.OrderStrategyExplicitLimit:
		if explicit == nil {
			return 0, errBadRequest("explicit-limit strategy requires --limit")
		}
		if *explicit <= 0 || math.IsNaN(*explicit) || math.IsInf(*explicit, 0) {
			return 0, errBadRequest("limit price must be positive")
		}
		return roundPrice(*explicit), nil
	case rpc.OrderStrategyPatientLimit:
		if explicit != nil {
			return 0, errBadRequest("--limit uses explicit-limit strategy; omit --strategy or set --strategy explicit-limit")
		}
		if err := requireFreshPreviewQuote(quote, "patient-limit"); err != nil {
			return 0, err
		}
		if !rpc.IsLiveDataType(quote.DataType) {
			return 0, refusePreviewCode(previewQuoteNotLiveCode, errBadRequest("patient-limit requires live bid/ask data; use --limit for explicit-limit preview on stale or delayed data"))
		}
		if quote.Bid == nil || quote.Ask == nil || *quote.Bid <= 0 || *quote.Ask <= *quote.Bid {
			return 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest("patient-limit requires a positive two-sided bid/ask"))
		}
		mid := (*quote.Bid + *quote.Ask) / 2
		tick := patientLimitTick(contract, quote, mid)
		switch action {
		case rpc.OrderActionBuy:
			return roundPrice(max(floorPriceToTick(mid, tick), *quote.Bid)), nil
		case rpc.OrderActionSell:
			return roundPrice(min(ceilPriceToTick(mid, tick), *quote.Ask)), nil
		default:
			return 0, errBadRequest("action must be buy or sell")
		}
	default:
		return 0, errBadRequest("strategy must be patient-limit or explicit-limit")
	}
}

// boundedLimitPrice prices a bounded-limit draft from the live quote: the
// bound's concession of the way from the mid toward the bid (sell) or the ask
// (buy), rounded toward the mid on the tick grid and kept inside the spread,
// refused when the spread is wider than the bound or the price would land
// beyond the worst price. A bound with MaxGive prices a wider spread no
// further than that from the mid, and one with ClampToWorst lands on the
// worst price instead of refusing (the step of an unfilled mandate cut,
// mandate_cut_step.go). A bound with WideFloorPctOfMid prices a wider spread
// no further from the mid than that percent of it (a fired exit-plan trail,
// trailSaleBound). Only the daemon sets the bound.
func boundedLimitPrice(action string, bound *rpc.OrderBoundedLimit, explicit *float64, contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot) (float64, error) {
	switch {
	case bound == nil:
		return 0, errBadRequest("bounded-limit strategy is daemon-internal")
	case explicit != nil:
		return 0, errBadRequest("bounded-limit strategy must not carry a limit price")
	case math.IsNaN(bound.Concession) || bound.Concession < 0 || bound.Concession > 1 || !positiveFinite(bound.MaxSpreadPctOfMid),
		bound.NoWorstPrice && (bound.WorstPrice != 0 || bound.ClampToWorst), !bound.NoWorstPrice && !positiveFinite(bound.WorstPrice),
		math.IsNaN(bound.WideFloorPctOfMid) || bound.WideFloorPctOfMid < 0 || bound.WideFloorPctOfMid >= 100 || bound.WideFloorPctOfMid > 0 && bound.MaxGive > 0:
		return 0, errBadRequest("bounded-limit bound is invalid")
	}
	bid, ask, err := liveTwoSidedQuote(quote, "bounded-limit")
	if err != nil {
		return 0, err
	}
	mid := (bid + ask) / 2
	wide, give := false, bound.MaxGive
	if spread := (ask - bid) / mid * 100; spread > bound.MaxSpreadPctOfMid {
		if bound.WideFloorPctOfMid > 0 {
			give = mid * bound.WideFloorPctOfMid / 100
		}
		if !(give > 0) || math.IsInf(give, 0) {
			return 0, refusePreviewCode(previewBoundedSpreadCode, errBadRequest(fmt.Sprintf("bounded-limit requires a spread within %.1f%% of mid; it is %.1f%%", bound.MaxSpreadPctOfMid, spread)))
		}
		wide = true
	}
	tick := patientLimitTick(contract, quote, mid)
	var limit float64
	switch action {
	case rpc.OrderActionSell:
		limit = roundPrice(min(ceilPriceToTick(mid-bound.Concession*(mid-bid), tick), ask))
		if wide {
			limit = max(limit, roundPrice(min(ceilPriceToTick(mid-give, tick), ask)))
		}
		if !bound.NoWorstPrice && limit+1e-9 < bound.WorstPrice {
			if !bound.ClampToWorst {
				return 0, refusePreviewCode(previewBoundedWorstCode, errBadRequest(fmt.Sprintf("bounded-limit price %.4f would be below the worst price %.4f", limit, bound.WorstPrice)))
			}
			limit = roundPrice(ceilPriceToTick(bound.WorstPrice, tick))
		}
	case rpc.OrderActionBuy:
		limit = roundPrice(max(floorPriceToTick(mid+bound.Concession*(ask-mid), tick), bid))
		if wide {
			limit = min(limit, roundPrice(max(floorPriceToTick(mid+give, tick), bid)))
		}
		if !bound.NoWorstPrice && limit > bound.WorstPrice+1e-9 {
			if !bound.ClampToWorst {
				return 0, refusePreviewCode(previewBoundedWorstCode, errBadRequest(fmt.Sprintf("bounded-limit price %.4f would be above the worst price %.4f", limit, bound.WorstPrice)))
			}
			limit = roundPrice(floorPriceToTick(bound.WorstPrice, tick))
		}
	default:
		return 0, errBadRequest("action must be buy or sell")
	}
	return limit, nil
}

// liveTwoSidedQuote is the quote a price is taken from the sides of: fresh,
// in an open session, live, and two-sided with the ask above the bid. The
// bounded limit prices from it, and an exit plan's trail reads its stock by
// it.
func liveTwoSidedQuote(quote rpc.OrderQuoteSnapshot, useCase string) (bid, ask float64, err error) {
	if err := requireFreshPreviewQuote(quote, useCase); err != nil {
		return 0, 0, err
	}
	if !rpc.IsLiveDataType(quote.DataType) {
		return 0, 0, refusePreviewCode(previewQuoteNotLiveCode, errBadRequest(useCase+" requires live bid/ask data"))
	}
	if quote.Bid == nil || quote.Ask == nil || *quote.Bid <= 0 || *quote.Ask <= *quote.Bid {
		return 0, 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest(useCase+" requires a positive two-sided bid/ask"))
	}
	return *quote.Bid, *quote.Ask, nil
}

// allowanceLimitPrice prices an allowance-limit draft from the live quote:
// Pct below the bid for a sale,
// above the ask for a purchase, rounded on the tick grid toward the touch
// so the limit never goes beyond the allowance; an option goes at least
// one tick beyond the touch. The limit is a worst price: a marketable limit
// fills at the best price available, and Adaptive, where the order carries
// it, works toward the mid first. It returns the limit and the touch it was
// priced from. Only a percent reduction sets the allowance.
func allowanceLimitPrice(action string, allowance *rpc.OrderAllowanceLimit, explicit *float64, contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot) (float64, float64, error) {
	switch {
	case allowance == nil:
		return 0, 0, errBadRequest("allowance-limit strategy is daemon-internal")
	case explicit != nil:
		return 0, 0, errBadRequest("allowance-limit strategy must not carry a limit price")
	case !(allowance.Pct >= 0) || allowance.Pct >= 100:
		// Zero is the touch itself: the index hedge sells at the bid.
		return 0, 0, errBadRequest("allowance-limit allowance is invalid")
	}
	if err := requireFreshPreviewQuote(quote, "allowance-limit"); err != nil {
		return 0, 0, err
	}
	if !rpc.IsLiveDataType(quote.DataType) {
		return 0, 0, refusePreviewCode(previewQuoteNotLiveCode, errBadRequest("allowance-limit requires live bid/ask data"))
	}
	option := strings.EqualFold(strings.TrimSpace(contract.SecType), "OPT")
	switch action {
	case rpc.OrderActionSell:
		if quote.Bid == nil || !positiveFinite(*quote.Bid) || (quote.Ask != nil && *quote.Ask <= *quote.Bid) {
			return 0, 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest("allowance-limit requires a live bid to sell into"))
		}
		bid := *quote.Bid
		tick := max(patientLimitTick(contract, quote, bid), contract.MinTick)
		limit := min(ceilPriceToTick(bid*(1-allowance.Pct/100), tick), bid)
		if option {
			limit = min(limit, floorPriceToTick(bid-tick, tick))
		}
		if !positiveFinite(limit) {
			return 0, 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest(fmt.Sprintf("allowance-limit leaves no positive price %.2f%% below the bid %.4f", allowance.Pct, bid)))
		}
		return roundPrice(limit), bid, nil
	case rpc.OrderActionBuy:
		if quote.Ask == nil || !positiveFinite(*quote.Ask) || (quote.Bid != nil && *quote.Ask <= *quote.Bid) {
			return 0, 0, refusePreviewCode(previewQuoteNotTwoSidedCode, errBadRequest("allowance-limit requires a live ask to buy from"))
		}
		ask := *quote.Ask
		tick := max(patientLimitTick(contract, quote, ask), contract.MinTick)
		limit := max(floorPriceToTick(ask*(1+allowance.Pct/100), tick), ask)
		if option {
			limit = max(limit, ceilPriceToTick(ask+tick, tick))
		}
		return roundPrice(limit), ask, nil
	default:
		return 0, 0, errBadRequest("action must be buy or sell")
	}
}

func requireFreshPreviewQuote(quote rpc.OrderQuoteSnapshot, useCase string) error {
	if quote.Stale {
		reason := strings.TrimSpace(quote.StaleReason)
		if reason == "" {
			reason = "quote data is stale"
		}
		return refusePreviewCode(previewQuoteStaleCode, errBadRequest(fmt.Sprintf("%s requires fresh quote data: %s", useCase, reason)))
	}
	if quote.SessionContext != nil && !quote.SessionContext.IsOpen {
		label := strings.TrimSpace(quote.SessionContext.State)
		if label == "" {
			label = "market is closed"
		}
		return refusePreviewCode(previewMarketClosedCode, errBadRequest(fmt.Sprintf("%s requires an open market session: %s", useCase, label)))
	}
	return nil
}

func priceTick(price float64) float64 {
	if price < 1 {
		return 0.0001
	}
	return 0.01
}

// US option exchanges enforce minimum price variations in bands: $0.01 below
// $3.00 and $0.05 at/above for penny-program classes, coarser for the rest.
// Contract-details MinTick is the cross-venue minimum (the penny grid), so it
// alone under-rounds above the band boundary — broker error 110 at WhatIf.
const (
	optionPennyBandCeiling = 3.00
	optionCoarseTick       = 0.05
)

// patientLimitTick returns the price grid a patient-limit draft must land on.
// Stocks keep the static grid. Options step on the banded MPV grid above:
// $0.05 at/above $3.00 unless the live tape proves the class quotes pennies
// there, never finer than $0.01, and never finer than the broker-reported
// MinTick. The broker's per-route market rule (Connector.OrderPriceIncrements,
// read by the add and setup paths) would be the precise per-class source;
// this function does not read it, so this conservative band keeps drafts on
// the enforceable grid and broker WhatIf stays the fail-closed backstop.
func patientLimitTick(contract rpc.ContractParams, quote rpc.OrderQuoteSnapshot, mid float64) float64 {
	if strings.ToUpper(strings.TrimSpace(contract.SecType)) != "OPT" {
		return priceTick(mid)
	}
	tick := 0.01
	if mid >= optionPennyBandCeiling && !quoteProvesPennyIncrements(quote) {
		tick = optionCoarseTick
	}
	return max(tick, contract.MinTick)
}

// quoteProvesPennyIncrements reports whether the live tape shows the venue
// accepting penny option prices at/above the band boundary: a bid or ask
// at/above $3.00 sitting off the nickel grid can only print for a class
// quoting pennies at that level. Quote sides below $3.00 prove nothing —
// penny-program classes quote pennies there yet still step $0.05 above.
func quoteProvesPennyIncrements(quote rpc.OrderQuoteSnapshot) bool {
	for _, side := range []*float64{quote.Bid, quote.Ask} {
		if side == nil || *side < optionPennyBandCeiling {
			continue
		}
		// Wire quotes arrive float32-truncated (19.05 reads back as
		// 19.049999...): snap to the penny grid before testing nickel
		// alignment, or the noise itself reads as penny proof.
		cents := math.Round(*side * 100)
		if math.Mod(cents, 5) != 0 {
			return true
		}
	}
	return false
}

func roundPrice(price float64) float64 {
	return math.Round(price*10000) / 10000
}

func trailMinimumTick(contract rpc.ContractParams, price float64) float64 {
	// Prefer the broker-reported venue increment (MiFID-banded grids on
	// Xetra make the static 0.01 wrong for e.g. EUR names above €100 —
	// broker error 110 at WhatIf/place). Zero means unresolved: fall back
	// to the static US-style grid and let WhatIf fail closed.
	if contract.MinTick > 0 {
		return contract.MinTick
	}
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "ETF":
		return 0.01
	default:
		return priceTick(price)
	}
}

func ceilPriceToTick(price, tick float64) float64 {
	if tick <= 0 {
		return roundPrice(price)
	}
	return roundPrice(math.Ceil((price-1e-9)/tick) * tick)
}

func floorPriceToTick(price, tick float64) float64 {
	if tick <= 0 {
		return roundPrice(price)
	}
	return roundPrice(math.Floor((price+1e-9)/tick) * tick)
}

func roundStopPriceForContract(action string, price float64, contract rpc.ContractParams) float64 {
	tick := trailMinimumTick(contract, price)
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return ceilPriceToTick(price, tick)
	}
	return floorPriceToTick(price, tick)
}

func trailingStopInitialPriceForContract(action string, reference, trailAbs float64, contract rpc.ContractParams) float64 {
	if reference <= 0 || trailAbs <= 0 {
		return 0
	}
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return roundStopPriceForContract(action, reference+trailAbs, contract)
	}
	return roundStopPriceForContract(action, max(reference-trailAbs, 0.0001), contract)
}

func contractMultiplier(contract rpc.ContractParams) int {
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "ETF":
		return 1
	case "OPT":
		if contract.Multiplier > 0 {
			return contract.Multiplier
		}
		return 100
	default:
		if contract.Multiplier > 0 {
			return contract.Multiplier
		}
		return 1
	}
}

func classifyPositionEffect(before, after float64) string {
	switch {
	case before == 0 && after > 0:
		return rpc.OrderPositionEffectOpen
	case before > 0 && after > before:
		return rpc.OrderPositionEffectIncrease
	case before > 0 && after > 0 && after < before:
		return rpc.OrderPositionEffectReduce
	case before > 0 && after == 0:
		return rpc.OrderPositionEffectClose
	case before == 0 && after < 0:
		return rpc.OrderPositionEffectOpenShort
	case before >= 0 && after < 0:
		return rpc.OrderPositionEffectFlip
	case before < 0 && after > 0:
		return rpc.OrderPositionEffectFlip
	case before < 0 && after == 0:
		return rpc.OrderPositionEffectClose
	case before < 0 && after < 0 && math.Abs(after) < math.Abs(before):
		return rpc.OrderPositionEffectReduce
	case before < 0 && after < before:
		return rpc.OrderPositionEffectIncrease
	default:
		return rpc.OrderPositionEffectIncrease
	}
}

func stockShortOrFlip(effect string) bool {
	return effect == rpc.OrderPositionEffectFlip || effect == rpc.OrderPositionEffectOpenShort
}

// isRiskReducing describes the arithmetic effect against the current position.
// It does not itself grant a control exemption: validateOrderRiskAuthority
// admits an apparent exit past a cap only with the evidence it requires,
// including a current all-client open-order snapshot.
func isRiskReducing(effect string) bool {
	return effect == rpc.OrderPositionEffectClose || effect == rpc.OrderPositionEffectReduce
}

func optionSellToOpen(action, effect string) bool {
	return action == rpc.OrderActionSell && (effect == rpc.OrderPositionEffectOpenShort || effect == rpc.OrderPositionEffectFlip)
}

func orderOpenCloseForEffect(effect string) string {
	switch effect {
	case rpc.OrderPositionEffectClose, rpc.OrderPositionEffectReduce:
		return "C"
	default:
		return "O"
	}
}

func previewWhatIfUnavailable() rpc.OrderWhatIfResult {
	return rpc.OrderWhatIfResult{
		Status:            rpc.OrderWhatIfStatusUnavailable,
		RequiredForSubmit: true,
		Available:         false,
		Message:           "Broker WhatIf did not return an accepted preview; no broker order was placed.",
		Action:            "Run order preview again with a ready broker WhatIf path before any submit attempt.",
	}
}

func previewWhatIfUnavailableWithMessage(message string) rpc.OrderWhatIfResult {
	out := previewWhatIfUnavailable()
	if msg := strings.TrimSpace(message); msg != "" {
		out.Message = msg
		out.Action = "Resolve broker WhatIf availability and run order preview again before any submit attempt."
	}
	return out
}

func previewWhatIfJournalMessage(whatIf rpc.OrderWhatIfResult) string {
	switch whatIf.Status {
	case rpc.OrderWhatIfStatusAccepted:
		return "preview token minted with broker WhatIf acceptance; no broker order was placed"
	case rpc.OrderWhatIfStatusRejected:
		return "preview token minted with broker WhatIf rejection; later place gate must reject this token"
	default:
		return "preview token minted; broker WhatIf unavailable or not accepted"
	}
}

func previewWhatIfWarnings(whatIf rpc.OrderWhatIfResult) []rpc.DataWarning {
	switch whatIf.Status {
	case rpc.OrderWhatIfStatusAccepted:
		return nil
	case rpc.OrderWhatIfStatusRejected:
		msg := strings.TrimSpace(whatIf.Message)
		if msg == "" {
			msg = "Broker WhatIf rejected this order draft."
		}
		action := strings.TrimSpace(whatIf.Action)
		if action == "" {
			action = "Adjust the draft and preview again before any submit attempt."
		}
		return []rpc.DataWarning{{
			Code:     "broker_what_if_rejected",
			Severity: "error",
			Message:  msg,
			Action:   action,
		}}
	default:
		return []rpc.DataWarning{{
			Code:     "broker_what_if_unavailable",
			Severity: "warning",
			Message:  "Broker WhatIf did not accept this draft; this preview token cannot bypass the later broker-WhatIf submit gate.",
			Action:   "Use this token only as preview evidence until broker WhatIf returns accepted for the exact draft.",
		}}
	}
}

func previewOrderRef(now time.Time) string {
	tokenID, err := randomTokenID()
	if err != nil {
		return "canary-" + now.UTC().Format("20060102-150405")
	}
	return "canary-" + now.UTC().Format("20060102-150405") + "-" + tokenID[:8]
}

func replaceTargetFromView(view rpc.OrderView) orderPreviewReplaceTarget {
	if view.OrderRef == "" && view.ReservedOrderID == 0 && view.PermID == 0 {
		return orderPreviewReplaceTarget{}
	}
	return orderPreviewReplaceTarget{
		EntryLink: view.EntryLink, FixedStopPrice: view.FixedStopPrice,
		OrderRef:        view.OrderRef,
		ReservedOrderID: view.ReservedOrderID,
		PermID:          view.PermID,
		ClientID:        view.ClientID,
		Account:         view.Account,
		Endpoint:        view.Endpoint,
		Mode:            view.Mode,
		Status:          view.Status,
		LifecycleStatus: view.LifecycleStatus,
		ConID:           view.ConID,
		Symbol:          view.Symbol,
		SecType:         view.SecType,
		Exchange:        view.Exchange,
		PrimaryExch:     view.PrimaryExch,
		Currency:        view.Currency,
		LocalSymbol:     view.LocalSymbol,
		TradingClass:    view.TradingClass,
		Expiry:          view.Expiry,
		Strike:          view.Strike,
		Right:           view.Right,
		Multiplier:      view.Multiplier,
		OrderType:       view.OrderType,
		TIF:             view.TIF,
		TriggerMethod:   view.TriggerMethod,
		Quantity:        view.Quantity,
		Filled:          view.Filled,
		Remaining:       view.Remaining,
		LimitPrice:      view.LimitPrice,
		Trail:           cloneTrailSpec(view.Trail),
		OutsideRTH:      view.OutsideRTH,
	}
}

// previewMinTickTimeout bounds the one-off broker contract-details fetch a
// preview pays on a cold cache. Trail rounding falls back to the static grid
// when it expires; broker WhatIf stays the fail-closed backstop.
const previewMinTickTimeout = 2 * time.Second

// resolveContractMinTick returns the venue minimum price increment for a
// contract: the cached value when known, otherwise one broker
// contract-details fetch per conID, cached for the daemon lifetime (venue
// ticks are static for practical purposes). Returns 0 when unresolved.
//
// Generation and preview must round trail prices on the same grid — the
// proposal-vs-preview drift gate compares them exactly — which is why both
// paths resolve through this single cache.
func (s *Server) resolveContractMinTick(ctx context.Context, contract rpc.ContractParams, timeout time.Duration) float64 {
	if s == nil {
		return 0
	}
	if tick := s.cachedContractMinTick(contract.ConID); tick > 0 {
		return tick
	}
	c := s.gatewayConnector()
	if c == nil || contract.Symbol == "" {
		return 0
	}
	detail, err := c.ContractDetailsFirst(ctx, *previewIBKRContract(contract), timeout)
	if err != nil || detail == nil || detail.MinTick <= 0 {
		return 0
	}
	tick := detail.MinTick
	// IBKR's contract-details MinTick is the minimum across *all* valid
	// venues (midpoint/dark pools report 0.0001 for EUR names) — finer than
	// the lit-venue trading grid. Clamp stocks to the cent floor so
	// resolution can only coarsen rounding, never emit sub-cent prices the
	// venue rejects; broker WhatIf remains the fail-closed arbiter.
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "ETF":
		tick = max(tick, 0.01)
	}
	conID := contract.ConID
	if conID == 0 {
		conID = detail.ConID
	}
	s.storeContractMinTick(conID, tick)
	return tick
}

func (s *Server) cachedContractMinTick(conID int) float64 {
	if s == nil || conID == 0 {
		return 0
	}
	s.marketCaches.minTickMu.Lock()
	defer s.marketCaches.minTickMu.Unlock()
	return s.marketCaches.minTickByConID[conID]
}

// trailRedemptionGuard re-checks a trailing-stop draft against the live
// market at token redemption so a moved market cannot turn a protective
// stop into an immediate trigger.
//
//lint:ignore U1000 used by the trading-tag order redemption path
func (s *Server) trailRedemptionGuard(ctx context.Context, draft rpc.OrderDraft) string {
	if draft.Trail == nil || draft.Trail.InitialStopPrice <= 0 {
		return ""
	}
	quote, err := s.fetchPreviewQuote(ctx, draft.Contract, previewMinTickTimeout)
	if err != nil {
		return ""
	}
	stop := draft.Trail.InitialStopPrice
	if strings.EqualFold(draft.Action, rpc.OrderActionSell) {
		if quote.Bid != nil && *quote.Bid > 0 && stop >= *quote.Bid {
			return fmt.Sprintf("stale trail reference: initial stop %.4f is at/above the current bid %.4f and would trigger immediately; preview again", stop, *quote.Bid)
		}
		return ""
	}
	if quote.Ask != nil && *quote.Ask > 0 && stop <= *quote.Ask {
		return fmt.Sprintf("stale trail reference: initial stop %.4f is at/below the current ask %.4f and would trigger immediately; preview again", stop, *quote.Ask)
	}
	return ""
}

func (s *Server) storeContractMinTick(conID int, tick float64) {
	if s == nil || conID == 0 || tick <= 0 {
		return
	}
	s.marketCaches.minTickMu.Lock()
	defer s.marketCaches.minTickMu.Unlock()
	if s.marketCaches.minTickByConID == nil {
		s.marketCaches.minTickByConID = map[int]float64{}
	}
	s.marketCaches.minTickByConID[conID] = tick
}
