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
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const closesKind = "daily_pnl_close_capture"

// captureWindow bounds how long after the official close a frame
// may still be captured as that session's result. The broker's daily P&L keeps
// recomputing at extended-hours marks, so a late capture is a drifted one; a
// daemon that was not running and connected inside this window leaves the
// session uncaptured, and the brief must say so rather than substitute a
// drifted value. The window also ends well before TWS's own trading-day
// rollover and scheduled restarts, so a relogin recomputation cannot masquerade
// as a close print.
const captureWindow = 10 * time.Minute

// ScopeSource is the broker-scope identity behind the daily P&L
// observation authority and the close-capture authority. It is persisted only
// as an opaque fingerprint (SourceKey).
func ScopeSource(scope stateio.BrokerScope) string {
	return scope.Mode + "|" + strings.TrimSpace(scope.KeyAccount())
}

var _ = corestore.StoredAs[closesDocument](closesKind)

type closesDocument struct {
	Version int `json:"version"`
	// Captures holds the newest close capture per opaque broker-scope
	// fingerprint; no account identity is persisted.
	Captures map[string]Capture `json:"captures,omitempty"`
}

// Capture pins one broker scope's account Daily P&L to
// one session's official close.
type Capture struct {
	SessionKey   string    `json:"session_key"`
	DailyPnL     float64   `json:"daily_pnl"`
	BaseCurrency string    `json:"base_currency"`
	SessionClose time.Time `json:"session_close"`
	CapturedAt   time.Time `json:"captured_at"`
}

// Closes retains, per broker scope, the account-level
// reqPnL Daily P&L observed at (or on the first frame after) each official
// US-equity close. The value is the desk's only honest "last completed
// session" figure: everything the broker serves later moves on off-session
// marks. A session with no capture stays absent — serving surfaces report it
// as not captured instead of substituting a running value.
type Closes struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	captures map[string]Capture
}

// Bind loads retained captures before the daemon publishes its socket.
// Invalid persisted semantics block startup instead of becoming an empty,
// falsely clean state.
func (a *Closes) Bind(ctx context.Context, core *corestore.Store) error {
	if a == nil || core == nil {
		return fmt.Errorf("daily P&L close-capture SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, closesKind)
	if err != nil {
		return fmt.Errorf("load Daily P&L close-capture authority: %w", err)
	}
	state := closesDocument{Version: 1}
	if ok {
		if err := json.Unmarshal(doc.JSON, &state); err != nil {
			return fmt.Errorf("decode Daily P&L close-capture authority: %w", err)
		}
		if err := validateCloses(state); err != nil {
			return err
		}
	} else {
		raw, _ := json.Marshal(state)
		doc, err = core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: closesKind, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("initialize Daily P&L close-capture authority: %w", err)
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.core = core
	a.revision = doc.Revision
	a.captures = make(map[string]Capture, len(state.Captures))
	maps.Copy(a.captures, state.Captures)
	return nil
}

// capture persists record as source's newest close capture. Re-capturing the
// same session for the same scope is an idempotent no-op, so the monitor loop
// cannot overwrite the first eligible frame with a later, more drifted one.
func (a *Closes) Keep(ctx context.Context, source string, record Capture) error {
	if a == nil {
		return fmt.Errorf("daily P&L close-capture authority is unavailable")
	}
	sourceKey := SourceKey(source)

	a.mu.Lock()
	defer a.mu.Unlock()
	if existing, ok := a.captures[sourceKey]; ok && existing.SessionKey == record.SessionKey {
		return nil
	}
	next := make(map[string]Capture, len(a.captures)+1)
	maps.Copy(next, a.captures)
	next[sourceKey] = record
	if a.core != nil {
		raw, err := json.Marshal(closesDocument{Version: 1, Captures: next})
		if err != nil {
			return fmt.Errorf("encode Daily P&L close-capture authority: %w", err)
		}
		saved, err := a.core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: closesKind, ExpectedRevision: a.revision, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("persist Daily P&L close-capture authority: %w", err)
		}
		a.revision = saved.Revision
	}
	a.captures = next
	return nil
}

// CaptureFor returns source's retained capture. Callers own the session-date
// match: a capture for any other session must read as not captured.
func (a *Closes) CaptureFor(source string) (Capture, bool) {
	if a == nil {
		return Capture{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	capture, ok := a.captures[SourceKey(source)]
	return capture, ok
}

func (a *Closes) CapturedSession(source string) string {
	capture, ok := a.CaptureFor(source)
	if !ok {
		return ""
	}
	return capture.SessionKey
}

func validateCloses(doc closesDocument) error {
	if doc.Version != 1 {
		return fmt.Errorf("daily P&L close-capture authority has unsupported version %d", doc.Version)
	}
	for key, capture := range doc.Captures {
		if len(key) != sha256.Size*2 {
			return fmt.Errorf("daily P&L close-capture authority has invalid scope key")
		}
		if _, err := hex.DecodeString(key); err != nil {
			return fmt.Errorf("daily P&L close-capture authority has invalid scope key")
		}
		if _, err := time.Parse(time.DateOnly, capture.SessionKey); err != nil {
			return fmt.Errorf("daily P&L close-capture authority has invalid session key")
		}
		if math.IsNaN(capture.DailyPnL) || math.IsInf(capture.DailyPnL, 0) {
			return fmt.Errorf("daily P&L close-capture authority has non-finite value")
		}
		if strings.TrimSpace(capture.BaseCurrency) == "" {
			return fmt.Errorf("daily P&L close-capture authority has no base currency")
		}
		if capture.SessionClose.IsZero() || capture.CapturedAt.IsZero() {
			return fmt.Errorf("daily P&L close-capture authority capture is incomplete")
		}
	}
	return nil
}

// CaptureDue reports whether now sits inside sess's
// close-capture window: a regular or early-close trading date whose official
// close is at most captureWindow behind now. Holidays, weekends,
// unknown-coverage dates, and pre-close instants are never eligible.
func CaptureDue(sess marketcal.Session, now time.Time) bool {
	if sess.State != marketcal.StateRegular && sess.State != marketcal.StateEarlyClose {
		return false
	}
	if sess.Close.IsZero() || now.Before(sess.Close) {
		return false
	}
	return now.Sub(sess.Close) < captureWindow
}

// FrameUsable reports whether snap can stand as the close print.
// A frame older than the connector's own staleness window predates the close
// and may be a mid-session value from a wedged stream; the post-close
// self-heal is deliberately off (the market is closed), so such a frame stays
// unusable and the session reads not captured.
func FrameUsable(snap ibkrlib.AccountDailyPnL, hasFrame bool, sessionClose, now time.Time) bool {
	if !hasFrame || snap.DailyPnL == nil || math.IsNaN(*snap.DailyPnL) || math.IsInf(*snap.DailyPnL, 0) {
		return false
	}
	if status := snap.DailyPnLStatus; status != "" && status != ibkrlib.DailyPnLFrameAvailable {
		return false
	}
	if snap.AsOf.IsZero() || snap.AsOf.After(now) {
		return false
	}
	return !snap.AsOf.Before(sessionClose.Add(-FrameStaleAfter))
}

// FrameStaleAfter is how old the account daily-P&L frame may be before
// handleAccountSummary asks the connector to self-heal the reqPnL stream.
const FrameStaleAfter = 90 * time.Second
