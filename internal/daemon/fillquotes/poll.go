// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Poll is the last reqExecutions outcome; OtherClientsSeen is sticky
// for the same account, broker mode and API client once another client
// appears, and OtherClientsSeenAt is the poll that first saw one.
type Poll[A comparable] struct {
	Scope              stateio.BrokerScope
	ClientID           int
	At                 time.Time
	Complete           bool
	Executions         int
	Err                string
	OtherClientsSeen   bool
	OtherClientsSeenAt time.Time
	// Recovery needs a proven interval and account-wide visibility, not
	// merely execDetailsEnd. These belong to this answer and broker session.
	CoverageFrom time.Time
	AllClients   bool
	// Authority is the broker session the answer came from, as its reader
	// identifies it; the zero value is none.
	Authority A
	// execIDs are the account's executions this answer listed, sorted; the
	// next answer must list them again to extend the coverage chain.
	execIDs []string
}

// coverageFrom is a conservative lower boundary proven by this
// answer alone. IBKR's default request covers only its current day, whose
// timezone the daemon does not know. A returned broker timestamp proves at
// least that much history was included; retained fills and receipt
// fallbacks prove none. ok is false for an ambiguous inventory (an undated,
// unattributed or future row), which proves no span at all; an empty answer
// is ok with no time: evidence of no fills, not of an earlier start.
// coverage extends it over the daemon's own unbroken polls.
func coverageFrom(events []ibkrlib.OrderLifecycleEvent, account string, requestedAt time.Time) (time.Time, bool) {
	var first time.Time
	for _, ev := range events {
		if !strings.EqualFold(strings.TrimSpace(ev.Account), strings.TrimSpace(account)) {
			if strings.TrimSpace(ev.Account) == "" {
				return time.Time{}, false
			}
			continue
		}
		at, ok := orderbook.ParseExecTime(ev.ExecTime)
		if !ok || at.After(requestedAt) {
			return time.Time{}, false
		}
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	return first, true
}

// chainGap is the longest pause between two answers that still
// chains them: one missed poll tick plus a poll's own budget. A longer one
// (a sleeping machine, a stalled loop) may span IBKR's day boundary
// unobserved, so the chain starts again.
const chainGap = 2*PollEvery + PollBudget

// coverage is where a complete, account-wide answer's coverage
// starts. Every such answer lists the broker's whole current day, so an
// execution after an earlier answer of the same chain is in this one or, past
// a day boundary, in none; the chain is broken (and starts at this request)
// unless the previous answer was complete and account-wide on the same
// broker authority, scope and client, at most chainGap before, and
// every execution it listed is listed again, so no day boundary passed
// between them. A boundary after an empty answer cannot be seen: an
// execution in the last poll interval before it would be missed, and then
// the books' quantities fail to rebuild and the flow stays held. A daemon
// restart (a blank poll) and a reconnect (a new authority) start a chain at
// the first answer. The earliest execution the answer itself dates still
// proves as far back as it reaches (coverageFrom).
func coverage[A comparable](prev, outcome Poll[A], first time.Time) time.Time {
	start := outcome.At
	var none A
	chained := prev.Authority != none && prev.Authority == outcome.Authority && prev.Scope.Same(outcome.Scope) && prev.ClientID == outcome.ClientID &&
		prev.Complete && prev.Err == "" && prev.AllClients && !prev.CoverageFrom.IsZero() &&
		!outcome.At.Before(prev.At) && outcome.At.Sub(prev.At) <= chainGap
	if chained {
		for _, id := range prev.execIDs {
			if !slices.Contains(outcome.execIDs, id) {
				chained = false
				break
			}
		}
	}
	if chained && prev.CoverageFrom.Before(start) {
		start = prev.CoverageFrom
	}
	if !first.IsZero() && first.Before(start) {
		start = first
	}
	return start
}

// WithCoverage sets a complete answer's coverage, chained to the
// previous answer: none for an ambiguous or not account-wide one.
func WithCoverage[A comparable](prev, outcome Poll[A], events []ibkrlib.OrderLifecycleEvent, account string) Poll[A] {
	first, ok := coverageFrom(events, account, outcome.At)
	if !ok || !outcome.AllClients {
		return outcome
	}
	outcome.execIDs = executionIDs(events, account)
	outcome.CoverageFrom = coverage(prev, outcome, first)
	return outcome
}

// executionIDs lists the account's execution ids in an answer, sorted.
func executionIDs(events []ibkrlib.OrderLifecycleEvent, account string) []string {
	var out []string
	for _, ev := range events {
		if id := strings.TrimSpace(ev.ExecID); id != "" && strings.EqualFold(strings.TrimSpace(ev.Account), strings.TrimSpace(account)) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Visibility is the verdict the costs report and `canary status`
// share: proven by an execution from another client id, never assumed.
func Visibility[A comparable](clientID int, poll Poll[A]) rpc.ExecutionVisibilityHealth {
	v := rpc.ExecutionVisibilityHealth{Visibility: rpc.ExecutionVisibilityUnproven, ClientID: clientID, Setting: rpc.ExecutionVisibilitySetting}
	if poll.OtherClientsSeen {
		v.Visibility = rpc.ExecutionVisibilityAllClients
		if !poll.OtherClientsSeenAt.IsZero() {
			v.ProvenAt = poll.OtherClientsSeenAt.UTC()
		}
		return v
	}
	v.Action = fmt.Sprintf("No fills from TWS or other API clients have been observed for this account and API client. To include them, check that %s is Canary's client id (%d); the owner decides that setting.", rpc.ExecutionVisibilitySetting, clientID)
	return v
}
