// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
)

// BaseCurrency is the account's base currency as the statements' conversion
// rates show it, empty when they are ambiguous.
func BaseCurrency(statements []flexstmt.Statement) string {
	counts := map[string]int{}
	for _, statement := range statements {
		for _, rate := range statement.FXRates {
			if rate.ToCurrency != "" {
				counts[rate.ToCurrency]++
			}
		}
	}
	best := ""
	for currency, count := range counts {
		if count > counts[best] || count == counts[best] && currency < best {
			best = currency
		}
	}
	if best != "" {
		return best
	}
	// A single currency carrying broker-stated fxRateToBase=1 is usable
	// evidence for an otherwise all-base-currency account. Multiple candidates
	// are ambiguous and deliberately remain unlabeled/unscored.
	candidates := map[string]bool{}
	for _, statement := range statements {
		for _, trade := range statement.Trades {
			if trade.FXRateToBase != nil && *trade.FXRateToBase == 1 && trade.Currency != "" {
				candidates[strings.ToUpper(trade.Currency)] = true
			}
		}
		for _, position := range statement.Positions {
			if position.FXRateToBase != nil && *position.FXRateToBase == 1 && position.Currency != "" {
				candidates[strings.ToUpper(position.Currency)] = true
			}
		}
	}
	if len(candidates) == 1 {
		for currency := range candidates {
			return currency
		}
	}
	return ""
}

// Evidence is one account's accepted statements and the
// fingerprint of the rows they were rebuilt from.
type Evidence struct {
	Statements  []flexstmt.Statement
	Fingerprint string
}

// LoadEvidence rebuilds one account's statements from the store's
// view of them (projectionScope, see ScopeFor).
func LoadEvidence(ctx context.Context, core *corestore.Store, projectionScope string, scope stateio.BrokerScope, scopeFingerprint string) (Evidence, error) {
	var out Evidence
	snapshot, err := core.LoadStatementProjectionSnapshot(ctx, projectionScope, MaxRows*25, MaxRows)
	if err != nil {
		return out, err
	}
	if len(snapshot.Records) == MaxRows*25 {
		return out, fmt.Errorf("edge statement projection exceeds supported size")
	}
	if len(snapshot.EquityDays) == MaxRows {
		return out, fmt.Errorf("edge statement equity projection exceeds supported size")
	}
	statements, err := statementsFromProjection(snapshot, scope)
	if err != nil {
		return out, err
	}
	out.Statements = statements
	out.Fingerprint = evidenceFingerprint(snapshot, scope, scopeFingerprint)
	return out, nil
}

func evidenceFingerprint(snapshot corestore.StatementProjectionSnapshot, scope stateio.BrokerScope, scopeFingerprint string) string {
	h := sha256.New()
	h.Write([]byte("canary.edge.projection.v1"))
	h.Write([]byte{0})
	h.Write([]byte(scopeFingerprint))
	for _, record := range snapshot.Records {
		if !strings.EqualFold(strings.TrimSpace(record.AccountKey), strings.TrimSpace(scope.Account)) {
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte(record.Kind))
		h.Write([]byte{0})
		h.Write([]byte(record.RecordKey))
		h.Write([]byte{0})
		h.Write([]byte(record.GeneratedAt.UTC().Format(time.RFC3339Nano)))
		digest := sha256.Sum256(record.RawJSON)
		h.Write(digest[:])
	}
	for _, row := range snapshot.EquityDays {
		if !strings.EqualFold(strings.TrimSpace(row.AccountKey), strings.TrimSpace(scope.Account)) {
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte("equity"))
		h.Write([]byte{0})
		h.Write([]byte(row.Day))
		h.Write([]byte{0})
		h.Write([]byte(row.EquityBaseText))
		h.Write([]byte{0})
		h.Write([]byte(row.GeneratedAt.UTC().Format(time.RFC3339Nano)))
	}
	return "evidence_" + hex.EncodeToString(h.Sum(nil)[:16])
}

func statementsFromProjection(snapshot corestore.StatementProjectionSnapshot, scope stateio.BrokerScope) ([]flexstmt.Statement, error) {
	account := strings.TrimSpace(scope.Account)
	statement := flexstmt.Statement{AccountID: account}
	positionSnapshots := []flexstmt.Statement{}
	have := false
	for _, record := range snapshot.Records {
		if !strings.EqualFold(strings.TrimSpace(record.AccountKey), account) {
			continue
		}
		have = true
		if record.GeneratedAt.After(statement.WhenGenerated) {
			statement.WhenGenerated = record.GeneratedAt.UTC()
		}
		switch record.Kind {
		case corestore.StatementRecordMetadata:
			var item Metadata
			if err := json.Unmarshal(record.RawJSON, &item); err != nil || item.Version != ProjectionVersion || item.FromDate.IsZero() || item.ToDate.IsZero() || item.FromDate.After(item.ToDate) || item.QueryFingerprint != "" && !ValidQueryFingerprint(item.QueryFingerprint) {
				return nil, fmt.Errorf("decode Edge statement metadata projection")
			}
			if statement.FromDate.IsZero() || item.FromDate.Before(statement.FromDate) {
				statement.FromDate = item.FromDate.UTC()
			}
			if item.ToDate.After(statement.ToDate) {
				statement.ToDate = item.ToDate.UTC()
			}
			if item.ManifestVersion != "" {
				statement.ManifestVersion = item.ManifestVersion
			}
			for _, coverage := range item.Coverage {
				if coverage.Key != "open_positions" {
					statement.Coverage = append(statement.Coverage, coverage)
				}
			}
			if sectionPresent(item.Coverage, "open_positions") {
				positions := append([]flexstmt.OpenPosition{}, item.PositionSnapshot...)
				for i := range positions {
					positions[i].AccountID = account
				}
				positionCoverage := make([]flexstmt.SectionCoverage, 0, 1)
				for _, coverage := range item.Coverage {
					if coverage.Key == "open_positions" {
						positionCoverage = append(positionCoverage, coverage)
					}
				}
				positionSnapshots = append(positionSnapshots, flexstmt.Statement{
					AccountID: account, FromDate: item.FromDate.UTC(), ToDate: item.ToDate.UTC(),
					WhenGenerated: record.GeneratedAt.UTC(), ManifestVersion: item.ManifestVersion,
					Coverage: positionCoverage, Positions: positions,
				})
			}
		case corestore.StatementRecordTrade:
			var item flexstmt.Trade
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge trade projection: %w", err)
			}
			item.AccountID = account
			statement.Trades = append(statement.Trades, &item)
		case corestore.StatementRecordInstrument:
			var item flexstmt.Instrument
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge instrument projection: %w", err)
			}
			statement.Instruments = append(statement.Instruments, item)
		case corestore.StatementRecordPosition:
			var item flexstmt.OpenPosition
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge position projection: %w", err)
			}
			// Exact per-statement position snapshots live in metadata. Individual
			// rows remain projected and versioned for audit, but cannot represent
			// the broker-significant empty-snapshot case on their own.
		case corestore.StatementRecordOptionEvent:
			var item flexstmt.OptionEvent
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge option-event projection: %w", err)
			}
			item.AccountID = account
			statement.OptionEvents = append(statement.OptionEvents, item)
		case corestore.StatementRecordCorporateAction:
			var item flexstmt.CorporateAction
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge corporate-action projection: %w", err)
			}
			item.AccountID = account
			statement.CorporateActions = append(statement.CorporateActions, item)
		case corestore.StatementRecordTransfer:
			var item flexstmt.Transfer
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge transfer projection: %w", err)
			}
			item.AccountID = account
			statement.Transfers = append(statement.Transfers, item)
		case corestore.StatementRecordCash:
			var item flexstmt.CashLine
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge cash projection: %w", err)
			}
			statement.Cash = append(statement.Cash, item)
		case corestore.StatementRecordFXRate:
			var item flexstmt.FXRate
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge FX projection: %w", err)
			}
			statement.FXRates = append(statement.FXRates, &item)
		default:
			return nil, fmt.Errorf("unsupported Edge statement projection kind %q", record.Kind)
		}
	}
	for _, row := range snapshot.EquityDays {
		if !strings.EqualFold(strings.TrimSpace(row.AccountKey), account) {
			continue
		}
		have = true
		day, err := time.Parse(time.DateOnly, row.Day)
		if err != nil {
			return nil, fmt.Errorf("decode Edge equity projection date: %w", err)
		}
		total, err := strconv.ParseFloat(row.EquityBaseText, 64)
		if err != nil {
			return nil, fmt.Errorf("decode Edge equity projection amount: %w", err)
		}
		statement.Equity = append(statement.Equity, flexstmt.EquityRow{ReportDate: day.UTC(), TotalBase: total})
		if row.GeneratedAt.After(statement.WhenGenerated) {
			statement.WhenGenerated = row.GeneratedAt.UTC()
		}
	}
	if !have {
		return nil, nil
	}
	return append([]flexstmt.Statement{statement}, positionSnapshots...), nil
}

// ForAccount keeps statement truth on one concrete broker
// account. A retained Flex response may contain several sibling statements;
// those siblings remain broker evidence on disk, but they cannot participate
// in this account's reconciliation or capital projection.
func ForAccount(statements []flexstmt.Statement, scope stateio.BrokerScope) ([]flexstmt.Statement, int) {
	if !scope.Concrete() {
		return nil, len(statements)
	}
	selected := make([]flexstmt.Statement, 0, len(statements))
	skipped := 0
	for _, statement := range statements {
		if strings.EqualFold(strings.TrimSpace(statement.AccountID), strings.TrimSpace(scope.Account)) {
			selected = append(selected, statement)
			continue
		}
		skipped++
	}
	return selected, skipped
}
