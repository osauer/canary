// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package strategymonth

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// RowInput is what a strategy's rows read: its verdict of this refresh, its
// contract, its register state and the mandate's state. The engine gathers it;
// tests build it directly.
type RowInput struct {
	// Active is true while the constitution carries [mandate.core].
	Active   bool
	Result   *rpc.CoreTargetResult
	Contract *Line
	State    register.State
	ScalePct float64
	Scope    stateio.BrokerScope
	// ReductionStands says a mandate_reduction row of the core's contract
	// stands this generation: no core buy beside it. An open breach episode
	// does not hold buys: a sleeve inside its allocation adds while the
	// reduction runs, as the gate admits.
	ReductionStands bool
	// Entry is the register entry the row is for; its zero value (and the
	// core's own entry) is the core.
	Entry register.Resolved
}

// IsCore reports whether the input is the core's.
func (in RowInput) IsCore() bool {
	return in.Entry.Entry.Form == "" || in.Entry.Entry.Form == risk.StrategyFormCore
}

// Bucket is the proposal bucket of the input's rows.
func (in RowInput) Bucket() string {
	if in.IsCore() {
		return rpc.TradeProposalBucketCoreRebalance
	}
	return rpc.TradeProposalBucketStrategyRebalance
}

// Name is how the input's rows name their strategy.
func (in RowInput) Name() string {
	if in.IsCore() {
		return "the core"
	}
	return Name(in.Entry.Entry)
}

// Plan is the row builder's decision for one generation: the action
// and why, the window, the session the row is for, and why no row is
// served when none is.
type Plan struct {
	Kind     string
	Quantity int
	Why      string
	Window   []string
	Session  string
	// Hold says the decision holds and only the sale to zero the frozen
	// month wants is served, for review (review S6).
	Hold    bool
	Reasons []string
}

// PlanFor applies the register, the window and the rule's action to a
// generation: a row only while the core is live, the month is decided, the
// rule wants a buy, a sell or a sale to zero, and the window stands (a sale
// to zero continues past it until sold).
func PlanFor(in RowInput, now time.Time) Plan {
	res := in.Result
	var plan Plan
	if !in.Active || res == nil || !res.Active {
		plan.Reasons = append(plan.Reasons, "the core sleeve is inactive")
		return plan
	}
	if !in.IsCore() {
		return planGate(in, now)
	}
	if in.State != register.StateLive {
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("the core runs in %s and serves no row; its decision reaches the shadow record only", nonEmptyString(string(in.State), "no stage")))
		return plan
	}
	if in.Contract == nil {
		plan.Reasons = append(plan.Reasons, "the core's contract is not resolved")
		return plan
	}
	return planDecided(in, now)
}

// planGate is PlanFor's register and contract test for another
// entry, in the entry's own words: a row only while it is live, never in
// another stage (a hold names its reasons, suspended serves none).
func planGate(in RowInput, now time.Time) Plan {
	var plan Plan
	name := in.Name()
	switch in.State {
	case register.StateLive:
	case register.StateHold:
		plan.Reasons = append(plan.Reasons, name+" holds and serves no row: "+strings.Join(in.Entry.Reasons, "; "))
		return plan
	default:
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("%s is %s and serves no row", name, nonEmptyString(string(in.State), "unwritten")))
		return plan
	}
	if in.Contract == nil {
		plan.Reasons = append(plan.Reasons, name+"'s contract is not resolved")
		return plan
	}
	return planDecided(in, now)
}

// planDecided is PlanFor past the register: the month's action, the
// window and the session.
func planDecided(in RowInput, now time.Time) Plan {
	res := in.Result
	var plan Plan
	d, a := res.Decision, res.Action
	if d == nil || d.Decision == "" || a == nil {
		plan.Reasons = append(plan.Reasons, "no month is decided")
		plan.Reasons = append(plan.Reasons, res.Reasons...)
		return plan
	}
	held := 0
	if res.Holding != nil {
		held = res.Holding.Shares
	}
	plan.Window = Window(d.Decision, in.Contract.Market, now)
	switch {
	case res.Status == rpc.CoreStatusReady && (a.Kind == core.ActionBuy || a.Kind == core.ActionSell || a.Kind == core.ActionSellAll) && a.Quantity > 0:
		plan.Kind, plan.Quantity, plan.Why = a.Kind, a.Quantity, a.Why
	case res.Status == rpc.CoreStatusHold && d.Status == core.StatusOK && !d.TrendOn && !d.Drift && held > 0:
		// Review S6: a data hold stops buys, and the sale to zero the frozen
		// month wants goes to the owner for review, with the hold named.
		plan.Kind, plan.Quantity, plan.Hold = core.ActionSellAll, held, true
		plan.Why = "the trend is off and " + in.Name() + " holds: the sale to zero goes to you for review (" + strings.Join(res.Reasons, "; ") + ")"
	default:
		plan.Kind, plan.Why = a.Kind, a.Why
		plan.Reasons = append(plan.Reasons, a.Why)
		if res.Status == rpc.CoreStatusHold {
			plan.Reasons = append(plan.Reasons, res.Reasons...)
		}
		return plan
	}
	session, open := windowSession(plan.Window, in.Contract.Market, now)
	switch {
	case open:
		plan.Session = session
	case plan.Kind == core.ActionSellAll:
		plan.Session = openSession(in.Contract.Market, now)
		if plan.Session == "" {
			plan.Reasons = append(plan.Reasons, "no session the US also trades is within the calendar's coverage")
		}
	case len(plan.Window) == 0:
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("no window session after %s is within the calendars' coverage", d.Decision))
	default:
		plan.Reasons = append(plan.Reasons, fmt.Sprintf("the %d-session window after %s ended with %s; what is left waits for the next decision", core.WindowSessions, d.Decision, plan.Window[len(plan.Window)-1]))
	}
	return plan
}
