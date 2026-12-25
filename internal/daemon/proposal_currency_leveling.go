// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/leveling"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Currency leveling (internal-docs/design/currency-leveling.md).
//
// What to repay, from which currencies and how much is planned in the part
// leveling. This file reads the plan's inputs, resolves each pair to its
// contract and makes proposals of the conversions.
//
// Each conversion's quantity is chosen inside its safe band, at its middle,
// and the previous generation's quantity is kept while it stays inside: an
// ordinary ledger-rate update then leaves the row, its revision and its
// review alone.

// currencyLevelingProposals plans and builds the bucket's rows; nil while
// the table is absent or disabled.
func (e *proposalEngine) currencyLevelingProposals(ctx context.Context, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, sources rpc.TradeProposalSourceFingerprints, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalCurrencyLevelingStatus) {
	bucket := policy.Cash.Leveling
	if !bucket.On() || e.underOpenD() {
		return nil, nil
	}
	plan := e.currencyLevelingResolvedPlan(ctx, bucket, e.currencyLevelingInput(ctx, acct, scope, now))
	var out []rpc.TradeProposal
	for _, bundle := range plan.Bundles {
		rows := make([]rpc.TradeProposal, 0, len(bundle.Legs))
		ignored := false
		for _, leg := range bundle.Legs {
			row := currencyLevelingRow(policy, status, sources, now, plan.Status, bundle, leg)
			ignored = ignored || e.isIgnored(scope, row.Key)
			rows = append(rows, row)
		}
		if ignored {
			// A bundle is approved whole: one conversion set aside holds the
			// loan until the plan changes.
			for i := range plan.Status.Currencies {
				if c := &plan.Status.Currencies[i]; c.Currency == bundle.Currency {
					borrowed, _, _ := strings.Cut(c.Reason, ", costing")
					c.State, c.Reason = rpc.CurrencyLevelingStateHold, borrowed+"; you set a conversion of this repayment aside, so it waits until the plan changes"
				}
			}
			continue
		}
		plan.Status.Bundles = append(plan.Status.Bundles, currencyLevelingBundleEntry(rows))
		out = append(out, rows...)
	}
	st := plan.Status
	st.Rows = len(out)
	return out, &st
}

// currencyLevelingBundleEntry is one loan's served bundle from its rows in
// send order: the keys, what the conversions save and cost together within
// the payback window, where the loan lands at the planning prices and the
// cushion in the loan's unit. Its revision is filled once the rows have
// theirs (currencyLevelingBundleRevisions).
func currencyLevelingBundleEntry(rows []rpc.TradeProposal) rpc.TradeProposalCurrencyLevelingBundle {
	b := rows[0].CurrencyLeveling
	entry := rpc.TradeProposalCurrencyLevelingBundle{ID: b.BundleID, Currency: b.Currency, PaybackDays: b.PaybackDays, LandsAt: b.Cash}
	if b.ExchangeRate > 0 {
		entry.Cushion = b.CushionBase / b.ExchangeRate
	}
	for _, row := range rows {
		entry.Keys = append(entry.Keys, row.Key)
		entry.SavingBase += row.CurrencyLeveling.SavingBase
		entry.CostBase += row.CurrencyLeveling.CostBase
		entry.LandsAt += row.CurrencyLeveling.Received
	}
	return entry
}

// currencyLevelingResolvedPlan plans, resolves every planned pair to its
// exact contract and plans again without a pair that does not resolve, until
// every conversion names its contract. Bundle ids bind the contract ids.
func (e *proposalEngine) currencyLevelingResolvedPlan(ctx context.Context, bucket *policyfiles.CurrencyLeveling, in leveling.Input) leveling.Plan {
	in.Unpaired = maps.Clone(in.Unpaired)
	if in.Unpaired == nil {
		in.Unpaired = map[string]string{}
	}
	// Every round removes at least one pair, so the rounds are bounded by
	// the pairs a ledger can name.
	for {
		plan := leveling.PlanFor(bucket, in)
		failed := false
		for bi := range plan.Bundles {
			for li := range plan.Bundles[bi].Legs {
				leg := &plan.Bundles[bi].Legs[li]
				resolved, err := e.currencyLevelingPair(ctx, leg.Contract)
				if err != nil {
					in.Unpaired[leg.Contract.LocalSymbol] = err.Error()
					failed = true
					continue
				}
				leg.Contract = resolved
			}
		}
		if !failed {
			for bi := range plan.Bundles {
				id := currencyLevelingBundleID(plan.Bundles[bi])
				for li := range plan.Bundles[bi].Legs {
					plan.Bundles[bi].Legs[li].Block.BundleID = id
				}
			}
			return plan
		}
	}
}

// currencyLevelingInput gathers the planner's inputs for the connected
// scope: the ledger, held while a confirmed fill is newer than it; the order
// cap in force; the interest rates from the broker's statements; the working
// conversions and buy commitments from the complete all-client open-order
// list and the armed queue; and the previous generation's quantities.
func (e *proposalEngine) currencyLevelingInput(ctx context.Context, acct *rpc.AccountResult, scope stateio.BrokerScope, now time.Time) leveling.Input {
	in := leveling.Input{Previous: map[string]int{}}
	e.mu.Lock()
	previous := e.snapshot
	e.mu.Unlock()
	if sameBrokerScope(stateio.RecordScope(previous.Broker, previous.AccountID, previous.AccountMode), scope) {
		for _, p := range previous.Proposals {
			if b := p.CurrencyLeveling; p.Bucket == rpc.TradeProposalBucketCurrencyLeveling && b != nil {
				in.Previous[leveling.Identity(b.Currency, b.Pair, p.Action)] = p.Quantity
			}
		}
	}
	cashNow := now
	if e.server != nil {
		cashNow = e.server.nowUTC()
	}
	in.BaseCurrency, in.Ledger, in.LedgerReason = cashplan.LedgerAt(acct, cashNow)
	toBase := func(ccy string) (float64, bool) {
		row, ok := in.Ledger[ccy]
		return row.ExchangeRate, ok && positiveFinite(row.ExchangeRate)
	}
	in.Rates, in.RatesThrough, in.RatesReason = e.currencyLevelingRates(ctx, scope, toBase, now)
	if e.server == nil {
		in.WorkingReason = "no broker open-order list is attached, so a conversion already working cannot be ruled out"
		in.OrderCapReason = "no daemon"
		return in
	}
	if in.LedgerReason == "" {
		cutoff, err := e.server.cashLedgerFillCutoff(scope)
		switch {
		case errors.Is(err, errOrderJournalAbsent):
			// A build without trading keeps no order journal and sends
			// nothing, so no fill of Canary's can be newer than the ledger.
		case err != nil:
			in.LedgerReason = "Canary's order journal cannot show whether a fill is newer than the ledger, so the balances may already be out of date"
		case !cutoff.IsZero() && (acct.Authority.AsOf.IsZero() || acct.Authority.AsOf.Before(cutoff)):
			in.LedgerReason = "the ledger predates a confirmed fill; waiting for the broker's post-fill balances"
		}
	}
	if limits := e.server.orderLimitsInForce(in.BaseCurrency); limits.Complete {
		in.OrderCapBase = limits.CapBase
	} else {
		in.OrderCapReason = nonEmptyString(limits.Summary, "[order_limits] is incomplete")
	}
	snapshot, snapScope, err := e.server.brokerOpenOrderInventory(ctx, false)
	if err != nil || !sameBrokerScope(snapScope, scope) {
		in.WorkingReason = "the broker's complete open-order list is unavailable, so a conversion already working cannot be ruled out"
		return in
	}
	in.Working = leveling.WorkingFrom(snapshot.Orders, scope)
	journal, err := e.server.readOrderJournal()
	if err != nil {
		in.CommittedUnknown = map[string]string{"": "durable working-order evidence is unavailable, so committed cash is unknown"}
		return in
	}
	e.server.mu.Lock()
	ep := e.server.endpoint
	e.server.mu.Unlock()
	endpoint := e.server.tradingStatus(ep).Endpoint
	staged, serr := e.server.waitingStagedOrders(scope, "", stagedOrderListedRefs(snapshot.Orders, journal.Views))
	if serr != nil {
		in.CommittedUnknown = map[string]string{"": "the record of orders Canary staged in TWS cannot be read, so committed cash is unknown"}
		return in
	}
	in.Committed, in.CommittedUnknown = cashplan.PrincipalCommitted(snapshot.Orders, queuedBuys(e.queued.list(), scope), scope,
		cashplan.SendEvidence{Events: journal.Rows, Views: journal.Views, Now: now, Endpoint: endpoint})
	cashplan.AddStagedPrincipal(in.Committed, in.CommittedUnknown, staged)
	return in
}

// currencyLevelingPairs caches resolved IDEALPRO pairs by pair name.
type currencyLevelingPairs struct {
	mu     sync.Mutex
	byPair map[string]rpc.ContractParams
}

// currencyLevelingPairWait bounds one contract-details read for a pair.
const currencyLevelingPairWait = 3 * time.Second

// currencyLevelingPair resolves pair to its exact IDEALPRO contract once per
// daemon and keeps it.
func (e *proposalEngine) currencyLevelingPair(ctx context.Context, pair rpc.ContractParams) (rpc.ContractParams, error) {
	e.levelingPairs.mu.Lock()
	cached, ok := e.levelingPairs.byPair[pair.LocalSymbol]
	e.levelingPairs.mu.Unlock()
	if ok {
		return cached, nil
	}
	if e.server == nil {
		return rpc.ContractParams{}, errors.New("no broker connection")
	}
	resolved := pair
	if seam := e.server.testSeams.orderContractResolverForTest; seam != nil {
		r, err := seam(ctx, pair, currencyLevelingPairWait)
		if err != nil {
			return rpc.ContractParams{}, err
		}
		resolved.ConID, resolved.MinTick = r.ConID, r.MinTick
	} else {
		c := e.server.gatewayConnector()
		if c == nil {
			return rpc.ContractParams{}, errors.New("no broker connection")
		}
		detail, err := c.ContractDetailsFirst(ctx, *previewIBKRContract(pair), currencyLevelingPairWait)
		switch {
		case err != nil:
			return rpc.ContractParams{}, err
		case detail == nil || !strings.EqualFold(detail.SecType, "CASH") || normCcy(detail.Symbol) != pair.Symbol || normCcy(detail.Currency) != pair.Currency:
			return rpc.ContractParams{}, errors.New("the broker answered with another contract")
		}
		resolved.ConID, resolved.MinTick = detail.ConID, detail.MinTick
	}
	if resolved.ConID <= 0 {
		return rpc.ContractParams{}, errors.New("the broker returned no contract id")
	}
	e.levelingPairs.mu.Lock()
	if e.levelingPairs.byPair == nil {
		e.levelingPairs.byPair = map[string]rpc.ContractParams{}
	}
	e.levelingPairs.byPair[pair.LocalSymbol] = resolved
	e.levelingPairs.mu.Unlock()
	return resolved, nil
}

// currencyLevelingRow builds one conversion proposal on the pair's exact
// contract.
func currencyLevelingRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, st rpc.TradeProposalCurrencyLevelingStatus, bundle leveling.Bundle, leg leveling.Leg) rpc.TradeProposal {
	b := rpc.CloneProposalCurrencyLeveling(leg.Block)
	base := st.BaseCurrency
	received := 0.0
	for _, l := range bundle.Legs {
		received += l.Block.Received
	}
	p := rpc.TradeProposal{
		Key: currencyLevelingKey(b.Currency, b.Pair, leg.Action, leg.Contract.ConID), State: rpc.TradeProposalStateGenerated, Bucket: rpc.TradeProposalBucketCurrencyLeveling,
		Symbol: b.Pair, SecType: "CASH", Action: leg.Action, Quantity: leg.Quantity, MaxQuantity: leg.Quantity,
		PositionEffect: rpc.OrderPositionEffectReduce, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Contract: leg.Contract,
		Reason:   currencyLevelingReason(b, base, received),
		PolicyID: policy.PolicyID, PolicyVersion: policy.PolicyVersion, PolicyFingerprint: status.Fingerprint, SourceFingerprints: sources, CreatedAt: now,
		CurrencyLeveling: b, NeverSkipVeto: true,
	}
	funding := fmt.Sprintf("%s trade-date cash %s funds it", b.FundingCurrency, leveling.Money(b.FundingCash, b.FundingCurrency, true))
	if b.FundingCommitted > 0 {
		funding += fmt.Sprintf(" (%s of it backs working and armed buys and is left alone)", leveling.Money(b.FundingCommitted, b.FundingCurrency, false))
	}
	p.Details = []string{
		fmt.Sprintf("%s trade-date cash %s (%s at the ledger rate %s); the repayment lands it between 0 and %s (cushion %s), never above",
			b.Currency, leveling.Money(b.Cash, b.Currency, true), leveling.Money(b.Cash*b.ExchangeRate, base, true), strconv.FormatFloat(b.ExchangeRate, 'f', 6, 64),
			leveling.Money(b.CushionBase/b.ExchangeRate, b.Currency, true), leveling.Money(b.CushionBase, base, false)),
		funding + fmt.Sprintf("; this conversion may spend at most %s of it and leaves it about %s", leveling.Money(b.Allotment, b.FundingCurrency, false), leveling.Money(b.FundingCash-b.Spent, b.FundingCurrency, true)),
		fmt.Sprintf("%s %s %s on IDEALPRO (contract %d), sized at %s from the ledger rates; the preview reads a live bid and ask and sends a limit at most %s bp from the mid, which can bring in no more than this conversion's share of the target",
			leg.Action, briefview.Thousands(float64(leg.Quantity), 0), b.Pair, leg.Contract.ConID, strconv.FormatFloat(b.PlanningPrice, 'f', 5, 64), strconv.FormatFloat(b.MaxSlippageBP, 'f', -1, 64)),
		currencyLevelingRatesLine(b, base),
		fmt.Sprintf("the loan's conversions together are held to the order cap in force, %s; FX spot settles in two days and the margin interest stops on the settled balance", leveling.Money(b.OrderCapBase, base, false)),
	}
	if b.Legs > 1 {
		p.Details = append(p.Details, fmt.Sprintf("conversion %d of %d repaying the %s loan, cheapest currency first; the %d are approved and sent together", b.Leg, b.Legs, b.Currency, b.Legs))
	}
	if b.HeldToCap {
		p.Details = append(p.Details, "held to the order cap in force; the next cycle repays the rest")
	}
	if b.FundingShort {
		p.Details = append(p.Details, "the currencies allowed to pay hold less than the loan; leveling never borrows one currency to repay another")
	}
	approval := "you approve each conversion; leveling is never pre-authorised"
	if b.Legs > 1 {
		approval = "you approve the repayment as a whole; leveling is never pre-authorised"
	}
	p.Details = append(p.Details, approval)
	return p
}

// currencyLevelingRatesLine states the rates a conversion was weighed on,
// where they come from and what it saves against what it can cost.
func currencyLevelingRatesLine(b *rpc.TradeProposalCurrencyLeveling, base string) string {
	source := "the broker's statements to " + b.LoanRateThrough
	if b.FundingRateThrough != b.LoanRateThrough {
		source = fmt.Sprintf("the broker's statements (%s to %s, %s to %s)", b.Currency, b.LoanRateThrough, b.FundingCurrency, b.FundingRateThrough)
	}
	line := fmt.Sprintf("the %s loan costs %s a year and %s cash earns %s, from %s; within %d days this conversion saves about %s and costs at most %s",
		b.Currency, leveling.Percent(b.LoanRate), b.FundingCurrency, leveling.Percent(b.FundingRate), source,
		b.PaybackDays, leveling.Money(b.SavingBase, base, false), leveling.Money(b.CostBase, base, false))
	if b.LoanRateBound {
		line += fmt.Sprintf("; %s was not borrowed lately, so what its cash earns stands in for what the loan costs", b.Currency)
	}
	if b.FundingRateBound {
		line += fmt.Sprintf("; %s held no cash lately, so what its loan costs stands in for what its cash earns", b.FundingCurrency)
	}
	return line
}

// currencyLevelingReason is the row's one short line for Desk: what, why.
// received is what the loan's conversions bring in together.
func currencyLevelingReason(b *rpc.TradeProposalCurrencyLeveling, base string, received float64) string {
	part := ""
	if b.Legs > 1 {
		part = fmt.Sprintf(" (%d of %d for the %s loan)", b.Leg, b.Legs, b.Currency)
	}
	brings := "this brings it"
	if b.Legs > 1 {
		brings = fmt.Sprintf("the %d bring it", b.Legs)
	}
	return fmt.Sprintf("Convert %s into about %s%s: %s cash is %s, a margin loan beyond the %s band; %s to about %s",
		leveling.Money(b.Spent, b.FundingCurrency, false), leveling.Money(b.Received, b.Currency, false), part, b.Currency,
		leveling.Money(b.Cash, b.Currency, true), leveling.Money(b.TriggerBase, base, false), brings, leveling.Money(b.Cash+received, b.Currency, true))
}

// currencyLevelingKey is a row's stable key: its identity and the pair's
// contract id, so a preview or submit of a key converts on the contract the
// owner saw. Amounts change the row's revision, never its key.
func currencyLevelingKey(ccy, pair, action string, conID int) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{rpc.TradeProposalBucketCurrencyLeveling, leveling.Identity(ccy, pair, action), strconv.Itoa(conID)}, "|")))
	return rpc.TradeProposalBucketCurrencyLeveling + ":" + hex.EncodeToString(sum[:8])
}

// currencyLevelingBundleID names a loan's set of conversions: the loan and
// each conversion's identity and contract id, in order.
func currencyLevelingBundleID(bundle leveling.Bundle) string {
	parts := []string{rpc.TradeProposalBucketCurrencyLeveling, "bundle", bundle.Currency}
	for _, leg := range bundle.Legs {
		parts = append(parts, leveling.Identity(bundle.Currency, leg.Contract.LocalSymbol, leg.Action), strconv.Itoa(leg.Contract.ConID))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return rpc.TradeProposalBucketCurrencyLeveling + "-bundle:" + hex.EncodeToString(sum[:8])
}

// currencyLevelingBundleRevision binds a bundle to its rows' keys and
// revisions, in send order.
func currencyLevelingBundleRevision(rows []rpc.TradeProposal) string {
	parts := []string{"currency-leveling-bundle-v1"}
	for _, row := range rows {
		parts = append(parts, row.Key, row.Revision)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:16])
}

// currencyLevelingBundleRevisions fills each served bundle's revision once
// the rows' revisions are known.
func currencyLevelingBundleRevisions(st *rpc.TradeProposalCurrencyLevelingStatus, proposals []rpc.TradeProposal) {
	if st == nil {
		return
	}
	byKey := map[string]rpc.TradeProposal{}
	for _, p := range proposals {
		if p.Bucket == rpc.TradeProposalBucketCurrencyLeveling {
			byKey[p.Key] = p
		}
	}
	for i := range st.Bundles {
		rows := make([]rpc.TradeProposal, 0, len(st.Bundles[i].Keys))
		for _, key := range st.Bundles[i].Keys {
			rows = append(rows, byKey[key])
		}
		st.Bundles[i].Revision = currencyLevelingBundleRevision(rows)
	}
}

// currencyLevelingCounts counts the bucket's rows.
func currencyLevelingCounts(proposals []rpc.TradeProposal) int {
	n := 0
	for _, p := range proposals {
		if p.Bucket == rpc.TradeProposalBucketCurrencyLeveling {
			n++
		}
	}
	return n
}
