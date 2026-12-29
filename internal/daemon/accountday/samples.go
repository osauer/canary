// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package accountday

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

const samplesKind = "account_intraday"

// IBKR refreshes account values about every three minutes; a finer
// bucket would repeat values, not add evidence.
const bucket = 5 * time.Minute

const keptSessions = 2

const keptScopes = 4

// The intraday account value: one net-liquidation sample per five-minute
// bucket of each US-equity session, the current and the previous session
// retained per broker scope, so a reader can draw the session's path.
//
// The series is display evidence only. It feeds no decision, risk-capital
// figure, Rulebook input or order path. The daemon owns it; adapters read.
//
//   - A sample comes only from a fresh account read (provenance request,
//     never the cached fallback) with a finite positive value, a proven base
//     currency and a concrete, unchanged broker scope.
//   - Nothing is interpolated or carried forward. An empty bucket stays
//     empty, and a sample in another currency than the session's is dropped.
//   - Scopes are opaque broker-scope fingerprints; the state document holds
//     no account identity.
//   - account.intraday returns the current scope's sessions, newest first.
//     opening_value is present only when the first point falls in the first
//     bucket. An empty sessions list means nothing recorded yet, not a flat
//     line.
//   - Readers break the line where two points are more than two buckets
//     apart and label a session that is not today's by its date.

var _ = corestore.StoredAs[samplesDocument](samplesKind)

type samplesDocument struct {
	Version int `json:"version"`
	// Scopes is keyed by the opaque broker-scope fingerprint the Daily P&L
	// authorities use; no account identity is persisted.
	Scopes map[string]scopeSamples `json:"scopes,omitempty"`
}

type scopeSamples struct {
	UpdatedAt time.Time `json:"updated_at"`
	// Sessions are newest first.
	Sessions []Session `json:"sessions"`
}

// Session is one session's samples, oldest first.
type Session struct {
	Date         string                     `json:"date"`
	Open         time.Time                  `json:"open"`
	Close        time.Time                  `json:"close"`
	BaseCurrency string                     `json:"base_currency"`
	Points       []rpc.AccountIntradayPoint `json:"points"`
}

// Samples keeps the sessions of each broker scope, in memory and in the store.
type Samples struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	scopes   map[string]scopeSamples
}

// Bind loads what the store retains and keeps to it from then on. An invalid
// document is an error, never an empty series.
func (a *Samples) Bind(ctx context.Context, core *corestore.Store) error {
	if a == nil || core == nil {
		return fmt.Errorf("account intraday SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, samplesKind)
	if err != nil {
		return fmt.Errorf("load account intraday authority: %w", err)
	}
	state := samplesDocument{Version: 1}
	if ok {
		if err := json.Unmarshal(doc.JSON, &state); err != nil {
			return fmt.Errorf("decode account intraday authority: %w", err)
		}
		if err := validateSamples(state); err != nil {
			return err
		}
	} else {
		raw, _ := json.Marshal(state)
		doc, err = core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: samplesKind, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("initialize account intraday authority: %w", err)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.core = core
	a.revision = doc.Revision
	a.scopes = make(map[string]scopeSamples, len(state.Scopes))
	maps.Copy(a.scopes, state.Scopes)
	return nil
}

// Bound reports whether there is a store to record to.
func (a *Samples) Bound() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.core != nil
}

// HasBucket reports whether sourceKey already holds a point in sess's bucket.
func (a *Samples) HasBucket(sourceKey string, sess marketcal.Session, bucket int) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, retained := range a.scopes[sourceKey].Sessions {
		if retained.Date == sess.Date && len(retained.Points) > 0 {
			return BucketIndex(retained.Open, retained.Points[len(retained.Points)-1].At) >= bucket
		}
	}
	return false
}

// record appends point to sess for sourceKey and persists the document. A
// point in a bucket already held, out of order, or in another currency than
// the session's is refused, leaving a gap. Memory changes only after the
// write, so a restart never loses a point a reader has seen.
func (a *Samples) Record(ctx context.Context, sourceKey string, sess marketcal.Session, currency string, point rpc.AccountIntradayPoint, now time.Time) (bool, error) {
	if a == nil {
		return false, fmt.Errorf("account intraday authority is unavailable")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.core == nil {
		return false, fmt.Errorf("account intraday authority is not bound")
	}
	scope := a.scopes[sourceKey]
	sessions := slices.Clone(scope.Sessions)
	// Only the newest session grows; an older one is history.
	if len(sessions) == 0 || sessions[0].Date < sess.Date {
		sessions = slices.Insert(sessions, 0, Session{Date: sess.Date, Open: sess.Open.UTC(), Close: sess.Close.UTC(), BaseCurrency: currency})
	} else if sessions[0].Date != sess.Date {
		return false, nil
	}
	target := sessions[0]
	if target.BaseCurrency != currency {
		return false, nil
	}
	if n := len(target.Points); n > 0 {
		last := target.Points[n-1].At
		if !point.At.After(last) || BucketIndex(target.Open, point.At) <= BucketIndex(target.Open, last) {
			return false, nil
		}
	}
	target.Points = append(slices.Clone(target.Points), rpc.AccountIntradayPoint{At: point.At.UTC(), Value: point.Value})
	sessions[0] = target
	if len(sessions) > keptSessions {
		sessions = sessions[:keptSessions]
	}
	next := make(map[string]scopeSamples, len(a.scopes)+1)
	maps.Copy(next, a.scopes)
	next[sourceKey] = scopeSamples{UpdatedAt: now.UTC(), Sessions: sessions}
	for len(next) > keptScopes {
		oldest := ""
		for key, s := range next {
			if key != sourceKey && (oldest == "" || s.UpdatedAt.Before(next[oldest].UpdatedAt)) {
				oldest = key
			}
		}
		delete(next, oldest)
	}
	raw, err := json.Marshal(samplesDocument{Version: 1, Scopes: next})
	if err != nil {
		return false, fmt.Errorf("encode account intraday authority: %w", err)
	}
	saved, err := a.core.SaveStateDocument(ctx, now, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: samplesKind, ExpectedRevision: a.revision, JSON: raw,
	})
	if err != nil {
		return false, fmt.Errorf("persist account intraday authority: %w", err)
	}
	a.revision = saved.Revision
	a.scopes = next
	return true, nil
}

// SessionsFor returns copies of a source's sessions, newest first.
func (a *Samples) SessionsFor(sourceKey string) []Session {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := slices.Clone(a.scopes[sourceKey].Sessions)
	for i := range out {
		out[i].Points = slices.Clone(out[i].Points)
	}
	return out
}

func validateSamples(doc samplesDocument) error {
	if doc.Version != 1 {
		return fmt.Errorf("account intraday authority has unsupported version %d", doc.Version)
	}
	for key, scope := range doc.Scopes {
		if raw, err := hex.DecodeString(key); err != nil || len(raw) != sha256.Size {
			return fmt.Errorf("account intraday authority has invalid scope key")
		}
		for _, sess := range scope.Sessions {
			if _, err := time.Parse(time.DateOnly, sess.Date); err != nil {
				return fmt.Errorf("account intraday authority has invalid session date")
			}
			if sess.Open.IsZero() || !sess.Close.After(sess.Open) || strings.TrimSpace(sess.BaseCurrency) == "" {
				return fmt.Errorf("account intraday authority session is incomplete")
			}
			for _, p := range sess.Points {
				if p.At.IsZero() || !UsableValue(p.Value) {
					return fmt.Errorf("account intraday authority has an invalid point")
				}
			}
		}
	}
	return nil
}

// UsableValue reports whether v can be an account's value.
func UsableValue(v float64) bool {
	return v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v)
}

// BucketIndex counts the buckets from a session's open to at.
func BucketIndex(open, at time.Time) int {
	return int(at.Sub(open) / bucket)
}

// Trading reports whether at lies inside one of sess's trading
// windows. Only regular and early-close sessions are recorded.
func Trading(sess marketcal.Session, at time.Time) bool {
	if sess.State != marketcal.StateRegular && sess.State != marketcal.StateEarlyClose {
		return false
	}
	windows := sess.Windows
	if len(windows) == 0 {
		windows = []marketcal.Window{{Open: sess.Open, Close: sess.Close}}
	}
	for _, w := range windows {
		if !w.Open.IsZero() && !at.Before(w.Open) && at.Before(w.Close) {
			return true
		}
	}
	return false
}

// Rows shows sessions as account.intraday answers them.
func Rows(sessions []Session) []rpc.AccountIntradaySession {
	out := make([]rpc.AccountIntradaySession, 0, len(sessions))
	for _, sess := range sessions {
		row := rpc.AccountIntradaySession{Date: sess.Date, Open: sess.Open, Close: sess.Close, BaseCurrency: sess.BaseCurrency,
			IntervalSeconds: int(bucket / time.Second), Points: slices.Clone(sess.Points)}
		if row.Points == nil {
			row.Points = []rpc.AccountIntradayPoint{}
		}
		if len(sess.Points) > 0 && BucketIndex(sess.Open, sess.Points[0].At) == 0 {
			row.OpeningValue = new(sess.Points[0].Value)
		}
		out = append(out, row)
	}
	return out
}
