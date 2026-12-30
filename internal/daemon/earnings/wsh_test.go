// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The optional WSH feed is checked once for the account, not per name: it is
// optional, used only with the subscription, and not tried while absent.
// While the account is not entitled no name triggers a WSH request: each
// records the account verdict, Nasdaq is still fetched, and the check repeats
// after a day. An entitled account fetches per name; an inconclusive check
// (gateway down) leaves the per-name path as it was.
func TestEarningsSecondaryFeedIsCheckedOncePerAccount(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sym, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/analyst/"), "/")
		fmt.Fprintf(w, `{"data":{"announcement":"Earnings announcement* for %s: "},"message":null,"status":{"rCode":200}}`, sym)
	}))
	defer srv.Close()

	cache := newStoredCache(t, nil, nil)
	cache.SetFetchURL(srv.URL + "/api/analyst/%s/earnings-date")
	now := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	cache.SetClockForTest(func() time.Time { return now })
	var fetches, probes atomic.Int32
	if err := cache.SetSecondaryProvider(WSHProvider, func(context.Context, string) (ProviderFetchResult, error) {
		fetches.Add(1)
		return TransportFailureResult(rpc.SourceFailureTimeout, rpc.SourceFailureStageWSHEvent, true, now), errors.New("synthetic WSH outcome")
	}); err != nil {
		t.Fatal(err)
	}
	access := secondaryNotEntitled
	cache.SetSecondaryEntitlementProbe(func(context.Context) SecondaryAccess {
		probes.Add(1)
		return access
	})
	refresh := func(syms ...string) {
		for _, sym := range syms {
			cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: sym})
		}
	}
	check := func(step string, wantProbes, wantFetches int32) {
		t.Helper()
		if got := probes.Load(); got != wantProbes {
			t.Fatalf("%s: %d entitlement checks, want %d", step, got, wantProbes)
		}
		if got := fetches.Load(); got != wantFetches {
			t.Fatalf("%s: %d WSH requests, want %d", step, got, wantFetches)
		}
	}

	refresh("SYNTHA", "SYNTHB", "SYNTHC")
	check("not entitled at startup", 1, 0)
	for _, sym := range []string{"SYNTHA", "SYNTHB", "SYNTHC"} {
		state, _ := cache.SymbolStateForTest(sym)
		wsh := state.Providers[WSHProvider].LastAttempt
		if !providerUnentitled(wsh.Status, wsh.LastFailure) {
			t.Fatalf("%s: WSH attempt %+v, want the account's not-entitled verdict", sym, wsh)
		}
		if state.Providers[NasdaqProvider].LastAttempt.Status != rpc.EarningsStatusNoDatePublished {
			t.Fatalf("%s: Nasdaq was not fetched: %+v", sym, state.Providers[NasdaqProvider])
		}
		if state.Resolution.Status != rpc.EarningsStatusNoDatePublished {
			t.Fatalf("%s: an unentitled feed must not hold back Nasdaq's definitive answer: %+v", sym, state.Resolution)
		}
	}

	now = now.Add(nonRetryableFailureRetry + time.Hour)
	refresh("SYNTHA", "SYNTHB")
	check("the next day re-checks once", 2, 0)

	access = secondaryEntitled
	now = now.Add(nonRetryableFailureRetry + time.Hour)
	refresh("SYNTHA", "SYNTHB")
	check("a subscription added since fetches per name", 3, 2)

	access = SecondaryUnknown
	now = now.Add(nonRetryableFailureRetry + time.Hour)
	refresh("SYNTHC")
	check("an inconclusive check keeps the per-name path", 4, 3)
}

// The account check is one WSH metadata read: no entitlement is a definitive
// no, a metadata answer is a yes, and anything else (no gateway, a timeout,
// an old protocol) is inconclusive.
func TestProbeWSHEntitlementMapsTheMetadataAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		client wshEntitlementClient
		want   SecondaryAccess
	}{
		"no gateway":   {nil, SecondaryUnknown},
		"entitled":     {wshEntitlementAnswer{}, secondaryEntitled},
		"not entitled": {wshEntitlementAnswer{err: &ibkrlib.WSHError{Kind: ibkrlib.WSHErrorEntitlementRequired, Operation: "metadata"}}, secondaryNotEntitled},
		"timeout":      {wshEntitlementAnswer{err: &ibkrlib.WSHError{Kind: ibkrlib.WSHErrorTimeout, Operation: "metadata"}}, SecondaryUnknown},
		"transport":    {wshEntitlementAnswer{err: errors.New("synthetic")}, SecondaryUnknown},
	} {
		if got := ProbeWSHAccess(t.Context(), tc.client); got != tc.want {
			t.Fatalf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

type wshEntitlementAnswer struct{ err error }

func (a wshEntitlementAnswer) ProbeWSHEntitlement(context.Context) error { return a.err }

type wshContractClient struct {
	payload string
	err     error
	detail  *ibkrlib.ContractDetailsLite
}

func (c wshContractClient) FetchWSHEarnings(context.Context, string) (string, error) {
	return c.payload, c.err
}

func (c wshContractClient) ResolveWSHStockIdentity(context.Context, string, int) (*ibkrlib.ContractDetailsLite, error) {
	return c.detail, c.err
}

func TestWSHProviderAndIdentityContracts(t *testing.T) {
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	for _, payload := range []string{
		`[{"event_type":"wshe_ed","data":{"earnings_date":"20260810","time_of_day":"AFTER MARKET"}}]`,
		`{"events":[{"event_code":"wsh_ed","date":"2026-08-10","time":"AMC"}]}`,
	} {
		got, err := parseWSHEarningsPayload([]byte(payload), now)
		if err != nil || got.Status != rpc.EarningsStatusDate || got.Entry.Date != "2026-08-10" || got.Entry.TimeOfDay != "amc" {
			t.Fatalf("valid WSH payload result = %+v, err=%v", got, err)
		}
	}
	for _, payload := range []string{
		`[] {}`,
		`{"data":[]}`,
		`[{"earnings_date":"20260810","date":"2026-08-11"}]`,
	} {
		got, err := parseWSHEarningsPayload([]byte(payload), now)
		if !errors.Is(err, errWSHEarningsPayloadInvalid) || got.Status != rpc.EarningsStatusFormatChange || got.Failure == nil || got.Failure.Retryable {
			t.Fatalf("invalid WSH payload result = %+v, err=%v", got, err)
		}
	}

	for _, tc := range []struct {
		err       error
		status    string
		code      string
		stage     string
		retryable bool
	}{
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorEntitlementRequired, Operation: "event_data"}, rpc.EarningsStatusTransportFailure, rpc.SourceFailureNotEntitled, rpc.SourceFailureStageWSHEvent, false},
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorMalformedResponse, Operation: "event_data"}, rpc.EarningsStatusFormatChange, rpc.SourceFailureInvalidPayload, rpc.SourceFailureStageWSHDecode, false},
		{context.DeadlineExceeded, rpc.EarningsStatusTransportFailure, rpc.SourceFailureTimeout, rpc.SourceFailureStageWSHEvent, true},
		// The broker refused the event request: its answer, not a lost one.
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorProviderFailure, Operation: "event_data", Code: 10283}, rpc.EarningsStatusTransportFailure, rpc.SourceFailureProtocolRejected, rpc.SourceFailureStageWSHEvent, true},
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorProviderFailure, Operation: "event_data"}, rpc.EarningsStatusTransportFailure, rpc.SourceFailureTransportFailed, rpc.SourceFailureStageWSHEvent, true},
		{&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorProviderFailure, Operation: "metadata", Code: 10279}, rpc.EarningsStatusTransportFailure, rpc.SourceFailureTransportFailed, rpc.SourceFailureStageWSHMetadata, true},
	} {
		got := classifyWSHEarningsError(tc.err, now)
		if got.Status != tc.status || got.Failure == nil || got.Failure.Code != tc.code || got.Failure.Stage != tc.stage || got.Failure.Retryable != tc.retryable {
			t.Fatalf("WSH error %v classified as %+v", tc.err, got)
		}
	}

	for _, tc := range []struct {
		detail  *ibkrlib.ContractDetailsLite
		outcome string
		fails   bool
	}{
		{&ibkrlib.ContractDetailsLite{ConID: 42, SecType: "STK", StockType: "COMMON"}, identityIssuer, false},
		{&ibkrlib.ContractDetailsLite{ConID: 42, SecType: "STK", StockType: "ETF"}, identityNotApplicable, false},
		{&ibkrlib.ContractDetailsLite{ConID: 43, SecType: "STK", StockType: "COMMON"}, identityUnknown, true},
	} {
		got, err := FetchWSHIdentity(t.Context(), "SYNTH", 42, now, wshContractClient{detail: tc.detail})
		if got.Outcome != tc.outcome || (err != nil) != tc.fails || (got.Failure != nil) != tc.fails {
			t.Fatalf("WSH identity %+v result = %+v, err=%v", tc.detail, got, err)
		}
	}

	got, err := FetchWSH(t.Context(), "SYNTH", now, wshContractClient{payload: `[{"earnings_date":"20260810"}]`}, nil)
	if err != nil || got.Status != rpc.EarningsStatusDate {
		t.Fatalf("WSH provider result = %+v, err=%v", got, err)
	}
}

// The outcome line names why a provider failed: for WSH the failure kind and
// the broker's own numeric code, which the shared code folds away. It carries
// no broker prose, and a failure without a broker code prints none.
func TestEarningsOutcomeLineNamesTheWSHFailure(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"announcement":"Earnings announcement* for SYNTH: "},"message":null,"status":{"rCode":200}}`)
	}))
	defer srv.Close()
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"broker rejection": {&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorProviderFailure, Operation: "event_data", Code: 10283}, " cause=provider_failure broker_code=10283"},
		"no gateway":       {&ibkrlib.WSHError{Kind: ibkrlib.WSHErrorTransport, Operation: "metadata"}, " cause=transport_failure"},
		"deadline":         {context.DeadlineExceeded, " cause=timeout"},
		"unclassified":     {errors.New("synthetic broker prose"), " cause=other"},
	} {
		t.Run(name, func(t *testing.T) {
			var lines []string
			cache := newStoredCache(t, func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }, nil)
			cache.SetFetchURL(srv.URL + "/api/analyst/%s/earnings-date")
			if err := cache.SetSecondaryProvider(WSHProvider, func(ctx context.Context, sym string) (ProviderFetchResult, error) {
				return FetchWSH(ctx, sym, cache.clock(), wshContractClient{err: tc.err}, nil)
			}); err != nil {
				t.Fatal(err)
			}
			cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "SYNTH"})
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "earnings provider ibkr_wsh outcome symbol=SYNTH ") || !strings.HasSuffix(lines[0], tc.want) {
				t.Fatalf("log = %q, want one WSH outcome line ending %q", lines, tc.want)
			}
		})
	}
}

// An empty answer and one that lists only past events settle on the same
// status, so each answer logs the counts that tell them apart. The line names
// no symbol, date or event content, and counting never changes the verdict.
func TestEachWSHAnswerLogsItsCountsAndNoContent(t *testing.T) {
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		payload, status, counts string
	}{
		"empty": {`[]`, rpc.EarningsStatusNoDatePublished,
			"readable=true events=0 earnings=0 other_type=0 untyped=0 unparsed=0 past=0 upcoming=0 confirmed=0 projected=0 unstated=0"},
		"only past": {`{"events":[{"event_type":"wshe_ed","data":{"earnings_date":"20260508"}},{"event_type":"wshe_ed","data":{"earnings_date":"20260206"}}]}`, rpc.EarningsStatusNoDatePublished,
			"readable=true events=2 earnings=2 other_type=0 untyped=0 unparsed=0 past=2 upcoming=0 confirmed=0 projected=0 unstated=0"},
		"upcoming": {`[{"event_type":"wshe_ed","data":{"earnings_date":"20260810","wshe_earnings_date_status":"CONFIRMED"}},
			{"event_type":"wshe_ed","data":{"earnings_date":"20261109","wshe_earnings_date_status":"UNCONFIRMED"}},
			{"event_type":"wshe_ed","data":{"earnings_date":"20270208","wshe_earnings_date_status":"INFERRED"}},
			{"date":"20270510"}]`, rpc.EarningsStatusDate,
			"readable=true events=4 earnings=3 other_type=0 untyped=1 unparsed=0 past=0 upcoming=4 confirmed=1 projected=2 unstated=1"},
		"unreadable events": {`[7,{"event_type":"wshe_bod","date":"20260810"},{"event_type":"wshe_ed","date":"Aug 10"},{"event_type":"wshe_ed","date":"20260810"}]`, rpc.EarningsStatusFormatChange,
			"readable=true events=4 earnings=2 other_type=1 untyped=0 unparsed=2 past=0 upcoming=1 confirmed=0 projected=0 unstated=1"},
		"unknown envelope": {`{"data":[{"earnings_date":"20260810"}]}`, rpc.EarningsStatusFormatChange,
			"readable=false events=0 earnings=0 other_type=0 untyped=0 unparsed=0 past=0 upcoming=0 confirmed=0 projected=0 unstated=0"},
	} {
		t.Run(name, func(t *testing.T) {
			var lines []string
			logf := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
			got, _ := FetchWSH(t.Context(), "SYNTH", now, wshContractClient{payload: tc.payload}, logf)
			if got.Status != tc.status {
				t.Fatalf("status = %s, want %s", got.Status, tc.status)
			}
			// The exact line: anything more could be event content.
			if want := "earnings provider ibkr_wsh answer status=" + tc.status + " " + tc.counts; len(lines) != 1 || lines[0] != want {
				t.Fatalf("log = %q\nwant one line %q", lines, want)
			}
		})
	}
	FetchWSH(t.Context(), "SYNTH", now, wshContractClient{err: errors.New("synthetic")}, func(string, ...any) {
		t.Error("a request without an answer logged an answer")
	})
}

// WSH is asked twice a day. A date holds for a day, so one unanswered request
// in between costs nothing: the date stays current until it is a day old. An
// older build stored a day's wait after an answer; that wait is cut short too.
func TestWSHIsAskedTwiceADayAndADateHoldsForADay(t *testing.T) {
	start := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	date := ProviderFetchResult{Status: rpc.EarningsStatusDate, Entry: Entry{Date: "2027-02-04", TimeOfDay: "amc"}}
	none := ProviderFetchResult{Status: rpc.EarningsStatusNoDatePublished}
	setup := func(t *testing.T, answer *ProviderFetchResult) (*Cache, *time.Time, *int) {
		var refuse atomic.Bool
		var nasdaq atomic.Int32
		refuse.Store(true)
		cache := newStoredCache(t, nil, nil)
		cache.fetchURL = refusingEarningsServer(t, &refuse, &nasdaq).URL + "/%s"
		now, asked := start, 0
		cache.clock = func() time.Time { return now }
		if err := cache.SetSecondaryProvider(WSHProvider, func(context.Context, string) (ProviderFetchResult, error) {
			asked++
			return *answer, nil
		}); err != nil {
			t.Fatal(err)
		}
		cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "SYNTH"})
		if asked != 1 {
			t.Fatalf("first refresh asked WSH %d times", asked)
		}
		return cache, &now, &asked
	}

	for name, first := range map[string]ProviderFetchResult{"date": date, "no date": none} {
		for stored, wait := range map[string]time.Duration{"this build": 0, "a day's stored wait": FreshWindow} {
			t.Run(name+"/"+stored, func(t *testing.T) {
				cache, now, asked := setup(t, &first)
				if wait > 0 {
					state := cache.symbols["SYNTH"].Providers[WSHProvider]
					state.LastAttempt.NextAttempt = new(start.Add(wait))
					cache.symbols["SYNTH"].Providers[WSHProvider] = state
				}
				*now = start.Add(12*time.Hour - time.Minute)
				cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "SYNTH"})
				if *asked != 1 {
					t.Fatalf("asked %d times before 12 hours, want 1", *asked)
				}
				*now = start.Add(12 * time.Hour)
				cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "SYNTH"})
				if *asked != 2 {
					t.Fatalf("asked %d times at 12 hours, want 2", *asked)
				}
			})
		}
	}

	t.Run("one unanswered request", func(t *testing.T) {
		answer := date
		cache, now, asked := setup(t, &answer)
		answer = TransportFailureResult(rpc.SourceFailureTimeout, rpc.SourceFailureStageWSHEvent, true, start)
		*now = start.Add(12 * time.Hour)
		cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "SYNTH"})
		if *asked != 2 {
			t.Fatalf("asked %d times, want 2", *asked)
		}
		for _, tc := range []struct {
			age   time.Duration
			stale bool
		}{{12 * time.Hour, false}, {FreshWindow, false}, {FreshWindow + time.Minute, true}} {
			*now = start.Add(tc.age)
			view, ok := cache.ResolutionForIdentity("SYNTH", 0, "")
			if !ok || view.Status != rpc.EarningsStatusDate || view.Entry.Date != "2027-02-04" || view.Stale != tc.stale {
				t.Errorf("%s after the answer: %+v, want the date with stale=%t", tc.age, view, tc.stale)
			}
		}
	})
}
