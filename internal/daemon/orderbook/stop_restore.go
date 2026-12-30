// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A StopRestore is one of Canary's own stops that is cancelled or shrunk to
// make room for a sale. It is stored before the stop is changed, so that a
// sale that fails, in this run of the daemon or before the next one, still
// finds what to put back. The functions here read the order journal alone and
// decide nothing about sending.
type StopRestore struct {
	ID       string    `json:"id"`
	At       time.Time `json:"at"`
	Broker   string    `json:"broker,omitempty"`
	Account  string    `json:"account"`
	Mode     string    `json:"mode"`
	ClientID int       `json:"client_id"`

	Sale StopRestoreSale `json:"sale"`
	Stop StopTerms       `json:"stop"`
	// Held is the long position before the sale.
	Held float64 `json:"held"`
	// Left is what the change leaves of the stop: zero for a cancel.
	Left int `json:"left"`

	State string `json:"state"`
	// Report is what the reader was last told about the gap, empty while
	// nothing is missing.
	Report string `json:"report,omitempty"`

	// The one attempt, stored before its order can leave: the order it asked
	// for (the stop itself when it grows back) and its preview token.
	AttemptedAt time.Time `json:"attempted_at,omitzero"`
	OrderRef    string    `json:"order_ref,omitempty"`
	TokenID     string    `json:"token_id,omitempty"`
	Quantity    int       `json:"quantity,omitempty"`

	EndedAt time.Time `json:"ended_at,omitzero"`
}

// StopRestoreSale is the sale the stop made room for.
type StopRestoreSale struct {
	OrderRef string `json:"order_ref"`
	TokenID  string `json:"token_id"`
	Quantity int    `json:"quantity"`
}

// StopTerms are a stop's terms as it stood before the change. A trail's
// InitialStopPrice is the level the broker had taken it to.
type StopTerms struct {
	OrderRef       string              `json:"order_ref"`
	OrderID        int                 `json:"order_id"`
	PermID         int                 `json:"perm_id,omitempty"`
	Contract       rpc.ContractParams  `json:"contract"`
	OrderType      string              `json:"order_type"`
	Trail          *rpc.OrderTrailSpec `json:"trail,omitempty"`
	FixedStopPrice float64             `json:"fixed_stop_price,omitempty"`
	TriggerMethod  int                 `json:"trigger_method,omitempty"`
	TIF            string              `json:"tif"`
	OutsideRTH     bool                `json:"outside_rth,omitempty"`
	Quantity       int                 `json:"quantity"`
}

// The states of a StopRestore. Only waiting and attempted are open.
const (
	StopRestoreWaiting   = "waiting"
	StopRestoreAttempted = "attempted"
	StopRestoreDone      = "restored"
	StopRestoreNotNeeded = "not_needed"
	StopRestoreFailed    = "failed"
)

// Open reports whether the restore still waits for something.
func (r StopRestore) Open() bool {
	return r.State == StopRestoreWaiting || r.State == StopRestoreAttempted
}

// Scope is the account and mode the stop belongs to.
func (r StopRestore) Scope() stateio.BrokerScope {
	return stateio.RecordScope(r.Broker, r.Account, r.Mode)
}

// Level is the stop's price as it stood, the higher of the stored one and the
// one the broker last reported for the order.
func (r StopRestore) Level(stop rpc.OrderView) float64 {
	if r.Stop.Trail == nil {
		return r.Stop.FixedStopPrice
	}
	level := r.Stop.Trail.InitialStopPrice
	if stop.Trail != nil {
		level = max(level, stop.Trail.InitialStopPrice)
	}
	return level
}

// Missing is how many shares the change leaves without the stop, given what
// the sale has sold.
func (r StopRestore) Missing(sold float64) float64 {
	return max(0, min(float64(r.Stop.Quantity-r.Left), r.Held-sold-float64(r.Left)))
}

// StopStanding is what the journal says became of the stop's change.
type StopStanding int

const (
	// StopChanging: the change may have left and the broker has not said
	// what it did.
	StopChanging StopStanding = iota
	// StopUnchanged: the change provably never left, or was refused.
	StopUnchanged
	// stopChanged: the broker cancelled or shrank the stop as asked.
	stopChanged
	// StopSold: the stop itself filled.
	StopSold
	// StopGone: the stop ended some other way than was asked.
	StopGone
)

// Standing reads the stop's change from the journal, with the stop's row.
func (r StopRestore) Standing(journal OrderJournalRead) (StopStanding, rpc.OrderView) {
	i := slices.IndexFunc(journal.Views, func(v rpc.OrderView) bool {
		return v.OrderRef == r.Stop.OrderRef && v.ReservedOrderID == r.Stop.OrderID && ViewInScope(v, r.Scope())
	})
	if i < 0 {
		return StopChanging, rpc.OrderView{}
	}
	stop := journal.Views[i]
	if !stop.Open {
		switch {
		case stop.LifecycleStatus == rpc.OrderLifecycleFilled || stop.Quantity > 0 && stop.Filled >= stop.Quantity-1e-9:
			return StopSold, stop
		case r.Left == 0 && stop.LifecycleStatus == rpc.OrderLifecycleCancelled:
			return stopChanged, stop
		}
		return StopGone, stop
	}
	if r.Left == 0 {
		if orderCancelFrame(journal.Rows.All(), stop) == cancelNotSent {
			return StopUnchanged, stop
		}
		return StopChanging, stop
	}
	settled := stop.SendState == OrderSendStateBrokerAcknowledged
	switch {
	case settled && Remaining(stop) <= float64(r.Left)+1e-9:
		return stopChanged, stop
	case orderChangeFrame(journal.Rows.All(), stop, OrderJournalEventModifyRequested, corestore.ActionModify) == cancelNotSent,
		settled && changeRefused(journal.Rows, stop):
		return StopUnchanged, stop
	}
	return StopChanging, stop
}

// changeRefused reports whether the broker refused the order's last change.
func changeRefused(rows OrderJournalRows, view rpc.OrderView) bool {
	key, refused := OrderViewKey(view), false
	for _, row := range rows {
		if ev := row.Body; orderJournalKey(*ev) == key {
			switch {
			case ev.Type == OrderJournalEventModifyRequested:
				refused = false
			case ev.Type == OrderJournalEventBrokerError && mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status) == rpc.OrderLifecycleRejected:
				refused = true
			}
		}
	}
	return refused
}

// SaleOutcome is what the journal proves about the sale a stop made room for.
type SaleOutcome int

const (
	// SaleUnclear: it may have reached the broker, and the broker has not
	// said what became of it.
	SaleUnclear SaleOutcome = iota
	// SaleWorking: a sale of the line may still sell.
	SaleWorking
	// saleUnsent: it provably never left. The broker's own reports can still
	// contradict that (BrokerDoubtsUnsent).
	saleUnsent
	// saleRefused: the broker refused it, before or after a partial fill.
	saleRefused
	// SaleSold: it sold everything it was for.
	SaleSold
	// SaleOver: it ended without a refusal: cancelled, or its day ended.
	SaleOver
)

// StopSale is the outcome of the sale, with every try of it that follows.
type StopSale struct {
	Outcome SaleOutcome
	// Sold is what the tries have filled so far.
	Sold float64
	// Unsent are the tries the journal proves unsent.
	Unsent []UnsentTry
	// Refused says that the broker refused a try, whatever became of others.
	Refused bool
}

// SaleOf reads the sale's outcome. A sale can be tried again under another
// token (a basket leg an earlier fill overtook, an automatic order after a
// restart), so every sale of the line by Canary since the stop was changed
// counts: one that may still work holds the restore, and the last one that
// was sent decides.
func (r StopRestore) SaleOf(journal OrderJournalRead) StopSale {
	tokens := []string{r.Sale.TokenID}
	for ev := range journal.Rows.All() {
		if ev.Type == OrderJournalEventSendAttempted && ev.ActionKind == corestore.ActionPlace && !ev.At.Before(r.At) && ev.ConID == r.Stop.Contract.ConID &&
			strings.EqualFold(ev.Action, rpc.OrderActionSell) && !IsStop(rpc.OrderView{OrderType: ev.OrderType}) &&
			r.Scope().AccountMatches(ev.Account) && !slices.Contains(tokens, ev.PreviewTokenID) {
			tokens = append(tokens, ev.PreviewTokenID)
		}
	}
	sale := StopSale{Outcome: saleUnsent}
	working, unclear := false, false
	for _, token := range tokens {
		outcome, sold, wanted := saleTry(journal, token)
		sale.Sold += sold
		switch outcome {
		case saleUnsent:
			if try, ok := UnsentTryOf(journal.Rows, token); ok {
				sale.Unsent = append(sale.Unsent, try)
				continue
			}
			// The journal does not hold the try's preview, so its silence
			// proves nothing.
			outcome = SaleUnclear
		case SaleSold:
			if wanted < float64(r.Sale.Quantity)-1e-9 {
				// A smaller sale made later does not replace this one.
				continue
			}
		}
		working, unclear = working || outcome == SaleWorking, unclear || outcome == SaleUnclear
		sale.Refused = sale.Refused || outcome == saleRefused
		sale.Outcome = outcome
	}
	switch {
	case working:
		sale.Outcome = SaleWorking
	case unclear:
		sale.Outcome = SaleUnclear
	}
	return sale
}

// saleTry is what the journal proves about one try, how much of it filled and
// how much it was for.
func saleTry(journal OrderJournalRead, token string) (SaleOutcome, float64, float64) {
	outcome, _ := OrderJournalTryOutcome(journal.Rows, token)
	if outcome == OrderSendNone || outcome == OrderSendFailedUnsent {
		return saleUnsent, 0, 0
	}
	i := slices.IndexFunc(journal.Views, func(v rpc.OrderView) bool { return v.PreviewTokenID == token })
	if i < 0 {
		return SaleUnclear, 0, 0
	}
	view := journal.Views[i]
	switch {
	case outcome == OrderSendUnclear && view.PermID == 0 && view.SendState != OrderSendStateBrokerAcknowledged && view.SendState != OrderSendStateTerminal:
		// The broker has not spoken of it.
		return SaleUnclear, view.Filled, view.Quantity
	case view.LifecycleStatus == rpc.OrderLifecycleFilled || view.Quantity > 0 && view.Filled >= view.Quantity-1e-9:
		return SaleSold, view.Filled, view.Quantity
	case view.Open && (view.SendState == OrderSendStateUncertainSend || view.LifecycleStatus == rpc.OrderLifecycleUnknownReconcileRequired):
		return SaleUnclear, view.Filled, view.Quantity
	case view.Open:
		return SaleWorking, view.Filled, view.Quantity
	case view.LifecycleStatus == rpc.OrderLifecycleClosedReconciled || view.LifecycleStatus == rpc.OrderLifecycleExpiredInferred:
		// Closed by Canary's own inference; the broker never said how.
		return SaleUnclear, view.Filled, view.Quantity
	case brokerRefusedSale(journal.Rows, view):
		return saleRefused, view.Filled, view.Quantity
	}
	return SaleOver, view.Filled, view.Quantity
}

// brokerRefusedSale reports whether the broker ended a closed order by refusing it.
// A refusal can be followed by a cancelled status, so the refusal itself
// counts, unless it may have answered a change or a cancel of the order.
func brokerRefusedSale(rows OrderJournalRows, view rpc.OrderView) bool {
	if view.LifecycleStatus == rpc.OrderLifecycleRejected || view.LifecycleStatus == rpc.OrderLifecycleInactive {
		return true
	}
	key, refused := OrderViewKey(view), false
	for _, row := range rows {
		if ev := row.Body; orderJournalKey(*ev) == key {
			switch {
			case ev.Type == OrderJournalEventModifyRequested, ev.Type == OrderJournalEventCancelRequested:
				return false
			case ev.Type == OrderJournalEventBrokerError && mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status) == rpc.OrderLifecycleRejected:
				refused = true
			}
		}
	}
	return refused
}

// RestoreAnswer is what the journal proves about the one attempt.
type RestoreAnswer int

const (
	// RestoreUnanswered: the broker has not said what it did with it.
	RestoreUnanswered RestoreAnswer = iota
	// RestoreUnsent: it provably never left.
	RestoreUnsent
	// RestoreRefused: the broker refused it, or it ended without filling.
	RestoreRefused
	// RestoreWorks: the stop works, or has already sold.
	RestoreWorks
)

// Answer reads the attempt's outcome from the journal.
func (r StopRestore) Answer(journal OrderJournalRead) RestoreAnswer {
	if r.OrderRef == r.Stop.OrderRef {
		_, stop := r.Standing(journal)
		switch {
		case stop.OrderRef == "":
			return RestoreUnanswered
		case !stop.Open:
			if stop.LifecycleStatus == rpc.OrderLifecycleFilled {
				return RestoreWorks
			}
			return RestoreRefused
		case stop.SendState != OrderSendStateBrokerAcknowledged:
			return RestoreUnanswered
		case Remaining(stop) >= float64(r.Quantity)-1e-9:
			return RestoreWorks
		case changeRefused(journal.Rows, stop):
			return RestoreRefused
		}
		// The shrink's own request is in the journal too, so only the
		// attempt's token tells the growth apart.
		return tokenChange(journal.Rows, r.TokenID)
	}
	outcome, _ := OrderJournalTryOutcome(journal.Rows, r.TokenID)
	if outcome == OrderSendNone || outcome == OrderSendFailedUnsent {
		return RestoreUnsent
	}
	i := slices.IndexFunc(journal.Views, func(v rpc.OrderView) bool { return v.PreviewTokenID == r.TokenID })
	if i < 0 {
		return RestoreUnanswered
	}
	switch view := journal.Views[i]; {
	case view.LifecycleStatus == rpc.OrderLifecycleFilled || view.Open && view.SendState == OrderSendStateBrokerAcknowledged:
		return RestoreWorks
	case view.Open:
		return RestoreUnanswered
	}
	return RestoreRefused
}

// tokenChange is what the journal proves about the one change made on token.
func tokenChange(rows OrderJournalRows, token string) RestoreAnswer {
	answer := RestoreUnsent
	for _, row := range rows {
		if ev := row.Body; ev.PreviewTokenID == token && ev.ActionKind == corestore.ActionModify {
			answer = RestoreUnanswered
			if ev.Type == OrderJournalEventSendError && ev.SendDisposition == ibkrlib.SendDispositionDefinitelyUnsent {
				return RestoreUnsent
			}
		}
	}
	return answer
}

// RestoreQuantity is how much of the stop belongs back, in whole units: what
// it was for, never more than is held and not already offered by other working
// sales.
func (r StopRestore) RestoreQuantity(held, others float64) int {
	return max(0, int(math.Floor(min(float64(r.Stop.Quantity), held-others)+1e-9)))
}

// FormatStopLevel writes a stop's price as the reader sees prices.
func FormatStopLevel(level float64) string {
	return strings.TrimSuffix(strconv.FormatFloat(level, 'f', 4, 64), "00")
}

// SortStopRestores orders restores by when their stop was changed.
func SortStopRestores(rs []StopRestore) {
	slices.SortFunc(rs, func(a, b StopRestore) int { return cmp.Or(a.At.Compare(b.At), strings.Compare(a.ID, b.ID)) })
}
