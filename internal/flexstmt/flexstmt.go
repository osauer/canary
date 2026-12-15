// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package flexstmt parses IBKR Flex query statements into typed records
// for the post-trade reconciliation engine
// (internal-docs/design/post-trade-truth.md). Pure parsing: no I/O, no policy, no
// matching. Statement content is untrusted broker data — everything is
// extracted through typed attributes, an unknown cash-transaction type
// lands in Uncategorized rather than being dropped, and nothing in a
// statement can carry an instruction anywhere.
package flexstmt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cash-transaction categories after classification.
const (
	// CategoryFlow is an external capital flow (deposit/withdrawal) —
	// the lines the declared ledger must account for.
	CategoryFlow = "flow"
	// CategoryClassified is a known non-flow line (dividend, interest,
	// fee, tax, …): legitimate P&L, excluded from flow matching by type.
	CategoryClassified = "classified"
	// CategoryUncategorized is a line type this parser does not know.
	// Always surfaced as an exception downstream, never silently dropped.
	CategoryUncategorized = "uncategorized"
)

// knownNonFlowTypes maps Flex cash-transaction type strings that are
// account P&L, not external flows. Everything not here and not
// "Deposits/Withdrawals" is uncategorized.
var knownNonFlowTypes = map[string]bool{
	"Dividends":                    true,
	"Payment In Lieu Of Dividends": true,
	"Withholding Tax":              true,
	"Broker Interest Paid":         true,
	"Broker Interest Received":     true,
	"Bond Interest Paid":           true,
	"Bond Interest Received":       true,
	"Other Fees":                   true,
	"Commission Adjustments":       true,
	"Price Adjustments":            true,
}

// CashLine is one classified cash-transaction line.
type CashLine struct {
	// ID is the broker transactionID when present, else a stable hash of
	// the line's identifying attributes. Restatements supersede by ID.
	ID            string
	TransactionID string
	Category      string // flow | classified | uncategorized
	Type          string // raw Flex type attribute
	Currency      string
	// Amount is nil when the statement omitted the amount attribute. An
	// explicit zero remains a present value.
	Amount *float64
	// AmountBase is Amount converted at the statement's fxRateToBase;
	// nil when the statement carried no amount or no usable rate (never
	// fabricated).
	AmountBase  *float64
	ValueDate   time.Time // settleDate when present, else dateTime's day
	Description string
}

// Transfer is one position/cash transfer (ACATS, internal). Treated as a
// flow candidate downstream; a transfer with no computable base amount is
// an uncategorized exception, not a guess.
type Transfer struct {
	ID            string
	TransactionID string
	AccountID     string
	ConID         int64
	Symbol        string
	AssetClass    string
	Currency      string
	Direction     string // IN | OUT
	Date          time.Time
	Quantity      *float64
	// CashTransfer is nil when the statement omitted the cashTransfer
	// attribute. An explicit zero remains a present value.
	CashTransfer *float64
	AmountBase   *float64
	Description  string
}

// EquityRow is one day of the base-currency equity series.
type EquityRow struct {
	ReportDate time.Time
	TotalBase  float64
}

// Statement is one parsed Flex statement.
type Statement struct {
	AccountID string
	FromDate  time.Time
	ToDate    time.Time
	// WhenGenerated is IBKR's zone-less generation label, its wall clock kept
	// as UTC for ordering and identity. GeneratedInstant reads it as a time.
	WhenGenerated   time.Time
	ManifestVersion string
	Coverage        []SectionCoverage
	// OptionalCoverage records container presence for optional query sections
	// (FX, cash settlement, cash interest tiers, stock lending) separately from
	// Coverage so core Recon/Edge coverage and fingerprints never shift.
	OptionalCoverage []SectionCoverage
	// CashBalances and SettlementCoverage are optional settlement evidence;
	// they do not change the Recon/Edge reporting query requirements.
	CashBalances       []CashBalance
	CashBalanceError   string
	SettlementCoverage SectionCoverage
	Cash               []CashLine
	Transfers          []Transfer
	Equity             []EquityRow
	Trades             []Trade
	Instruments        []Instrument
	Positions          []OpenPosition
	OptionEvents       []OptionEvent
	CorporateActions   []CorporateAction
	FXRates            []FXRate
	// FX is optional daily currency attribution evidence; its errors do not
	// prevent the existing Recon/Edge parser from retaining a statement.
	FX *FXSnapshot
	// Financing is optional SYEP evidence. Invalid lending rows never prevent
	// the existing reconciliation and Edge sections from being retained.
	Financing *FinancingStatement
	// InterestTiers is the optional "Interest Details (Tiers)" section: the
	// broker's own interest rates per currency, side and tier. Its rows never
	// change what the other sections retain.
	InterestTiers *InterestTiersStatement
}

type xmlFlexQueryResponse struct {
	XMLName    xml.Name `xml:"FlexQueryResponse"`
	Statements []struct {
		AccountID     string `xml:"accountId,attr"`
		FromDate      string `xml:"fromDate,attr"`
		ToDate        string `xml:"toDate,attr"`
		WhenGenerated string `xml:"whenGenerated,attr"`
		Cash          []struct {
			TransactionID string   `xml:"transactionID,attr"`
			Type          string   `xml:"type,attr"`
			Currency      string   `xml:"currency,attr"`
			FXRateToBase  float64  `xml:"fxRateToBase,attr"`
			Amount        *float64 `xml:"amount,attr"`
			DateTime      string   `xml:"dateTime,attr"`
			SettleDate    string   `xml:"settleDate,attr"`
			Description   string   `xml:"description,attr"`
		} `xml:"CashTransactions>CashTransaction"`
		Transfers []struct {
			TransactionID        string   `xml:"transactionID,attr"`
			AccountID            string   `xml:"accountId,attr"`
			ConID                int64    `xml:"conid,attr"`
			Symbol               string   `xml:"symbol,attr"`
			AssetClass           string   `xml:"assetCategory,attr"`
			Currency             string   `xml:"currency,attr"`
			Date                 string   `xml:"date,attr"`
			Direction            string   `xml:"direction,attr"`
			Quantity             *float64 `xml:"quantity,attr"`
			CashTransfer         *float64 `xml:"cashTransfer,attr"`
			PositionAmountInBase float64  `xml:"positionAmountInBase,attr"`
			FXRateToBase         float64  `xml:"fxRateToBase,attr"`
			Description          string   `xml:"description,attr"`
		} `xml:"Transfers>Transfer"`
		Equity []struct {
			ReportDate string `xml:"reportDate,attr"`
			Total      string `xml:"total,attr"`
		} `xml:"EquitySummaryInBase>EquitySummaryByReportDateInBase"`
	} `xml:"FlexStatements>FlexStatement"`
}

// Parse decodes one Flex query response document. It returns an error for
// anything that is not a well-formed statement — including the Flex
// service's own error/status envelope — so a failed fetch can never be
// mistaken for an empty week.
func Parse(data []byte) ([]Statement, error) { return ParseContext(context.Background(), data) }

// ParseContext bounds simultaneous parsing and cancels every XML decoding pass.
func ParseContext(ctx context.Context, data []byte) ([]Statement, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case parseSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-parseSlot }()
	return parseContext(ctx, data)
}

func parseContext(ctx context.Context, data []byte) ([]Statement, error) {
	trimmed := strings.TrimSpace(string(data))
	if strings.Contains(trimmed, "<FlexStatementResponse") {
		return nil, fmt.Errorf("flex service envelope, not a statement (fetch not complete or errored)")
	}
	var doc xmlFlexQueryResponse
	if err := unmarshalContext(ctx, data, &doc); err != nil {
		return nil, fmt.Errorf("parse flex statement: %w", err)
	}
	if len(doc.Statements) == 0 {
		return nil, fmt.Errorf("flex response contains no FlexStatement")
	}
	out := make([]Statement, 0, len(doc.Statements))
	for _, raw := range doc.Statements {
		st := Statement{AccountID: strings.TrimSpace(raw.AccountID)}
		var err error
		if st.FromDate, err = parseFlexDate(raw.FromDate); err != nil {
			return nil, fmt.Errorf("statement fromDate: %w", err)
		}
		if st.ToDate, err = parseFlexDate(raw.ToDate); err != nil {
			return nil, fmt.Errorf("statement toDate: %w", err)
		}
		if st.WhenGenerated, err = parseFlexDate(raw.WhenGenerated); err != nil {
			return nil, fmt.Errorf("statement whenGenerated: %w", err)
		}
		for _, c := range raw.Cash {
			amount := 0.0
			if c.Amount != nil {
				amount = *c.Amount
			}
			line := CashLine{
				TransactionID: strings.TrimSpace(c.TransactionID),
				Type:          strings.TrimSpace(c.Type),
				Currency:      strings.TrimSpace(c.Currency),
				Amount:        c.Amount,
				Description:   strings.TrimSpace(c.Description),
			}
			switch {
			case line.Type == "Deposits/Withdrawals":
				line.Category = CategoryFlow
			case knownNonFlowTypes[line.Type]:
				line.Category = CategoryClassified
			default:
				line.Category = CategoryUncategorized
			}
			if c.Amount != nil && c.FXRateToBase > 0 {
				base := amount * c.FXRateToBase
				line.AmountBase = &base
			}
			dateSrc := c.SettleDate
			if strings.TrimSpace(dateSrc) == "" {
				dateSrc = c.DateTime
			}
			if line.ValueDate, err = parseFlexDate(dateSrc); err != nil {
				return nil, fmt.Errorf("cash transaction date %q: %w", dateSrc, err)
			}
			line.ID = lineID(c.TransactionID, "cash", line.Type, dateSrc, amount, line.Description)
			st.Cash = append(st.Cash, line)
		}
		for _, t := range raw.Transfers {
			tr := Transfer{
				TransactionID: strings.TrimSpace(t.TransactionID),
				AccountID:     firstNonEmpty(t.AccountID, st.AccountID),
				ConID:         t.ConID,
				Symbol:        strings.TrimSpace(t.Symbol),
				AssetClass:    strings.ToUpper(strings.TrimSpace(t.AssetClass)),
				Currency:      strings.ToUpper(strings.TrimSpace(t.Currency)),
				Direction:     strings.ToUpper(strings.TrimSpace(t.Direction)),
				Quantity:      t.Quantity,
				CashTransfer:  t.CashTransfer,
				Description:   strings.TrimSpace(t.Description),
			}
			if tr.Date, err = parseFlexDate(t.Date); err != nil {
				return nil, fmt.Errorf("transfer date: %w", err)
			}
			// A transfer's base value is cash (converted) plus in-kind
			// position value. Only computed from what the line carries.
			var base float64
			var have bool
			if t.CashTransfer != nil && t.FXRateToBase > 0 {
				base += *t.CashTransfer * t.FXRateToBase
				have = true
			}
			if t.PositionAmountInBase != 0 {
				base += t.PositionAmountInBase
				have = true
			}
			if have {
				tr.AmountBase = &base
			}
			amount := t.PositionAmountInBase
			if t.CashTransfer != nil {
				amount += *t.CashTransfer
			}
			tr.ID = brokerRecordID("transfer", tr.TransactionID, tr.AccountID, strconv.FormatInt(tr.ConID, 10), t.Date, tr.Direction, floatText(tr.Quantity), strconv.FormatFloat(amount, 'g', -1, 64))
			st.Transfers = append(st.Transfers, tr)
		}
		for _, e := range raw.Equity {
			total, err := optionalFloat("equity total", e.Total)
			if err != nil {
				return nil, err
			}
			if total == nil {
				return nil, fmt.Errorf("equity total: missing broker amount")
			}
			row := EquityRow{TotalBase: *total}
			if row.ReportDate, err = parseFlexDate(e.ReportDate); err != nil {
				return nil, fmt.Errorf("equity reportDate: %w", err)
			}
			st.Equity = append(st.Equity, row)
		}
		out = append(out, st)
	}
	if err := parseEdgeRecords(ctx, data, out); err != nil {
		return nil, err
	}
	parseCashBalances(ctx, data, out)
	parseFXSnapshots(ctx, data, out)
	parseFinancing(ctx, data, out)
	parseInterestTiers(ctx, data, out)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// parseFlexDate accepts the Flex date shapes: "20260708", "2026-07-08",
// each with an optional ";HHMMSS" time suffix, read as a UTC calendar value:
// report, settle and rate dates are days, not instants. A trade's execution
// time is an instant and goes through parseExecutionTime instead.
func parseFlexDate(v string) (time.Time, error) { return parseFlexDateIn(v, time.UTC) }

// parseFlexDateIn reads a Flex date or date-time as a wall clock in loc and
// returns the instant in UTC.
func parseFlexDateIn(v string, loc *time.Location) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, fmt.Errorf("empty date")
	}
	datePart, timePart, hasTime := strings.Cut(v, ";")
	layout := "20060102"
	if strings.Contains(datePart, "-") {
		layout = "2006-01-02"
	}
	var parsed time.Time
	var err error
	if hasTime {
		parsed, err = time.ParseInLocation(layout+";150405", datePart+";"+timePart, loc)
	} else {
		parsed, err = time.ParseInLocation(layout, datePart, loc)
	}
	if err != nil {
		return time.Time{}, err
	}
	return parsed.UTC(), nil
}

// statementLocationName is the zone of the broker's statement clock. IBKR
// writes every Activity Flex trade time in US Eastern time, whatever the
// exchange, and the statement names no zone: in the retained statements
// (checked 2026-10-19) NYSE fills sit between 09:30 and 16:00 and Xetra
// fills between 03:00 and 11:30 on this clock, which no other zone explains
// (as UTC the NYSE fills would be pre-market; as exchange time the Xetra
// fills would precede its open).
const statementLocationName = "America/New_York"

var statementLocation = sync.OnceValue(func() *time.Location {
	loc, err := time.LoadLocation(statementLocationName)
	if err != nil {
		// cmd/canary embeds the zone database; a build without it falls back
		// to standard time, off by an hour in summer rather than by the
		// whole offset.
		return time.FixedZone("EST", -5*3600)
	}
	return loc
})

// StatementLocation is the zone the statement's trade times are written in.
func StatementLocation() *time.Location { return statementLocation() }

// GeneratedInstant reads a whenGenerated label as the instant IBKR generated
// the statement. IBKR writes it on the statement clock, US Eastern: each of
// the 506 retained statements arrived 4 h (EDT) or 5 h (EST) after its label
// (checked 2026-12-13). Use it wherever a generation time meets a real clock.
func GeneratedInstant(label time.Time) time.Time {
	if label.IsZero() {
		return label
	}
	l := label.UTC()
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), StatementLocation()).UTC()
}

// lineID prefers the broker transaction id; a line without one gets a
// stable content hash so restatement supersede-by-id still works.
func lineID(txnID, kind, typ, date string, amount float64, desc string) string {
	if id := strings.TrimSpace(txnID); id != "" {
		return kind + "-" + id
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%.4f|%s", kind, typ, date, amount, desc))
	return kind + "-synth-" + hex.EncodeToString(sum[:8])
}
