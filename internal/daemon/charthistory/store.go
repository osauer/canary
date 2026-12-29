// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Chart retention is independent of freshness. Failed acquisition never
// overwrites a successful document or advances its observed clock.
// FullReadAt is when a read last replaced everything the series can re-read;
// see merge. It schedules reconciliation, never freshness.
type record struct {
	Version    int                     `json:"version"`
	Identity   string                  `json:"identity"`
	FullReadAt time.Time               `json:"full_read_at"`
	Result     rpc.MarketHistoryResult `json:"result"`
}

// Identity is the key a series is stored under and the request as the broker
// understands it, or the refusal of a request that names no series.
func (h Reader) Identity(p rpc.MarketHistoryParams) (string, rpc.MarketHistoryParams, error) {
	_, interval, err := Window(p.Range, h.Clock())
	if err != nil {
		return "", p, err
	}
	if quotes.NamesOption(p.Contract) {
		return "", p, &rpc.BadRequest{Message: "option history is not supplied"}
	}
	_, contract, _, err := h.Route(p.Contract)
	if err != nil {
		return "", p, err
	}
	if strings.ContainsFunc(contract.Symbol, unicode.IsSpace) && !shareClassSymbol.MatchString(contract.Symbol) {
		return "", p, &rpc.BadRequest{Message: "contract.symbol must be one symbol; pass the exchange in contract.exchange"}
	}
	switch contract.SecType {
	case "STK", "IND", "CASH", "FUT":
	default:
		return "", p, &rpc.BadRequest{Message: "unsupported history security type"}
	}
	if contract.SecType == "FUT" && (contract.ConID <= 0 || contract.Expiry == "") {
		return "", p, &rpc.BadRequest{Message: "history requires an exact dated futures contract"}
	}
	p.Contract = contract
	b, _ := json.Marshal(struct {
		Contract rpc.ContractParams
		Interval string
		Version  int
	}{contract, interval, 1})
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:]), p, nil
}

// shareClassSymbol is the one symbol form with a space IBKR defines:
// a share class, as in "BRK B". "SPX CBOE" put an exchange in the symbol; no
// contract matched it, and the refresh worker retried it for a day.
var shareClassSymbol = regexp.MustCompile(`^\S+ [A-Z]$`)

// load is a series as it was last read, and when its stored copy was saved.
// Every reader takes the series from here.
func (h Reader) load(ctx context.Context, key string) (*record, time.Time, error) {
	latest, _, doc, err := h.loadLatest(ctx, key)
	return latest, doc.UpdatedAt, err
}

// loadLatest is a series as it was last read, laid over the stored record it
// also returns with its document; both records are nil when there is none.
func (h Reader) loadLatest(ctx context.Context, key string) (latest, stored *record, doc corestore.StateDocument, err error) {
	// Taken before the document: a save in between leaves a later revision,
	// which already holds what was unsaved.
	last := h.Cache.unsavedOf(key)
	stored, doc, err = h.loadStored(ctx, key)
	if err != nil || stored == nil {
		return nil, nil, corestore.StateDocument{}, err
	}
	latest = new(*stored)
	if last.revision == doc.Revision && last.readAt.After(stored.Result.AsOf) {
		if last.bars != nil {
			if latest, err = h.decode(key, last.bars); err != nil {
				return nil, nil, corestore.StateDocument{}, err
			}
		}
		latest.Result.AsOf = last.readAt
	}
	return latest, stored, doc, nil
}

// loadStored is a series as the store has it, nil when it has none.
func (h Reader) loadStored(ctx context.Context, key string) (*record, corestore.StateDocument, error) {
	if h.Store == nil {
		return nil, corestore.StateDocument{}, nil
	}
	doc, ok, err := h.Store.LoadChartCache(ctx, key)
	if err != nil || !ok {
		return nil, corestore.StateDocument{}, err
	}
	saved, err := h.decode(key, doc.JSON)
	if err != nil {
		return nil, corestore.StateDocument{}, err
	}
	return saved, doc, nil
}

// decode reads an encoded record and refuses one that is not key's.
func (h Reader) decode(key string, encoded []byte) (*record, error) {
	var saved record
	if err := json.Unmarshal(encoded, &saved); err != nil {
		return nil, err
	}
	if saved.Version != 1 || saved.Identity != key || h.validate(saved.Result) != nil {
		return nil, errors.New("invalid retained chart history")
	}
	return &saved, nil
}

// validate holds a series to an exact identity: a contract id on IBKR.
// OpenD has none, and its code stands in the normalised symbol and venue the
// record's key is built from.
func (h Reader) validate(r rpc.MarketHistoryResult) error {
	if (r.Contract.ConID <= 0 && h.ContractIDs) || r.Contract.Currency == "" || r.AsOf.IsZero() || r.RequestedStart.IsZero() || r.End.After(r.AsOf.Add(time.Minute)) || len(r.Points) == 0 || len(r.Points) > 8000 {
		return errors.New("chart identity, observation or size invalid")
	}
	if r.PriceBasis != "TRADES" && r.PriceBasis != "MIDPOINT" {
		return errors.New("chart price basis unavailable")
	}
	if (r.Contract.SecType == "CASH") != (r.PriceBasis == "MIDPOINT") || r.Start != r.Points[0].At || r.End != r.Points[len(r.Points)-1].At {
		return errors.New("chart basis or coverage bounds invalid")
	}
	if r.Interval != "5 mins" && r.Interval != "30 mins" && r.Interval != "1 day" {
		return errors.New("chart interval unavailable")
	}
	for i, p := range r.Points {
		if p.At.IsZero() || !IsFinitePrice(p.Value) || p.Volume != nil && (*p.Volume < 0 || r.PriceBasis != "TRADES") || i > 0 && !p.At.After(r.Points[i-1].At) {
			return errors.New("invalid or unordered chart observations")
		}
		if p.Open != nil || p.High != nil || p.Low != nil {
			if p.Open == nil || p.High == nil || p.Low == nil || !ValidRange(*p.Open, *p.High, *p.Low, p.Value) {
				return errors.New("invalid chart range")
			}
		}
	}
	return nil
}

// IsFinitePrice reports whether v is a usable price: positive and finite.
func IsFinitePrice(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }

// FiniteOrNil is a measured value, or nil when the arithmetic gave none.
func FiniteOrNil(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return new(v)
}

// ValidRange reports whether a bar's four prices are usable and agree.
func ValidRange(open, high, low, close float64) bool {
	return IsFinitePrice(open) && IsFinitePrice(high) && IsFinitePrice(low) && IsFinitePrice(close) && low <= min(open, close) && high >= max(open, close)
}

func requestStart(p rpc.MarketHistoryParams, now time.Time) time.Time {
	if p.Range == "1D" && USCalendar(p.Contract) {
		last, current, ok := marketcal.LastCompletedSession(now, marketcal.MarketUSEquity)
		if ok {
			day := last.Date
			opens := current.Open
			if p.Contract.SecType == "STK" && !opens.IsZero() {
				loc := marketcal.NewYork()
				d := opens.In(loc)
				opens = time.Date(d.Year(), d.Month(), d.Day(), 4, 0, 0, 0, loc)
			}
			if !opens.IsZero() && !now.Before(opens) {
				day = current.Date
			}
			loc := marketcal.NewYork()
			start, _ := time.ParseInLocation("2006-01-02", day, loc)
			return start
		}
	}
	start := windowStart(p.Range, now)
	if p.Range != "1D" && p.Range != "5D" {
		return time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	}
	return start
}

// USCalendar reports whether a contract trades on the US equity calendar.
func USCalendar(c rpc.ContractParams) bool {
	if c.Currency != "USD" || c.SecType != "STK" && c.SecType != "IND" {
		return false
	}
	for _, exchange := range []string{c.PrimaryExch, c.Exchange} {
		if slices.Contains([]string{"NYSE", "NASDAQ", "ARCA", "AMEX", "ISLAND", "BATS", "IEX", "CBOE"}, exchange) {
			return true
		}
	}
	return false
}

// globexContract reports a USD future on a CME Group venue. Those trade on
// Globex almost around the clock and have no embedded venue calendar; the
// one closure the daemon can name for them is the weekend.
func globexContract(c rpc.ContractParams) bool {
	return c.SecType == "FUT" && c.Currency == "USD" && slices.Contains([]string{"CME", "CBOT", "COMEX", "NYMEX", "GLOBEX"}, c.Exchange)
}

// globexWeekendSince returns when the Globex weekend closure containing now
// began, Friday 17:00 New York, or zero while Globex trades. Holidays are
// not modelled: Globex mostly trades through them, and a refresh on one only
// re-reads bars, so the ordinary cadence stands.
func globexWeekendSince(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return time.Time{}
	}
	local := now.In(loc)
	daysSinceFriday := 0
	switch local.Weekday() {
	case time.Friday:
		if local.Hour() < 17 {
			return time.Time{}
		}
	case time.Saturday:
		daysSinceFriday = 1
	case time.Sunday:
		if local.Hour() >= 18 {
			return time.Time{}
		}
		daysSinceFriday = 2
	default:
		return time.Time{}
	}
	friday := local.AddDate(0, 0, -daysSinceFriday)
	return time.Date(friday.Year(), friday.Month(), friday.Day(), 17, 0, 0, 0, loc)
}

// reconcileEvery spaces the full reads that replace a series'
// re-readable range, catching corrections and corporate actions that an
// overlapping tail read cannot remove.
const reconcileEvery = 7 * 24 * time.Hour

// reconcileDue reports whether the series' periodic full read is due.
// It schedules a broker read but says nothing about the bars' freshness, so
// it never sets the served refresh_due.
func reconcileDue(saved *record, now time.Time) bool {
	return saved != nil && now.Sub(saved.FullReadAt) >= reconcileEvery
}

// isOverdue is the served refresh_due: the record is behind and
// the refresh worker has had its full cycle to catch it up, so a consumer
// can call the bars limited. The cycle starts where a read first became
// possible: the bars' cadence after the last read, or the end of a closure
// that held the record current (a US stock's 04:00 premarket or another
// intraday venue's open, a US daily series' fifteen minutes after the open,
// Globex's Sunday 18:00 reopen), whichever is later. So the record must
// already have been behind a whole cycle ago; judging a closure's end alone
// flipped the flag the instant it passed, before the worker could read. A
// record read within the cycle is overdue only when its view needs a prefix
// it lacks. A record inside its normal refresh cycle, or awaiting only its
// weekly reconciliation, is current.
func isOverdue(saved *record, p rpc.MarketHistoryParams, now time.Time) bool {
	cycleStart := now.Add(-refreshGrace)
	return isBehind(saved, p, now) && (saved == nil || cycleStart.Before(saved.Result.AsOf) || isBehind(saved, p, cycleStart))
}

// isBehind reports whether the retained record is behind what the
// broker would now supply: the view needs a prefix the record lacks, or its
// bars are older than their refresh cadence while the venue may have traded
// since. read reads the broker when this or
// reconcileDue holds.
func isBehind(saved *record, p rpc.MarketHistoryParams, now time.Time) bool {
	if saved == nil {
		return true
	}
	// Request keys may still say SMART; only the retained broker identity
	// can choose the venue calendar and establish whether a prefix is missing.
	p.Contract = saved.Result.Contract
	if requestStart(p, now).Before(saved.Result.RequestedStart) {
		return true
	}
	r := saved.Result
	if globexContract(r.Contract) {
		// Bars read after Friday's close stand until Sunday evening; a
		// weekend refresh would only ask the broker for the same session.
		if since := globexWeekendSince(now); !since.IsZero() && r.AsOf.After(since) {
			return false
		}
	}
	if USCalendar(r.Contract) && r.Interval == "1 day" {
		last, current, ok := marketcal.LastCompletedSession(now.Add(-15*time.Minute), marketcal.MarketUSEquity)
		if ok && !current.IsOpen && r.AsOf.After(last.Close.Add(15*time.Minute)) && r.End.Format("2006-01-02") >= last.Date {
			return false
		}
	}
	if USCalendar(r.Contract) && r.Interval != "1 day" {
		last, current, ok := marketcal.LastCompletedSession(now, marketcal.MarketUSEquity)
		if ok {
			finished, opens := last.Close, current.Open
			if r.Contract.SecType == "STK" {
				loc := marketcal.NewYork()
				d := finished.In(loc)
				finished = time.Date(d.Year(), d.Month(), d.Day(), 20, 15, 0, 0, loc)
				if !opens.IsZero() {
					d = opens.In(loc)
					opens = time.Date(d.Year(), d.Month(), d.Day(), 4, 0, 0, 0, loc)
				}
			} else {
				finished = finished.Add(15 * time.Minute)
			}
			closed := opens.IsZero() || now.Before(opens) || !current.Close.IsZero() && now.After(current.Close) && now.After(finished)
			if closed && now.After(finished) && r.AsOf.After(finished) {
				return false
			}
		}
	}
	interval := 5 * time.Minute
	if r.Interval == "30 mins" {
		interval = 30 * time.Minute
	} else if r.Interval == "1 day" {
		interval = time.Hour
	}
	return now.Sub(r.AsOf) >= interval
}

func tailDaysOf(saved *record, p rpc.MarketHistoryParams, now time.Time) int {
	if saved == nil {
		return 0
	}
	p.Contract = saved.Result.Contract
	if saved.Result.Interval == "1 day" && reconcileDue(saved, now) {
		return -min(1830, max(1, int(math.Ceil(now.Sub(saved.Result.RequestedStart).Hours()/24))))
	}
	if requestStart(p, now).Before(saved.Result.RequestedStart) || reconcileDue(saved, now) {
		return 0 // Missing prefix or periodic corporate-action/correction reconciliation.
	}
	return incrementalDays(saved, now)
}

func incrementalDays(saved *record, now time.Time) int {
	// IBKR durations are rounded days. Re-read the tail with an overlap rather
	// than the whole multi-year request. A changed older overlap forces a full read.
	days := int(math.Ceil(now.Sub(saved.Result.End).Hours()/24)) + 3
	return max(1, days)
}

// reserveReconciliation paces full-range reads separately from routine
// freshness. Reserve before dispatch, so concurrent range readers cannot each
// launch a full retry. Failure leaves the last-good document and FullReadAt
// untouched. Restart may try once again; no failure becomes a durable veto.
func (h Reader) reserveReconciliation(key string, now time.Time) bool {
	h.Cache.mu.Lock()
	defer h.Cache.mu.Unlock()
	if h.Cache.reconcileRetry == nil {
		h.Cache.reconcileRetry = make(map[string]time.Time)
	}
	for key, retryAt := range h.Cache.reconcileRetry {
		if !now.Before(retryAt) {
			delete(h.Cache.reconcileRetry, key)
		}
	}
	if _, reserved := h.Cache.reconcileRetry[key]; reserved || len(h.Cache.reconcileRetry) >= interestLimit {
		return false
	}
	h.Cache.reconcileRetry[key] = now.Add(15 * time.Minute)
	return true
}

func overlapChanged(old, next rpc.MarketHistoryResult) bool {
	if old.Interval != "1 day" {
		return false
	}
	values := make(map[int64]float64, len(old.Points))
	for _, p := range old.Points {
		values[p.At.Unix()] = p.Value
	}
	cutoff := old.End.AddDate(0, 0, -2)
	for _, p := range next.Points {
		if v, ok := values[p.At.Unix()]; ok && p.At.Before(cutoff) && v != p.Value {
			return true
		}
	}
	return false
}

// LogFallback records why a refresh served history recorded
// through a time
// instead of fresh bars: the RPC carries only a fixed detail, and a silent
// refresh loop cannot be told apart from a broker that never answers.
func (h Reader) LogFallback(p rpc.MarketHistoryParams, through time.Time, cause error) {
	if h.Warnf == nil {
		return
	}
	if errors.Is(cause, ibkrlib.ErrIBKRUnavailable) && h.JoinsOutage("history refresh requires the broker; recorded history remains available") {
		return
	}
	if errors.Is(cause, ibkrlib.ErrHistoricalServiceStalled) || errors.Is(cause, context.DeadlineExceeded) && h.BarFarmDown() {
		// Announced once by the connector (a declared stall, or a bar farm
		// broken past its attention threshold, whose recovery also warns);
		// data health carries it per series. Each timed-out read warned on
		// its own before: about 50 lines inside one ushmds break.
		h.Debugf("market history %s %s: %v; serving recorded history through %s", p.Contract.Symbol, p.Range, cause, through.UTC().Format("2006-01-02"))
		return
	}
	h.Warnf("market history %s %s: IBKR refresh failed: %v; serving recorded history through %s", p.Contract.Symbol, p.Range, cause, through.UTC().Format("2006-01-02"))
}

// read is the daemon-owned acquisition/selection path. Requests
// own fetch cancellation; the server owns the database and its short merge lock.
func (h Reader) read(ctx context.Context, key string, p rpc.MarketHistoryParams, now time.Time, fetch func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)) (*rpc.MarketHistoryResult, error) {
	saved, storedAt, err := h.load(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("chart cache integrity: %w", err)
	}
	if saved != nil && !isBehind(saved, p, now) && !reconcileDue(saved, now) {
		return selectRange(saved, storedAt, p, now, "cache", "", false), nil
	}
	tail := tailDaysOf(saved, p, now)
	if saved != nil && reconcileDue(saved, now) && !h.reserveReconciliation(key, now) {
		// A retry of old history must not monopolise acquisition. Do not use
		// a tail to satisfy a missing prefix; that request still needs a full
		// response. The retained selection explicitly reports its coverage.
		resolved := p
		resolved.Contract = saved.Result.Contract
		if !isBehind(saved, p, now) || requestStart(resolved, now).Before(saved.Result.RequestedStart) {
			return selectRange(saved, storedAt, p, now, "cache", "Full history reconciliation pending", false), nil
		}
		tail = incrementalDays(saved, now)
	}
	fresh, fetchErr := fetch(ctx, p, tail, now)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if fetchErr == nil {
		if fresh == nil {
			fetchErr = errors.New("history response absent")
		} else {
			fetchErr = h.validate(*fresh)
		}
	}
	if fetchErr == nil && !responseMatches(p, *fresh, now) {
		fetchErr = errors.New("history response identity or clock changed")
	}
	if fetchErr == nil && tail > 0 && overlapChanged(saved.Result, *fresh) {
		if !h.reserveReconciliation(key, now) {
			// Never splice a changed price basis into an unreconciled prefix.
			return selectRange(saved, storedAt, p, now, "cache", "Historical corrections await full reconciliation", true), nil
		}
		tail = -min(1830, max(1, int(math.Ceil(now.Sub(saved.Result.RequestedStart).Hours()/24))))
		fresh, fetchErr = fetch(ctx, p, tail, now)
		if fetchErr == nil && fresh != nil {
			fetchErr = h.validate(*fresh)
		} else if fetchErr == nil {
			fetchErr = errors.New("history response absent")
		}
		if fetchErr == nil && !responseMatches(p, *fresh, now) {
			fetchErr = errors.New("history response identity or clock changed")
		}
	}
	if fetchErr != nil {
		if err := ctx.Err(); err != nil {
			// The reader left or the daemon is stopping: the read was
			// abandoned, not failed, whichever read it cut. Only the tail read
			// checked this, so a reconciliation read cut by shutdown warned
			// "IBKR refresh failed: context canceled".
			return nil, err
		}
		if saved == nil {
			return nil, fetchErr
		}
		if IsRefusal(fetchErr) {
			// The served fallback carries only a fixed detail, so the
			// refresh worker cannot classify it. Relay the broker's verdict
			// to its memory here, which says it once instead of per attempt.
			h.rememberRefusal(p.Contract, now, fetchErr)
		} else {
			h.LogFallback(p, saved.Result.End, fetchErr)
		}
		return selectRange(saved, storedAt, p, now, "cache", "IBKR refresh unavailable; showing recorded history", true), nil
	}
	// The broker defined the contract and answered with bars, so a remembered
	// definition verdict for it no longer holds.
	h.forgetRefusal(p.Contract)
	if saved != nil && tail <= 0 {
		if compared, absent := absentRecorded(saved.Result, *fresh, now); isThin(*fresh, compared, absent) {
			h.LogFallback(p, saved.Result.End, fmt.Errorf("response lacks sessions the recorded history has: %s", sessionsLabel(*fresh, compared, absent)))
			return selectRange(saved, storedAt, p, now, "cache", "IBKR returned incomplete history; previous range retained", true), nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Different range requests may finish together. Re-read under this short
	// lock so a shorter response cannot erase a concurrently retained long one.
	h.Cache.storeMu.Lock()
	defer h.Cache.storeMu.Unlock()
	latest, stored, doc, err := h.loadLatest(ctx, key)
	if err != nil {
		return nil, err
	}
	latestAt := doc.UpdatedAt
	if latest != nil && latest.Result.AsOf.After(fresh.AsOf) {
		return selectRange(latest, latestAt, p, now, "cache", "", false), nil
	}
	if latest != nil && (latest.Result.Contract != fresh.Contract || latest.Result.PriceBasis != fresh.PriceBasis || latest.Result.RegularHoursOnly != fresh.RegularHoursOnly) {
		// A resolved identity or basis change starts a new series. Never splice
		// old listing/expiry/split conventions into the replacement.
		latest = nil
	}
	if latest != nil && tail <= 0 {
		compared, absent := absentRecorded(latest.Result, *fresh, now)
		if isThin(*fresh, compared, absent) {
			h.LogFallback(p, latest.Result.End, fmt.Errorf("response lacks sessions the recorded history has: %s", sessionsLabel(*fresh, compared, absent)))
			return selectRange(latest, latestAt, p, now, "cache", "IBKR returned incomplete history; previous range retained", true), nil
		}
		if len(absent) > 0 {
			// A futures read lacking a few older sessions: keep the recorded
			// bars for those sessions and reconcile the rest.
			kept := *fresh
			kept.Points = append(slices.Clone(fresh.Points), absent...)
			slices.SortFunc(kept.Points, func(a, b rpc.MarketHistoryPoint) int { return a.At.Compare(b.At) })
			fresh = &kept
			if h.Warnf != nil {
				log := h.Warnf
				if len(countedSessions(*fresh, absent)) == 0 {
					log = h.Infof // sessions without trades only: the expected artefact
				}
				log("market history %s %s: IBKR response lacks sessions the recorded history has: %s; kept the recorded bars", p.Contract.Symbol, p.Range, sessionsLabel(*fresh, compared, absent))
			}
		}
	}
	next := merge(key, latest, *fresh, tail <= 0, now)
	storedAt = time.Time{}
	detail := ""
	if h.Store != nil {
		if storedAt, err = h.keep(ctx, key, stored, doc, next, tail > 0 && latest != nil); err != nil {
			detail = "Chart displayed; database save failed"
		}
	} else {
		detail = "Chart displayed; durable storage unavailable"
	}
	return selectRange(&next, storedAt, p, now, "ibkr", detail, false), nil
}

// absentRecorded compares a full read with the record it replaces:
// compared are the recorded sessions inside the span the read replaces (see
// replaceFrom) that have stood for two days, and absent are those the
// read lacks, both oldest first.
func absentRecorded(old, fresh rpc.MarketHistoryResult, now time.Time) (compared, absent []rpc.MarketHistoryPoint) {
	points := make(map[int64]bool, len(fresh.Points))
	for _, p := range fresh.Points {
		points[p.At.Unix()] = true
	}
	from := replaceFrom(fresh)
	for _, p := range old.Points {
		if p.At.Before(from) || !p.At.Before(now.Add(-48*time.Hour)) {
			continue
		}
		compared = append(compared, p)
		if !points[p.At.Unix()] {
			absent = append(absent, p)
		}
	}
	return compared, absent
}

// A dated futures contract's daily history is patchy a year back. A
// deferred contract month has many sessions without trades, which IBKR
// serves as zero-volume bars in one response and omits in the next; NQ's
// December contract recorded 133 of them in 250 sessions. Those are kept
// whenever a read lacks them and never count. Of
// the traded sessions a futures read may lack up to a tenth, as long as it
// carries the latest five; beyond that it is thin.
const (
	patchyAbsentPercent  = 10
	patchyRecentSessions = 5
)

// isTradeless reports a recorded session without trades: zero volume.
// IBKR serves it as a flat bar at the settlement, which records carry with
// open, high and low; bars recorded before those were kept have none. Either
// way the volume says it.
func isTradeless(p rpc.MarketHistoryPoint) bool {
	return p.Volume != nil && *p.Volume == 0
}

// countedSessions returns the sessions the patchy bound counts: for a dated
// futures contract those with trades, for every other type all of them.
func countedSessions(fresh rpc.MarketHistoryResult, points []rpc.MarketHistoryPoint) []rpc.MarketHistoryPoint {
	if fresh.Contract.SecType != "FUT" {
		return points
	}
	return slices.DeleteFunc(slices.Clone(points), isTradeless)
}

// isThin reports whether a full read that lacks recorded
// sessions is incomplete, so it must not replace the record. For stocks,
// indices and FX any absent session is. For a dated futures contract only a
// read beyond the patchy bound is; within it the record keeps its bars for
// the absent sessions and the rest is reconciled.
func isThin(fresh rpc.MarketHistoryResult, compared, absent []rpc.MarketHistoryPoint) bool {
	if len(absent) == 0 {
		return false
	}
	if fresh.Contract.SecType != "FUT" {
		return true
	}
	compared, absent = countedSessions(fresh, compared), countedSessions(fresh, absent)
	if len(absent) == 0 {
		return false
	}
	if len(absent)*100 > len(compared)*patchyAbsentPercent {
		return true
	}
	recent := compared[max(0, len(compared)-patchyRecentSessions):]
	return !absent[len(absent)-1].At.Before(recent[0].At)
}

// sessionsLabel names absent sessions in the log: how many of the
// counted sessions are absent and the first three, as session dates for
// daily bars, then how many sessions without trades are absent.
func sessionsLabel(r rpc.MarketHistoryResult, compared, absent []rpc.MarketHistoryPoint) string {
	counted, missing := countedSessions(r, compared), countedSessions(r, absent)
	layout := "2006-01-02 15:04Z"
	if r.TimestampKind == "session_date" {
		layout = "2006-01-02"
	}
	var parts []string
	if len(missing) > 0 {
		names := make([]string, 0, 4)
		for _, p := range missing[:min(3, len(missing))] {
			names = append(names, p.At.UTC().Format(layout))
		}
		if len(missing) > 3 {
			names = append(names, "…")
		}
		parts = append(parts, fmt.Sprintf("%d of %d (%s)", len(missing), len(counted), strings.Join(names, ", ")))
	}
	if tradeless := len(absent) - len(missing); tradeless > 0 {
		parts = append(parts, fmt.Sprintf("%d without trades", tradeless))
	}
	return strings.Join(parts, " and ")
}

// replaceFrom is where a full read starts to replace the sessions a
// record holds: the span it requested. IBKR serves a dated futures
// contract's bars only about a year back, a window that rolls forward with
// the clock, while the record keeps the sessions it already holds. Recorded
// sessions before the first bar served lie beyond that depth, not outside a
// thin response, so they are retained unreconciled; a dated contract's
// prices are never adjusted, so nothing is spliced. For every other type a
// recorded session the response lacks still marks it incomplete.
func replaceFrom(fresh rpc.MarketHistoryResult) time.Time {
	if fresh.Contract.SecType == "FUT" && fresh.Start.After(fresh.RequestedStart) {
		return fresh.Start
	}
	return fresh.RequestedStart
}

func merge(key string, old *record, fresh rpc.MarketHistoryResult, full bool, now time.Time) record {
	next := record{Version: 1, Identity: key, FullReadAt: now, Result: fresh}
	next.Result.Cache = nil
	points := make(map[int64]rpc.MarketHistoryPoint)
	if old != nil {
		next.FullReadAt = old.FullReadAt
		from := replaceFrom(fresh)
		for _, p := range old.Result.Points {
			// A full overlapping fetch replaces its own interval, including
			// removed/corrected observations, while retaining older ranges.
			if !full || p.At.Before(from) {
				points[p.At.Unix()] = p
			}
		}
		if old.Result.RequestedStart.Before(fresh.RequestedStart) {
			next.Result.RequestedStart = old.Result.RequestedStart
		}
	}
	for _, p := range fresh.Points {
		points[p.At.Unix()] = p
	}
	all := make([]rpc.MarketHistoryPoint, 0, len(points))
	for _, p := range points {
		all = append(all, p)
	}
	slices.SortFunc(all, func(a, b rpc.MarketHistoryPoint) int { return a.At.Compare(b.At) })
	var prunedBefore time.Time
	if fresh.Interval == "1 day" {
		cutoff := now.AddDate(-5, 0, 0).AddDate(0, 0, -1)
		if len(all) > 0 && all[0].At.Before(cutoff) {
			prunedBefore = cutoff
		}
		all = slices.DeleteFunc(all, func(p rpc.MarketHistoryPoint) bool { return p.At.Before(cutoff) })
	} else {
		// Keep twenty observed venue dates. The source's range and session
		// metadata remains explicit; missing dates are never called sessions.
		loc := time.UTC
		if USCalendar(fresh.Contract) {
			loc = marketcal.NewYork()
		}
		dates, prev, start := 0, "", 0
		for i, a := range slices.Backward(all) {
			date := a.At.In(loc).Format("2006-01-02")
			if date != prev {
				dates++
				prev = date
			}
			if dates > 20 {
				start = i + 1
				break
			}
		}
		all = all[start:]
		if start > 0 {
			prunedBefore = all[0].At
		}
	}
	if len(all) > 8000 {
		all = all[len(all)-8000:]
		prunedBefore = all[0].At
	}
	next.Result.Points = all
	if len(all) > 0 {
		next.Result.Start, next.Result.End = all[0].At, all[len(all)-1].At
		if next.Result.RequestedStart.Before(prunedBefore) {
			next.Result.RequestedStart = prunedBefore
		}
	}
	// A full read reconciles what it re-read. Daily reconciliation requests
	// the retained depth, so it counts once it reaches the start still
	// retained after pruning. Twenty retained venue dates outlast every
	// intraday request window and no read returns to them, so a full
	// intraday read of its window is the whole reconciliation that series
	// can have. Requiring the retained range there never advanced the clock,
	// and every refresh became a full read reported as refresh due.
	if full && (old == nil || fresh.Interval != "1 day" || !fresh.RequestedStart.After(next.Result.RequestedStart)) {
		next.FullReadAt = now
	}
	return next
}

func responseMatches(p rpc.MarketHistoryParams, r rpc.MarketHistoryResult, now time.Time) bool {
	c := p.Contract
	_, interval, _ := Window(p.Range, now)
	return (c.ConID == 0 || c.ConID == r.Contract.ConID) && c.Symbol == r.Contract.Symbol && c.Currency == r.Contract.Currency && c.SecType == r.Contract.SecType && (c.Expiry == "" || c.Expiry == r.Contract.Expiry) && r.Interval == interval && !r.AsOf.After(now.Add(time.Minute)) && !r.End.After(now.Add(time.Minute)) && r.RegularHoursOnly == (interval == "1 day") && r.TimestampKind == map[bool]string{true: "session_date", false: "instant"}[interval == "1 day"]
}

func selectRange(saved *record, storedAt time.Time, p rpc.MarketHistoryParams, now time.Time, selected, detail string, failed bool) *rpc.MarketHistoryResult {
	r := saved.Result
	r.Range = p.Range
	p.Contract = r.Contract
	start := requestStart(p, now)
	r.RequestedStart = start
	r.Points = slices.Clone(saved.Result.Points)
	r.Points = slices.DeleteFunc(r.Points, func(p rpc.MarketHistoryPoint) bool { return p.At.Before(start) })
	coverage := "observed"
	if start.Before(saved.Result.RequestedStart) {
		coverage = "partial"
	}
	missing := missingSessions(r, start, now)
	if missing > 0 {
		coverage = "partial"
	}
	previous := len(r.Points) == 0
	if previous {
		// Preserve the last recorded window, explicitly identified as older.
		r.Points = slices.Clone(saved.Result.Points)
		previousStart := requestStart(p, r.Points[len(r.Points)-1].At)
		r.Points = slices.DeleteFunc(r.Points, func(p rpc.MarketHistoryPoint) bool { return p.At.Before(previousStart) })
		coverage = "previous_window"
	}
	r.Start, r.End = r.Points[0].At, r.Points[len(r.Points)-1].At
	reconcileDue := reconcileDue(saved, now)
	if reconcileDue && detail == "" {
		detail = "Full history reconciliation pending"
	}
	r.Cache = &rpc.MarketHistoryCache{Selected: selected, StoredAt: storedAt, FetchedAt: saved.Result.AsOf, CoveredThrough: r.End, Coverage: coverage, MissingSessions: missing, Detail: detail, RefreshFailed: failed, RefreshDue: isOverdue(saved, p, now), ReconciliationDue: reconcileDue, PreviousWindow: previous}
	return &r
}

// missingSessions checks known US daily sessions only. It does not infer
// expected intraday trades, listing dates, or unsupported venue calendars.
func missingSessions(r rpc.MarketHistoryResult, start, now time.Time) int {
	if r.Interval != "1 day" || !USCalendar(r.Contract) {
		return 0
	}
	observed := make(map[string]bool, len(r.Points))
	for _, p := range r.Points {
		observed[p.At.UTC().Format("2006-01-02")] = true
	}
	loc := marketcal.NewYork()
	cal := marketcal.NewWithClock(func() time.Time { return now })
	day := time.Date(start.Year(), start.Month(), start.Day(), 12, 0, 0, 0, loc)
	missing := 0
	for i := 0; i < 1831 && day.Before(now); i++ {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, day)
		if err == nil && !session.Close.IsZero() && session.Close.Add(15*time.Minute).Before(now) && !observed[session.Date] {
			missing++
		}
		day = day.AddDate(0, 0, 1)
	}
	return missing
}

// Seed reads an intraday series' whole padded window from the
// broker and adds it to the retained record, removing nothing recorded.
func (h Reader) Seed(ctx context.Context, p rpc.MarketHistoryParams) error {
	key, p, err := h.Identity(p)
	if err != nil {
		return err
	}
	now := h.Clock()
	fresh, err := h.Fetch(ctx, p, 0, now)
	if err == nil && fresh == nil {
		err = errors.New("history response absent")
	}
	if err == nil {
		err = h.validate(*fresh)
	}
	if err == nil && !responseMatches(p, *fresh, now) {
		err = errors.New("history response identity or clock changed")
	}
	if err != nil {
		return err
	}
	h.Cache.storeMu.Lock()
	defer h.Cache.storeMu.Unlock()
	latest, stored, doc, err := h.loadLatest(ctx, key)
	if err != nil {
		return err
	}
	if latest != nil && (latest.Result.Contract != fresh.Contract || latest.Result.PriceBasis != fresh.PriceBasis) {
		return errors.New("retained series changed identity")
	}
	if latest != nil && latest.Result.AsOf.After(fresh.AsOf) {
		return nil // a newer read landed meanwhile; the next seed can add the days
	}
	next := merge(key, latest, *fresh, false, now)
	if h.Store == nil {
		return nil
	}
	_, err = h.keep(ctx, key, stored, doc, next, false)
	return err
}

// Retained is a series exactly as the chart cache retains it, every
// recorded day included, or nil when there is none to read. It never asks the
// broker; the error says that p names no series.
func (h Reader) Retained(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
	key, _, err := h.Identity(p)
	if err != nil {
		return nil, err
	}
	saved, _, err := h.load(ctx, key)
	if err != nil || saved == nil {
		return nil, nil
	}
	r := saved.Result
	return &r, nil
}

// RetainedOrRequested serves a research series from the chart cache
// and reads it through the bounded history request only when the cache no
// longer holds it. The cache keeps a bounded number of series and drops the
// least recently written, so a series the evening collection wrote can be
// gone by the next morning; reading that as a missing measurement made an
// interactive tape archive a capture without SPY, VIX and the leaders. The
// request registers no follow interest, so no all-day chart refresh starts,
// and a retained series costs no broker request at all.
func (h Reader) RetainedOrRequested(ctx context.Context, p rpc.MarketHistoryParams, now time.Time) (*rpc.MarketHistoryResult, error) {
	key, params, err := h.Identity(p)
	if err != nil {
		return nil, err
	}
	saved, storedAt, err := h.load(ctx, key)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		return selectRange(saved, storedAt, params, now, "cache", "", false), nil
	}
	return h.Request(ctx, p)
}
