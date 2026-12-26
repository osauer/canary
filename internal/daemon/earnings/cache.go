// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Cache serves per-symbol next-earnings dates for the trading
// rulebook (rules 6-8). Fetches never run on the snapshot path. Provider
// attempts, their last-good values, and the aggregate resolution are committed
// atomically before readers can observe them. Ambiguity is always unknown,
// never a guessed date.

const (
	earningsStoreFilename              = "earnings-dates.json"
	earningsPersistVersion             = 4
	earningsIdentityPersistVersion     = 3
	earningsPreviousPersistVersion     = 2
	earningsLegacyVersion              = 1
	earningsNasdaqParserContractLegacy = 1
	// v2 accepted a nested no-date announcement, so only its no-date outcomes
	// need re-reading under a stricter grammar. v3 additionally demanded a
	// nested data.status for a dated announcement, an envelope the endpoint
	// does not serve; v4 reads the top-level status as the one authority for
	// dated and no-date announcements alike. v5 reads an elapsed announcement
	// date as no-date-published rather than a grammar break, so every v4
	// format_change is re-read at once. Previous is the due rule's "re-read
	// this" mark; FirstExact is the oldest label a persisted attempt may still
	// carry. They move independently.
	earningsNasdaqParserContractPrevious   = 2
	earningsNasdaqParserContractFirstExact = 2
	NasdaqParserContract                   = 5
	FreshWindow                            = 24 * time.Hour
	earningsTTL                            = 45 * 24 * time.Hour
	FetchTimeout                           = 8 * time.Second
	// A source that refuses every request is asked half as often after each
	// refusal, up to a cap; its first answer returns to the daily cadence.
	// Without it, when Nasdaq's edge refused every request, the daemon asked
	// again every 15 minutes.
	earningsFailureRetry         = SourceRefusalRetry
	earningsAuthorityCommitRetry = time.Minute
	// A temporary connector-inactive mark is not a provider verdict. Keep its
	// durable retry inside the connector's bounded 12-hour mark lifetime so a
	// restart cannot turn that session-local observation into the 45-day
	// unsupported-security quiet period below.
	ContractResolutionRetry = 5 * time.Minute
	// Format, entitlement, protocol, and other non-retryable provider failures
	// remain due failures, but one failed read is enough for the daily source
	// cadence. Their typed outcome and next attempt survive daemon restart.
	NonRetryableFailureRetry = 24 * time.Hour
	// A subscription added after a not-entitled answer must not wait for the
	// daily retry, so the account is asked again hourly: one metadata read,
	// however many names are followed.
	secondaryEntitlementRecheck = time.Hour
	earningsFetchConcurrency    = 4
	AuthorityScope              = "market/events/earnings"
	// Keep the established state kind: a newer payload under the same key makes
	// older binaries reject the authority instead of silently reading a stale
	// sibling document.
	earningsStateKind = "earnings_dates.current.v1"

	earningsProviderObservationKind = "earnings_dates.provider_outcome.v3"
	NasdaqProvider                  = "nasdaq"
	WSHProvider                     = "ibkr_wsh"

	earningsIdentityObservationVersion = 1
	earningsIdentityObservationKind    = "earnings_dates.identity_outcome.v1"
	earningsIdentityObservationSource  = "ibkr.contract_details"
)

const (
	earningsReasonConsensus        = "consensus"
	ReasonSingleSource             = "single_source"
	earningsReasonRetainedLastGood = "retained_last_good"
	ReasonConflicting              = "conflicting_sources"
	earningsReasonDateElapsed      = "date_elapsed"
	ReasonBrokerNonIssuer          = "broker_nonissuer"
	// ReasonReported marks a name whose last published date has
	// passed and whose next one is not published yet: the print is a kept
	// event, never "no date published". ReasonDateWithdrawn marks a
	// future date the provider pulled before the day.
	ReasonReported      = "reported"
	ReasonDateWithdrawn = "date_withdrawn"
)

const (
	IdentityNotApplicable = "not_applicable"
	IdentityIssuer        = "issuer"
	IdentityUnknown       = "unknown"
)

// Entry is one provider's next earnings date.
type Entry struct {
	// Date is the next earnings date, YYYY-MM-DD (ET calendar date).
	Date string `json:"date"`
	// TimeOfDay is "amc", "bmo", or "" when the provider did not say.
	TimeOfDay string `json:"time_of_day,omitempty"`
	// Estimated marks provider-flagged unconfirmed dates.
	Estimated  bool      `json:"estimated,omitempty"`
	ObservedAt time.Time `json:"observed_at"`
}

// earningsPersistEnvelopeV1 is deliberately pinned for the unpublished JSON
// cutover importer. Never point it at the live v4 authority.
type earningsPersistEnvelopeV1 struct {
	Version int              `json:"version"`
	Entries map[string]Entry `json:"entries"`
}

type earningsPersistEnvelope struct {
	Version int                    `json:"version"`
	Symbols map[string]SymbolState `json:"symbols"`
}

// ProviderAttempt is the outcome of one fetch, with its failure and when the
// next one is due.
type ProviderAttempt struct {
	Status                string             `json:"status"`
	Entry                 *Entry             `json:"entry,omitempty"`
	AttemptedAt           time.Time          `json:"attempted_at"`
	CompletedAt           time.Time          `json:"completed_at"`
	NextAttempt           *time.Time         `json:"next_attempt,omitempty"`
	LastFailure           *rpc.SourceFailure `json:"last_failure,omitempty"`
	ParserContractVersion int                `json:"parser_contract_version,omitempty"`
}

// ProviderState keeps a provider's last attempt beside its last good entry, so
// a failed fetch never erases a date.
type ProviderState struct {
	LastAttempt ProviderAttempt `json:"last_attempt"`
	LastGood    *Entry          `json:"last_good,omitempty"`
}

// earningsIdentityAttempt is independent broker contract-details evidence.
// ConID and SecType bind the proof to one current held stock identity. Outcome
// is deliberately closed and never retains the broker's raw StockType.
type earningsIdentityAttempt struct {
	ConID       int                `json:"con_id"`
	SecType     string             `json:"sec_type"`
	Outcome     string             `json:"outcome"`
	AttemptedAt time.Time          `json:"attempted_at"`
	CompletedAt time.Time          `json:"completed_at"`
	NextAttempt *time.Time         `json:"next_attempt"`
	LastFailure *rpc.SourceFailure `json:"last_failure,omitempty"`
}

type earningsIdentityState struct {
	LastAttempt       earningsIdentityAttempt `json:"last_attempt"`
	LastNotApplicable *earningsIdentityProof  `json:"last_not_applicable,omitempty"`
}

type earningsIdentityProof struct {
	ConID                int       `json:"con_id"`
	SecType              string    `json:"sec_type"`
	ObservedAt           time.Time `json:"observed_at"`
	AuthorityRevision    int64     `json:"authority_revision"`
	AuthorityFingerprint string    `json:"authority_fingerprint"`
	ObservationID        int64     `json:"observation_id"`
}

type earningsIdentityObservationPayload struct {
	Version int                     `json:"version"`
	Attempt earningsIdentityAttempt `json:"attempt"`
}

// Resolution is persisted as the exact cross-provider decision made
// at commit time. Readers re-resolve against the current clock so TTL expiry
// cannot leave a formerly valid date usable forever.
type Resolution struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Entry  *Entry `json:"entry,omitempty"`
	Stale  bool   `json:"stale,omitempty"`
}

// SymbolState is one symbol's provider states, broker identity check and their
// resolution. Past published dates are kept separately, in Cache.events.
type SymbolState struct {
	Resolution Resolution               `json:"resolution"`
	Providers  map[string]ProviderState `json:"providers"`
	Identity   *earningsIdentityState   `json:"identity,omitempty"`
	UpdatedAt  time.Time                `json:"updated_at"`
}

type earningsProviderAttemptLegacy struct {
	Status      string             `json:"status"`
	Entry       *Entry             `json:"entry,omitempty"`
	AttemptedAt time.Time          `json:"attempted_at"`
	CompletedAt time.Time          `json:"completed_at"`
	NextAttempt *time.Time         `json:"next_attempt,omitempty"`
	LastFailure *rpc.SourceFailure `json:"last_failure,omitempty"`
}

type earningsProviderStateLegacy struct {
	LastAttempt earningsProviderAttemptLegacy `json:"last_attempt"`
	LastGood    *Entry                        `json:"last_good,omitempty"`
}

// The v2 and v3 state shapes are pinned for strict in-place migration. Keeping
// separate provider types prevents an older document from smuggling the v4
// parser-contract field.
type SymbolStateV2 struct {
	Resolution Resolution                             `json:"resolution"`
	Providers  map[string]earningsProviderStateLegacy `json:"providers"`
	UpdatedAt  time.Time                              `json:"updated_at"`
}

type earningsPersistEnvelopeV2 struct {
	Version int                      `json:"version"`
	Symbols map[string]SymbolStateV2 `json:"symbols"`
}

type SymbolStateV3 struct {
	Resolution Resolution                             `json:"resolution"`
	Providers  map[string]earningsProviderStateLegacy `json:"providers"`
	Identity   *earningsIdentityState                 `json:"identity,omitempty"`
	UpdatedAt  time.Time                              `json:"updated_at"`
}

type earningsPersistEnvelopeV3 struct {
	Version int                      `json:"version"`
	Symbols map[string]SymbolStateV3 `json:"symbols"`
}

// ResolutionView is the cache's typed rulebook integration surface.
// Provider data is already redacted and ordered deterministically.
type ResolutionView struct {
	Status string
	Reason string
	Entry  Entry
	Stale  bool
	// ReportedOn is the last published date that has passed, YYYY-MM-DD,
	// when Status is reported; Entry is then empty because no next date is
	// published.
	ReportedOn string
	Providers  []rpc.EarningsProviderInfo
	Identity   *rpc.EarningsIdentityInfo
}

// Event is one published date kept after the day (the daemon.db
// earnings_events row), so a print the desk knew is never forgotten.
type Event struct {
	Date        string
	Source      string
	TimeOfDay   string
	Estimated   bool
	FirstSeen   time.Time
	LastSeen    time.Time
	WithdrawnAt *time.Time
}

// ProviderFetchResult is what a provider fetch returns before the cache
// schedules the next one.
type ProviderFetchResult struct {
	Status  string
	Entry   Entry
	Failure *rpc.SourceFailure
}

// The error return is local-log-only. Implementations must put only stable,
// allowlisted data in Result; raw upstream text never enters persistence/RPC.
type ProviderFetcher func(context.Context, string) (ProviderFetchResult, error)

// IdentityFetchResult says whether the broker's contract details describe an
// issuer. RetainProof keeps an earlier proof in force when this attempt
// failed.
type IdentityFetchResult struct {
	Outcome     string
	Failure     *rpc.SourceFailure
	RetainProof bool
}

// IdentityFetcher asks the broker about one symbol and contract ID.
type IdentityFetcher func(context.Context, string, int) (IdentityFetchResult, error)

// RefreshTarget names one symbol to refresh and the contract that identifies
// it.
type RefreshTarget struct {
	Symbol  string
	ConID   int
	SecType string
}

// Cache is the earnings authority. It is safe for concurrent use once
// configured; call SetFetchURL before the first refresh.
type Cache struct {
	mu      sync.Mutex
	symbols map[string]SymbolState
	// events keeps every date a provider published, per symbol, after the
	// day and after the provider stops publishing it. It is read beside the
	// provider resolution, never folded into it: the persisted resolution
	// stays the exact cross-provider decision.
	events   map[string][]Event
	inflight map[string]bool
	store    *earningsStore
	client   *http.Client
	logf     func(format string, args ...any)
	// debugf takes outcomes that are not news to an operator, such as a
	// provider confirming a verdict it already gave and the brief names.
	debugf func(format string, args ...any)
	clock  func() time.Time
	// fetchURL is swappable for tests; %s receives the provider symbol.
	fetchURL string

	secondaryProvider string
	secondaryFetch    ProviderFetcher
	// secondaryProbe checks, once for the account, whether it holds the
	// secondary feed's subscription. secondaryAccess and secondaryCheckedAt
	// keep the last verdict (guarded by mu); secondaryProbeMu lets one
	// refresh check while the others wait for its answer.
	secondaryProbe     SecondaryProbe
	secondaryAccess    SecondaryAccess // +checklocks:mu
	secondaryCheckedAt time.Time       // +checklocks:mu
	secondaryProbeMu   sync.Mutex
	// secondaryRechecking marks a background account check in flight.
	secondaryRechecking bool // +checklocks:mu
	identityFetch       IdentityFetcher
	// authorityRetryNotBefore is an ephemeral publication-failure gate. It
	// prevents a due provider result from being fetched on every snapshot while
	// SQLite is unavailable without publishing or changing a durable deadline.
	authorityRetryNotBefore map[string]time.Time
	// fromFuture counts the symbols that lost an answer at load because it is
	// dated after now.
	fromFuture int
}

// NewCacheCold installs the legacy codec without reading it. Server
// construction runs before the persistence lock, so production uses this and
// leaves legacy reads exclusively to the unpublished cutover importer.
func NewCacheCold(dir string, logf, debugf func(string, ...any)) *Cache {
	c := NewCacheMemory(logf, debugf)
	c.store = &earningsStore{dir: dir}
	return c
}

// NewCacheMemory returns a cache that persists nothing.
func NewCacheMemory(logf, debugf func(string, ...any)) *Cache {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if debugf == nil {
		debugf = func(string, ...any) {}
	}
	return &Cache{
		symbols:                 map[string]SymbolState{},
		events:                  map[string][]Event{},
		inflight:                map[string]bool{},
		client:                  &http.Client{Timeout: FetchTimeout},
		logf:                    logf,
		debugf:                  debugf,
		clock:                   time.Now,
		fetchURL:                "https://api.nasdaq.com/api/analyst/%s/earnings-date",
		authorityRetryNotBefore: map[string]time.Time{},
	}
}

// SecondaryAccess is the account-level verdict on the optional
// secondary feed: whether this account holds the subscription it needs.
type SecondaryAccess string

const (
	SecondaryUnknown     SecondaryAccess = ""
	SecondaryEntitled    SecondaryAccess = "entitled"
	SecondaryNotEntitled SecondaryAccess = "not_entitled"
)

// SecondaryProbe asks whether the account may read the secondary feed. The
// cache asks again when the last answer expires.
type SecondaryProbe func(context.Context) SecondaryAccess

// SetSecondaryEntitlementProbe installs the account check on the secondary
// feed. Without one, the first per-name answer stands in for it.
func (c *Cache) SetSecondaryEntitlementProbe(probe SecondaryProbe) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secondaryProbe = probe
}

// secondaryAccessFor returns the account's verdict on the secondary feed and
// when it was reached. A subscription holds for a day, its absence for an
// hour and an inconclusive check for one contract-resolution retry; past that
// the probe runs once, while
// concurrent refreshes wait for its answer, so a refresh of every held name
// costs one metadata read.
func (c *Cache) secondaryAccessFor(ctx context.Context) (SecondaryAccess, time.Time) {
	c.secondaryProbeMu.Lock()
	defer c.secondaryProbeMu.Unlock()
	c.mu.Lock()
	probe, access, checkedAt, now := c.secondaryProbe, c.secondaryAccess, c.secondaryCheckedAt, c.clock()
	c.mu.Unlock()
	if earningsSecondaryAccessCurrent(access, checkedAt, now) {
		return access, checkedAt
	}
	if probe == nil {
		return SecondaryUnknown, time.Time{}
	}
	access = probe(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secondaryAccess, c.secondaryCheckedAt = access, c.clock()
	return access, c.secondaryCheckedAt
}

func earningsSecondaryAccessCurrent(access SecondaryAccess, checkedAt, now time.Time) bool {
	if checkedAt.IsZero() || now.Before(checkedAt) {
		return false
	}
	ttl := NonRetryableFailureRetry
	switch access {
	case SecondaryUnknown:
		ttl = ContractResolutionRetry
	case SecondaryNotEntitled:
		ttl = secondaryEntitlementRecheck
	}
	return now.Sub(checkedAt) < ttl
}

// noteSecondaryAnswerLocked lets a per-name answer settle the account
// verdict: not entitled closes the feed for every name, and a provider
// answer proves the subscription. Failures leave the verdict as it was.
func (c *Cache) noteSecondaryAnswerLocked(attempt ProviderAttempt) {
	switch {
	case ProviderUnentitled(attempt.Status, attempt.LastFailure):
		c.secondaryAccess, c.secondaryCheckedAt = SecondaryNotEntitled, attempt.CompletedAt
	case attempt.LastFailure == nil:
		c.secondaryAccess, c.secondaryCheckedAt = SecondaryEntitled, attempt.CompletedAt
	}
}

// SetSecondaryProvider installs the approved independent provider. Production
// uses ibkr_wsh; the narrow hook also permits deterministic provider-agreement
// tests without network or Gateway access.
func (c *Cache) SetSecondaryProvider(provider string, fetch ProviderFetcher) error {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider != WSHProvider {
		return fmt.Errorf("unsupported secondary earnings provider %q", provider)
	}
	if fetch == nil {
		return errors.New("secondary earnings provider fetch is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secondaryProvider = provider
	c.secondaryFetch = fetch
	return nil
}

// SetIdentityFetcher installs the broker contract lookup.
func (c *Cache) SetIdentityFetcher(fetch IdentityFetcher) error {
	if fetch == nil {
		return errors.New("earnings identity fetch is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.identityFetch = fetch
	return nil
}

// UseCoreStore replaces any legacy JSON projection loaded by construction
// with the current daemon.db document. Missing state initializes a cold v4
// document. Failure is returned before the authority pointer or in-memory
// projection changes.
func (c *Cache) UseCoreStore(store *corestore.Store) error {
	if c == nil {
		return errors.New("earnings cache: nil cache")
	}
	if store == nil {
		return errors.New("earnings cache: nil corestore")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		c.store = &earningsStore{}
	}
	loaded, fromFuture, err := c.store.useCoreStore(store, c.clock())
	if err != nil {
		return err
	}
	events, err := c.store.loadEvents(context.Background())
	if err != nil {
		return err
	}
	c.symbols, c.fromFuture = loaded, fromFuture
	c.events = events
	c.inflight = map[string]bool{}
	c.authorityRetryNotBefore = map[string]time.Time{}
	return nil
}

// FromFuture is the number of symbols that lost a stored answer when the store
// was attached, because it is dated after the clock.
func (c *Cache) FromFuture() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fromFuture
}

const nasdaqProviderSymbolMaxLen = 32

// nasdaqSymbol maps IBKR symbols to the provider's spelling: broker spaces
// become dots. Only the provider's bounded ASCII symbol grammar may reach the
// request URL or shape an accepted announcement prefix.
func nasdaqSymbol(sym string) string {
	// Only ordinary broker padding is normalized. Keeping every other byte lets
	// the canonical validator reject controls and non-ASCII whitespace instead
	// of silently deleting untrusted input.
	sym = strings.ToUpper(strings.Trim(sym, " "))
	sym = strings.ReplaceAll(sym, " ", ".")
	if !validNasdaqProviderSymbol(sym) {
		return ""
	}
	return sym
}

func validNasdaqProviderSymbol(sym string) bool {
	if len(sym) == 0 || len(sym) > nasdaqProviderSymbolMaxLen {
		return false
	}
	previousWasAlphaNumeric := false
	for i := 0; i < len(sym); i++ {
		char := sym[i]
		isAlphaNumeric := char >= 'A' && char <= 'Z' || char >= '0' && char <= '9'
		if isAlphaNumeric {
			previousWasAlphaNumeric = true
			continue
		}
		if (char != '.' && char != '-') || !previousWasAlphaNumeric || i == len(sym)-1 {
			return false
		}
		previousWasAlphaNumeric = false
	}
	return previousWasAlphaNumeric
}

// Resolution returns sym's aggregate view with no broker identity bound.
func (c *Cache) Resolution(sym string) (ResolutionView, bool) {
	return c.resolutionWithIdentity(sym, 0, "")
}

// ResolutionForIdentity projects broker applicability only when it is bound
// to the caller's current exact stock identity. A changed or missing identity
// invalidates the proof immediately without erasing provider outcomes.
func (c *Cache) ResolutionForIdentity(sym string, conID int, secType string) (ResolutionView, bool) {
	return c.resolutionWithIdentity(sym, conID, secType)
}

func (c *Cache) resolutionWithIdentity(sym string, conID int, secType string) (ResolutionView, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sym = strings.ToUpper(strings.TrimSpace(sym))
	state, ok := c.symbols[sym]
	if !ok {
		return ResolutionView{}, false
	}
	identity := state.Identity
	if !earningsIdentityMatches(identity, conID, secType) {
		identity = nil
	}
	resolved := resolveLiveEarningsState(state.Providers, identity, c.clock())
	view := ResolutionView{Status: resolved.Status, Reason: resolved.Reason, Stale: resolved.Stale}
	if resolved.Entry != nil {
		view.Entry = *resolved.Entry
	}
	applyEarningsEvents(&view, c.events[sym], c.clock())
	view.Providers = projectEarningsProviders(state.Providers)
	view.Identity = projectEarningsIdentity(sym, identity, c.clock())
	return view, true
}

// applyEarningsEvents reads the kept events over a provider resolution that
// found no next date. A future date the provider pulled makes the gap a
// withdrawal, while retaining the latest reported date as context. Without
// a future withdrawal, the latest passed date makes the name reported on
// that date. Any other resolution stands: a next date, a
// conflict, a broken feed or an unsupported security is the louder truth.
func applyEarningsEvents(view *ResolutionView, events []Event, now time.Time) {
	if view.Status != rpc.EarningsStatusNoDatePublished {
		return
	}
	today := CalendarDate(now)
	var reported, withdrawn *Event
	for i := range events {
		ev := &events[i]
		switch {
		case ev.WithdrawnAt != nil:
			if ev.Date > today && (withdrawn == nil || ev.Date > withdrawn.Date) {
				withdrawn = ev
			}
		case ev.Date <= today:
			if reported == nil || ev.Date > reported.Date {
				reported = ev
			}
		}
	}
	if reported != nil {
		view.ReportedOn = reported.Date
	}
	switch {
	case withdrawn != nil:
		view.Reason = ReasonDateWithdrawn
	case reported != nil:
		view.Status, view.Reason = rpc.EarningsStatusReported, ReasonReported
	}
}

// earningsEventRecords derives the event changes one refresh implies: a
// provider publishing a date confirms (or creates) that event and withdraws
// any other open future date it published; a provider answering no date
// withdraws its open future dates. A date on or before today is never
// withdrawn: the vendor rolling over on the day is the print happening, not
// the print being cancelled.
func earningsEventRecords(sym string, completed []earningsCompletedProvider, events []Event, now time.Time) []corestore.EarningsEventRecord {
	today := CalendarDate(now)
	var records []corestore.EarningsEventRecord
	for _, item := range completed {
		attempt := item.attempt
		published := ""
		switch {
		case attempt.Status == rpc.EarningsStatusDate && attempt.Entry != nil:
			published = attempt.Entry.Date
			records = append(records, corestore.EarningsEventRecord{
				Symbol: sym, Date: published, Source: item.provider,
				TimeOfDay: attempt.Entry.TimeOfDay, Estimated: attempt.Entry.Estimated, At: attempt.CompletedAt,
			})
		case attempt.Status == rpc.EarningsStatusNoDatePublished:
		default:
			continue
		}
		for _, ev := range events {
			if ev.Source != item.provider || ev.WithdrawnAt != nil || ev.Date == published || ev.Date <= today {
				continue
			}
			records = append(records, corestore.EarningsEventRecord{Symbol: sym, Date: ev.Date, Source: item.provider, At: attempt.CompletedAt, Withdrawn: true})
		}
	}
	return records
}

// applyEarningsEventRecords returns the symbol's events with the records
// applied, in the store's order (date, then source).
func applyEarningsEventRecords(events []Event, records []corestore.EarningsEventRecord) []Event {
	out := append([]Event(nil), events...)
	for _, r := range records {
		index := -1
		for i, ev := range out {
			if ev.Date == r.Date && ev.Source == r.Source {
				index = i
				break
			}
		}
		switch {
		case r.Withdrawn && index >= 0 && out[index].WithdrawnAt == nil:
			at := r.At
			out[index].WithdrawnAt = &at
		case r.Withdrawn:
		case index >= 0:
			out[index].TimeOfDay, out[index].Estimated, out[index].LastSeen, out[index].WithdrawnAt = r.TimeOfDay, r.Estimated, r.At, nil
		default:
			out = append(out, Event{Date: r.Date, Source: r.Source, TimeOfDay: r.TimeOfDay, Estimated: r.Estimated, FirstSeen: r.At, LastSeen: r.At})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].Source < out[j].Source
	})
	return out
}
