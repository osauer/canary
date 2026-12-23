// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

func brokerScopeConcrete(scope stateio.BrokerScope) bool {
	return scope.Concrete()
}

func sameBrokerScope(a, b stateio.BrokerScope) bool {
	return a.Same(b)
}

func cloneFloat64Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	return new(*v)
}

// CloneReconValuation copies v with its own currency and position rows.
func CloneReconValuation(v rpc.ReconRuntimeValuation) rpc.ReconRuntimeValuation {
	v.Currencies = maps.Clone(v.Currencies)
	v.Positions = slices.Clone(v.Positions)
	return v
}

// ValueOrZero reads an optional policy number; an unwritten key reads 0.
func ValueOrZero(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

// UTCDateBefore reports whether a falls on an earlier UTC date than b.
func UTCDateBefore(a, b time.Time) bool {
	a = a.UTC()
	b = b.UTC()
	ad := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	bd := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return ad.Before(bd)
}

// UTCDateAfter reports whether a falls on a later UTC date than b.
func UTCDateAfter(a, b time.Time) bool {
	return UTCDateBefore(b, a)
}

// SleeveName is a sleeve as the refusals and rows name it.
func SleeveName(sleeve string) string {
	switch sleeve {
	case mandate.SleeveOwner:
		return "your sleeve"
	case mandate.SleeveCore:
		return "the core's sleeve"
	case mandate.SleeveOverlay:
		return "the overlay's sleeve"
	}
	return "the " + sleeve + " sleeve"
}

// FormatNumber renders a number with thousands separators and no
// trailing zeros.
func FormatNumber(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	digits, frac, _ := strings.Cut(strconv.FormatFloat(math.Abs(v), 'f', 2, 64), ".")
	frac = strings.TrimRight(frac, "0")
	var b strings.Builder
	if v < 0 && (digits != "0" || frac != "") {
		b.WriteByte('-')
	}
	for i, r := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	if frac != "" {
		b.WriteString("." + frac)
	}
	return b.String()
}

// FormatMoney renders v in whole units with its currency; a value that is not
// finite reads "unmeasurable".
func FormatMoney(v float64, ccy string) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "unmeasurable"
	}
	num := FormatNumber(math.Round(v))
	if ccy == "" {
		return num
	}
	return num + " " + ccy
}

// ReconFlow is one statement-side capital flow candidate after merge.
type ReconFlow struct {
	ID         string
	Type       string
	Desc       string
	ValueDate  time.Time
	AmountBase float64
}

// NudgeConfirmedFlowSnapshot carries confirmed flow coverage from statement incorporation
// to the governance nudge store.
type NudgeConfirmedFlowSnapshot struct {
	PolicyVersion     int // provenance only
	ProcessReminders  bool
	PolicyIdentity    string
	ReportStatus      string
	ReportIdentity    string
	StatementAsOf     time.Time
	StatementsHealthy bool
	ConfirmedRows     []string
}

// NewStore constructs a risk capital store with optional clock and warning logger.
func NewStore(now func() time.Time, warnf func(format string, args ...any)) *Store {
	return &Store{now: now, warnf: warnf}
}

// HasCore reports whether daemon.db is attached.
func (st *Store) HasCore() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.core != nil
}

// SetNow replaces the store's clock.
func (st *Store) SetNow(now func() time.Time) {
	st.mu.Lock()
	st.now = now
	st.mu.Unlock()
}

// SetObserveConfirmedFlows installs the callback that receives flows a broker
// statement confirmed.
func (st *Store) SetObserveConfirmedFlows(fn func(NudgeConfirmedFlowSnapshot)) {
	st.mu.Lock()
	st.observeConfirmedFlows = fn
	st.mu.Unlock()
}

// RetainReconValuation retains each evaluated report's full evidence before it
// can extend a clock.
func (st *Store) RetainReconValuation(rep *rpc.ReconResult, scope stateio.BrokerScope) error {
	if rep == nil || rep.ReportID == "" || rep.Equity == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadLocked()
	if st.core != nil {
		if err := st.selectScopeLocked(scope); err != nil {
			return err
		}
	}
	if st.state.LastValuationReportID == rep.ReportID {
		return nil
	}
	st.appendPolicyJournalLocked(map[string]any{"version": 1, "kind": "recon_valuation_evaluated", "at": st.now().UTC(), "report_id": rep.ReportID, "equity": rep.Equity})
	st.state.LastValuationReportID = rep.ReportID
	return st.persistLocked(true)
}
