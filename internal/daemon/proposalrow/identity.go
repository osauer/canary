// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// RevisionBasis is what a revision hashes. The list revision
// fills Proposal with every row's terms; a row revision fills Row with its
// own, so the two never collide and the list's bytes are unchanged.
type RevisionBasis struct {
	Policy   rpc.Fingerprint                     `json:"policy"`
	Account  string                              `json:"account"`
	Mode     string                              `json:"mode"`
	Sources  rpc.TradeProposalSourceFingerprints `json:"sources"`
	Proposal []string                            `json:"proposal"`
	Row      []string                            `json:"row,omitempty"`
}

// NewRevisionBasis is the evidence every row of one refresh shares.
func NewRevisionBasis(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope) RevisionBasis {
	stableSources := sources
	if sources.EffectiveRulebook.Key != "" {
		stableSources.Rulebook = &sources.EffectiveRulebook
	}
	stableSources.EffectiveRulebook = rpc.Fingerprint{}
	// Regime and market-event evidence are informative for ranking and blockers,
	// but their source-health fields can advance between list and preview. Keep
	// revision anchored to policy/account/positions so the one-confirm path does
	// not false-stale while refreshed proposals still carry live blockers.
	stableSources.Regime = nil
	stableSources.MarketEvents = nil
	// Account/mode enter the revision directly: the account and positions
	// fingerprints hash risk *buckets*, so two sessions with bucket-equal
	// exposure could otherwise collide on the same revision across a
	// paper/live switch.
	return RevisionBasis{Policy: policy, Account: RevisionAccount(scope), Mode: strings.ToLower(strings.TrimSpace(scope.Mode)), Sources: stableSources}
}

// RevisionAccount is the account as a proposal revision hashes it.
func RevisionAccount(scope stateio.BrokerScope) string {
	return strings.ToUpper(strings.TrimSpace(scope.KeyAccount()))
}

// Hash is the revision.
func (p RevisionBasis) Hash() string {
	raw, _ := json.Marshal(p)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ListRevision binds a whole list of rows, whatever their order: that is the
// ranking, which follows market prices and changes no order's terms.
func ListRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, proposals []rpc.TradeProposal) string {
	byKey := slices.Clone(proposals)
	slices.SortStableFunc(byKey, func(a, b rpc.TradeProposal) int { return strings.Compare(a.Key, b.Key) })
	return RankedListRevision(policy, sources, scope, byKey)
}

// RankedListRevision binds the rows in the order given, as ListRevision did up
// to v5.1.2. It only recognises a list such a build stored.
func RankedListRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, proposals []rpc.TradeProposal) string {
	projection := NewRevisionBasis(policy, sources, scope)
	for _, p := range proposals {
		projection.Proposal = append(projection.Proposal, RevisionTerms(p)...)
	}
	return projection.Hash()
}

// RowRevision binds one row to its own terms and the shared policy,
// account and position evidence, so another row's change leaves it standing:
// a sweep re-sized on a moved net liquidation value, every refresh, must not
// stale a stop the owner is confirming (one Touch ID round-trip outlasts a
// refresh cadence). The cash-sweep row keeps the list revision instead
// (assigned at refresh): its episode chaining and veto window bind the list.
func RowRevision(policy rpc.Fingerprint, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, p rpc.TradeProposal) string {
	projection := NewRevisionBasis(policy, sources, scope)
	projection.Row = RevisionTerms(p)
	return projection.Hash()
}

// RevisionTerms are the lines a row contributes to a revision: its
// key, size and effect, plus the bindings a bucket needs beyond those.
func RevisionTerms(p rpc.TradeProposal) []string {
	terms := []string{p.Key + ":" + strconv.Itoa(p.Quantity) + ":" + p.PositionEffect}
	if p.Bucket == rpc.TradeProposalBucketCashSweep && p.CashSweep != nil {
		// Bind material bill terms and date authority, not routine receipt
		// times, marks, or the daily days-to-maturity countdown.
		s := p.CashSweep
		binding := struct {
			ConID                                                     int
			SecType, Exchange, ContractCurrency, Currency, Instrument string
			Action, Side, QuantityUnit                                string
			FaceValue                                                 float64
			BillConID                                                 int
			BillType, BillInstrument, BillQuantityUnit                string
			BillSource, CUSIP, ISIN, Maturity, MaturitySource         string
			ResolutionSource                                          string
			PriceConvention                                           string
		}{ConID: p.Contract.ConID, SecType: p.Contract.SecType, Exchange: p.Contract.Exchange,
			ContractCurrency: p.Contract.Currency, Currency: s.Currency, Instrument: s.Instrument, Action: p.Action,
			Side: s.Side, QuantityUnit: s.QuantityUnit, FaceValue: s.FaceValue,
			Maturity: s.MaturityDate, MaturitySource: s.MaturitySource, CUSIP: s.CUSIP, ISIN: s.ISIN, ResolutionSource: s.ResolutionSource}
		if b := s.Bill; b != nil {
			binding.BillConID, binding.BillType, binding.BillInstrument = b.ConID, b.SecType, b.Instrument
			binding.BillQuantityUnit = b.QuantityUnit
			binding.ResolutionSource = b.ResolutionSource
			binding.BillSource, binding.CUSIP, binding.ISIN = b.Source, b.CUSIP, b.ISIN
			binding.Maturity, binding.MaturitySource, binding.PriceConvention = b.Maturity, b.MaturitySource, b.PriceConvention
		}
		raw, _ := json.Marshal(binding)
		terms = append(terms, "cash-sweep-material-v1:"+string(raw))
	}
	if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil {
		// A capped fill leaves a new installment even when its order size
		// and the portfolio's exposure buckets stay the same. Bind the
		// exact remaining holding, which the generator confirms against a
		// fresh verdict before sizing. Plan or mark drift without a holding
		// change must not retry an already submitted order.
		terms = append(terms, "mandate-position:"+strconv.FormatFloat(p.PositionQuantity, 'g', -1, 64))
		if p.Mandate.Session != "" {
			// A new session also renews a DAY order that expired unfilled.
			terms = append(terms, "mandate-session:"+p.Mandate.Session)
		}
	}
	if p.Bucket == rpc.TradeProposalBucketCoreRebalance && p.Core != nil && p.Core.Session != "" {
		// A core row is one session's order too: a DAY order that expired
		// unfilled is proposed afresh, as a new revision, the next session.
		terms = append(terms, "core-session:"+p.Core.Session)
	}
	if p.Bucket == rpc.TradeProposalBucketStrategyRebalance && p.Core != nil && p.Core.Session != "" {
		// Another entry's row likewise, under its id.
		terms = append(terms, "strategy-session:"+p.Core.Strategy+":"+p.Core.Session)
	}
	if p.OptionExit != nil {
		// Receipt times/values refresh at preview; scope and resulting role
		// are semantic revision inputs. Never churn solely on receipt time.
		binding := p.OptionExit.EconomicRole
		if p.OptionExit.EconomicEvidence != nil {
			binding += ":" + p.OptionExit.EconomicEvidence.Scope
		}
		// A take shares its trail's key but is another order: a close
		// now, not a broker trail. Bind the difference, so a review of
		// one never resolves to the other.
		if p.OptionExit.Kind == risk.OptionExitActionProfitTake {
			binding = p.OptionExit.Kind + ":" + binding
		}
		terms = append(terms, binding)
	}
	return terms
}

// Served finds the row snap serves under key. A request's revision
// is checked against that row, never the list, so a neighbour's drift
// cannot stale it.
func Served(snap rpc.TradeProposalSnapshot, key string) (rpc.TradeProposal, bool) {
	for _, prop := range snap.Proposals {
		if prop.Key == key {
			return prop, true
		}
	}
	return rpc.TradeProposal{}, false
}

// Key names a row by its bucket, its contract and its side: the same need on
// the same contract is the same row on every refresh.
func Key(bucket string, contract rpc.ContractParams, action string) string {
	exactIdentity := ""
	if contract.ConID > 0 && (strings.EqualFold(contract.SecType, "OPT") || strings.EqualFold(contract.SecType, "OPTION")) {
		exactIdentity = "CONID:" + strconv.Itoa(contract.ConID)
	}
	raw := strings.Join([]string{bucket, exactIdentity, strings.ToUpper(contract.Symbol), strings.ToUpper(contract.SecType), strings.ToUpper(contract.LocalSymbol), strings.ToUpper(contract.TradingClass), strings.ToUpper(contract.Exchange), contract.Expiry, strings.ToUpper(contract.Right), fmt.Sprintf("%.4f", contract.Strike), strings.ToUpper(action)}, "|")
	sum := sha256.Sum256([]byte(raw))
	return bucket + ":" + hex.EncodeToString(sum[:8])
}
