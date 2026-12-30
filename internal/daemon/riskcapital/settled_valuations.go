// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The capital state is saved each minute the account value moves, and nearly
// all of it is the daily valuations, which no longer change once their day is
// over. The days its statements have left behind are therefore stored in a
// document of their own. The backtest replay reads those, and so does the
// comparison with a statement whose newest equity is that old. What an order
// is judged on stays in the capital document. A day stands in one of the two,
// and both are written in one commit when a day moves, so a crash cannot lose
// one or set them apart.
//
// A build that knows only the capital document reads every fact of it as
// before and misses the settled days: its replay compares fewer, and a
// statement that names one does not extend the reconciliation clock. It leaves
// this document alone, and the next build that knows it finds them again.

const (
	settledValuationsKind = "risk_capital_valuations"
	settledValuationsVer  = 1
	// openValuationDays is how long before the day the statements reach a
	// valuation stays in the capital document: a statement's newest equity can
	// be a long weekend older than the period it covers.
	openValuationDays = 7
)

var _ = corestore.StoredAs[settledValuationsDocument](settledValuationsKind)

type settledValuationsDocument struct {
	Version        int                                  `json:"version"`
	DailyValuation map[string]rpc.ReconRuntimeValuation `json:"daily_valuation"`
}

// settledValuations is the document as it is stored: its bytes and revision,
// both zero without one.
type settledValuations struct {
	raw      []byte
	revision int64
}

// splitSettledValuations takes the settled days out of doc. raw is the
// document they belong in, nil when there is none and none is due.
func (stored settledValuations) splitSettledValuations(doc SQLiteDocument) (current SQLiteDocument, raw []byte, err error) {
	settled := map[string]rpc.ReconRuntimeValuation{}
	if reached := doc.State.StatementCoverageTo; !reached.IsZero() {
		first := reached.UTC().AddDate(0, 0, -openValuationDays).Format(time.DateOnly)
		open := map[string]rpc.ReconRuntimeValuation{}
		for day, sample := range doc.State.DailyValuation {
			if day < first {
				settled[day] = sample
			} else {
				open[day] = sample
			}
		}
		doc.State.DailyValuation = open
	}
	if len(settled) == 0 && stored.revision == 0 {
		return doc, nil, nil
	}
	raw, err = json.Marshal(settledValuationsDocument{Version: settledValuationsVer, DailyValuation: settled})
	return doc, raw, err
}

// joinSettledValuations reads the settled days of a scope back into doc. A day
// the capital document has too is the later one there, and a day whose equity
// has been dropped as too old stays out.
func joinSettledValuations(ctx context.Context, core *corestore.Store, scopeKey string, doc *SQLiteDocument) (settledValuations, error) {
	stored, ok, err := core.GetStateDocument(ctx, scopeKey, settledValuationsKind)
	if err != nil {
		return settledValuations{}, fmt.Errorf("load settled valuations: %w", err)
	}
	if !ok {
		return settledValuations{}, nil
	}
	var settled settledValuationsDocument
	if err := json.Unmarshal(stored.JSON, &settled); err != nil {
		return settledValuations{}, fmt.Errorf("decode settled valuations: %w", err)
	}
	if settled.Version != settledValuationsVer {
		return settledValuations{}, fmt.Errorf("decode settled valuations: unsupported version %d", settled.Version)
	}
	joined := map[string]rpc.ReconRuntimeValuation{}
	for day, sample := range settled.DailyValuation {
		if _, kept := doc.State.DailyEquity[day]; kept {
			joined[day] = sample
		}
	}
	maps.Copy(joined, doc.State.DailyValuation)
	doc.State.DailyValuation = joined
	return settledValuations{raw: stored.JSON, revision: stored.Revision}, nil
}
