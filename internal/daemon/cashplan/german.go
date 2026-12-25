// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const ResolutionRequestBound = "request_bound"

// GermanBillSource reads the issuer's factsheet for an ISIN and says when the
// read ended: a cold read takes seconds, and the evidence is judged from then.
type GermanBillSource interface {
	GermanBill(ctx context.Context, isin string, now time.Time) (bill bondsource.GermanBill, at time.Time, err error)
}

// germanCandidate binds an exact issuer factsheet to the single
// contract returned by the allowlisted ISIN query. IBCID is only the broker's
// contract identifier; it never becomes issuer identity or held-position proof.
func germanCandidate(ctx context.Context, src GermanBillSource, lines []ibkrlib.BondContractDetails, line ibkrlib.BondContractDetails, isin string, now time.Time) (BillCandidate, error) {
	fail := func(reason string) (BillCandidate, error) {
		return BillCandidate{}, fmt.Errorf("%s", reason)
	}
	if len(lines) == 0 || !ibkrlib.ValidISIN(isin) || !strings.HasPrefix(isin, "DE") || line.ConID <= 0 {
		return fail("German bill resolution needs an exact allowlisted ISIN and contract")
	}
	issuer, now, err := src.GermanBill(ctx, isin, now)
	if err != nil {
		return BillCandidate{}, err
	}
	today := marketcal.UTCDay(now)
	if issuer.ISIN != isin || issuer.FetchedAt.IsZero() || issuer.FetchedAt.After(now) || now.Sub(issuer.FetchedAt) > bondsource.ReceiptMaxAge || issuer.IssueDate.IsZero() || issuer.IssueDate.After(today) || !issuer.IssueDate.Before(issuer.MaturityDate) || !issuer.MaturityDate.After(today) {
		return fail("German issuer evidence is not current, issued, and exact")
	}
	for _, sibling := range lines {
		if sibling.ConID != line.ConID {
			return fail("the ISIN query returned conflicting broker contracts")
		}
		if !sibling.Complete || sibling.SecType != ibkrlib.SecTypeBill || wording.Code(sibling.Currency) != "EUR" || sibling.Coupon != 0 {
			return fail("the exact query did not resolve a complete zero-coupon EUR BILL")
		}
		for _, raw := range []string{sibling.CUSIPField, sibling.SecIDs[ibkrlib.BondIdentifierISIN], sibling.SecIDs[ibkrlib.BondIdentifierCUSIP]} {
			id := strings.ToUpper(strings.TrimSpace(raw))
			if id != "" && id != isin && id != "IBCID"+strconv.Itoa(line.ConID) {
				return fail("the broker's identifier contradicts the requested German bill")
			}
		}
		if strings.TrimSpace(sibling.Maturity) != "" {
			date, ok := sibling.MaturityDate()
			if !ok || !date.Equal(issuer.MaturityDate) {
				return fail("the broker maturity contradicts the German issuer")
			}
		}
		if strings.TrimSpace(sibling.IssueDate) != "" {
			date, ok := sibling.IssueDateValue()
			if !ok || date.After(today) || !date.Before(issuer.MaturityDate) {
				return fail("the broker issue date contradicts an issued German bill")
			}
		}
	}
	return BillCandidate{idType: ibkrlib.BondIdentifierISIN, ID: isin, instrument: policyfiles.SweepDEBubill,
		source: rpc.CashSweepBillSourcePolicyISINs, Maturity: issuer.MaturityDate, Days: marketcal.DaysUntil(today, issuer.MaturityDate),
		MaturitySource: rpc.CashSweepMaturitySourceGermanIssuer, PublicFetchedAt: issuer.FetchedAt.UTC(), ResolutionSource: ResolutionRequestBound, line: &line}, nil
}

// CheckGermanBill repeats the exact ISIN lookup on the preview's
// own broker session before accepting its request-bound ConID. No old lookup
// can substitute for this proof, and held positions cannot call this admission.
func CheckGermanBill(ctx context.Context, src GermanBillSource, lines []ibkrlib.BondContractDetails, line ibkrlib.BondContractDetails, terms rpc.OrderBondTerms, now time.Time) error {
	candidate, err := germanCandidate(ctx, src, lines, line, terms.ISIN, now)
	if err != nil {
		return err
	}
	if candidate.Maturity.Format(time.DateOnly) != terms.Maturity || terms.Instrument != policyfiles.SweepDEBubill || terms.MaturitySource != rpc.CashSweepMaturitySourceGermanIssuer {
		return fmt.Errorf("the German bill's reviewed issuer maturity or instrument changed")
	}
	return nil
}

// HeldGermanBill accepts one fresh allowlisted ISIN mapping, never
// an IBCID label. An unresolved competing query or two aliases remain unknown.
func HeldGermanBill(ctx context.Context, src BillSource, issuerSrc GermanBillSource, cfg policyfiles.SweepCurrency, conID int, now time.Time) (BillCandidate, error) {
	var match BillCandidate
	found := false
	for _, isin := range cfg.ISINs {
		if !strings.HasPrefix(isin, "DE") {
			continue
		}
		lines, err := src.Lines(ctx, ibkrlib.BondIdentifierISIN, isin, "EUR", []string{ibkrlib.SecTypeBill})
		if err != nil {
			return BillCandidate{}, fmt.Errorf("an allowlisted German bill identity could not be confirmed")
		}
		line, _, err := bondline.Pick(lines, "EUR", 0)
		if err != nil {
			return BillCandidate{}, err
		}
		if line.ConID != conID {
			continue
		}
		candidate, err := germanCandidate(ctx, issuerSrc, lines, line, isin, now)
		if err != nil {
			return BillCandidate{}, err
		}
		if found {
			return BillCandidate{}, fmt.Errorf("multiple allowlisted ISINs map to the held contract")
		}
		match, found = candidate, true
	}
	if !found {
		return BillCandidate{}, fmt.Errorf("no exact allowlisted German ISIN maps to the held contract")
	}
	lines, err := src.Held(ctx, conID, "EUR", []string{ibkrlib.SecTypeBill})
	if err != nil {
		return BillCandidate{}, err
	}
	line, _, err := bondline.Pick(lines, "EUR", conID)
	if err != nil {
		return BillCandidate{}, err
	}
	if err := CheckGermanBill(ctx, issuerSrc, lines, line, rpc.OrderBondTerms{Instrument: policyfiles.SweepDEBubill, ISIN: match.ID, Maturity: match.Maturity.Format(time.DateOnly), MaturitySource: rpc.CashSweepMaturitySourceGermanIssuer}, now); err != nil {
		return BillCandidate{}, err
	}
	return match, nil
}
