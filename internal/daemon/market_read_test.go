// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// All prices and volumes here are invented. The dates only select official
// US sessions from the embedded calendar.

type readMarket struct {
	t        *testing.T
	sessions []marketcal.Session
	session  marketcal.Session
	prior    marketcal.Session
	priors   []marketcal.Session
	src      marketReadSources
}

// newReadMarket sets up a regular session (2026-09-23) whose prior session
// ranged 90 to 100 and closed at 95.
func newReadMarket(t *testing.T) *readMarket {
	t.Helper()
	sessions, err := markettape.ArchiveCalendar(time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC), 50)
	if err != nil {
		t.Fatal(err)
	}
	m := &readMarket{t: t, sessions: sessions}
	for i, s := range sessions {
		if s.Date == "2026-09-23" {
			m.session, m.prior, m.priors = s, sessions[i-1], sessions[:i]
		}
	}
	if m.session.Date == "" {
		t.Fatal("fixture session missing from the calendar")
	}
	priorDay, _ := time.Parse(time.DateOnly, m.prior.Date)
	m.src.SPXDaily = &rpc.MarketHistoryResult{Contract: marketReadSPX, Interval: "1 day", RegularHoursOnly: true,
		Points: []rpc.MarketHistoryPoint{{At: priorDay, Value: 95, Open: new(92.0), High: new(100.0), Low: new(90.0)}}}
	return m
}

// at is the end of the session's nth bar (1-based) plus a minute.
func (m *readMarket) at(bars int) time.Time {
	return m.session.Open.Add(time.Duration(bars)*markettape.ReadBar + time.Minute)
}

func intraday(symbol string, fetched time.Time, points []rpc.MarketHistoryPoint) *rpc.MarketHistoryResult {
	return &rpc.MarketHistoryResult{Contract: rpc.ContractParams{Symbol: symbol}, Interval: "5 mins", AsOf: fetched, Points: points}
}

// index sets the session's SPX five-minute closes, fetched at fetched.
func (m *readMarket) index(fetched time.Time, closes ...float64) {
	var points []rpc.MarketHistoryPoint
	for i, c := range closes {
		points = append(points, rpc.MarketHistoryPoint{At: m.session.Open.Add(time.Duration(i) * markettape.ReadBar), Value: c})
	}
	m.src.SPXIntraday = intraday("SPX", fetched, points)
}

// volume records priorSessions sessions of `usual` shares per bucket and the
// session's own buckets.
func (m *readMarket) volume(fetched time.Time, priorSessions int, usual int64, today ...int64) {
	var points []rpc.MarketHistoryPoint
	for _, prior := range m.priors[len(m.priors)-priorSessions:] {
		for i := range 78 {
			points = append(points, rpc.MarketHistoryPoint{At: prior.Open.Add(time.Duration(i) * markettape.ReadBar), Value: 500, Volume: new(usual)})
		}
	}
	for i, v := range today {
		points = append(points, rpc.MarketHistoryPoint{At: m.session.Open.Add(time.Duration(i) * markettape.ReadBar), Value: 500, Volume: new(v)})
	}
	m.src.SPYIntraday = intraday("SPY", fetched, points)
}

func (m *readMarket) vix(fetched time.Time, prior float64, closes ...float64) {
	var points []rpc.MarketHistoryPoint
	for i, c := range closes {
		points = append(points, rpc.MarketHistoryPoint{At: m.session.Open.Add(time.Duration(i) * markettape.ReadBar), Value: c})
	}
	m.src.VIXIntraday = intraday("VIX", fetched, points)
	m.src.VIXQuote = &broker.BriefQuote{Close: prior}
}

// leader adds a company whose prior session closed at 100 with a low of 98.
func (m *readMarket) leader(symbol string, open, last *float64) {
	priorDay, _ := time.Parse(time.DateOnly, m.prior.Date)
	q := &broker.BriefQuote{Close: 100}
	if open != nil {
		q.Open = *open
	}
	if last != nil {
		q.Last = *last
	}
	m.src.Leaders = append(m.src.Leaders, marketReadLeaderSource{Symbol: symbol, Quote: q,
		Daily: &rpc.MarketHistoryResult{Contract: rpc.ContractParams{Symbol: symbol}, Interval: "1 day", RegularHoursOnly: true, Points: []rpc.MarketHistoryPoint{{At: priorDay, Value: 100, Low: new(98.0)}}}})
}

func (m *readMarket) read(now time.Time) *rpc.MarketReadResult {
	m.t.Helper()
	out, err := assembleMarketRead(now, m.sessions, m.src)
	if err != nil {
		m.t.Fatal(err)
	}
	return out
}

func tagOf(r *rpc.MarketReadResult, scope string) *rpc.MarketReadTag {
	for i := range r.Tags {
		if r.Tags[i].Scope == scope {
			return &r.Tags[i]
		}
	}
	return nil
}

func codeOf(r *rpc.MarketReadResult, scope string) string {
	if tag := tagOf(r, scope); tag != nil {
		return tag.Code
	}
	return ""
}

func TestMarketReadIndexLevelHoldsOnlyOnTwoCompletedCloses(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(3)
	m.index(now, 95, 99, 101) // one close above the prior high
	if got := codeOf(m.read(now), "index"); got != "testing_prior_high" {
		t.Fatalf("one close above the prior high: %q, want testing_prior_high (not yet held)", got)
	}
	now = m.at(4)
	m.index(now, 95, 99, 101, 102)
	r := m.read(now)
	tag := tagOf(r, "index")
	if tag == nil || tag.Code != "above_prior_high" || tag.Tone != "neutral" {
		t.Fatalf("two closes above with no volume: %+v", tag)
	}
	if want := m.session.Open.Add(4 * markettape.ReadBar); !tag.Since.Equal(want) {
		t.Errorf("since %s, want the close of the second bar above, %s", tag.Since, want)
	}
	if tag.Evidence["prior_high"] != 100 || tag.Evidence["close"] != 102 {
		t.Errorf("evidence: %v", tag.Evidence)
	}
	// A dip back inside breaks the hold at once.
	m.index(m.at(5), 95, 99, 101, 102, 99.5)
	if got := codeOf(m.read(m.at(5)), "index"); got != "inside_prior_range" {
		t.Errorf("back inside the range: %q", got)
	}
	// A bar still forming when the series was read draws no tag.
	m.index(m.at(4).Add(-2*time.Minute), 95, 99, 101, 102)
	if r := m.read(m.at(4)); len(r.Index.Bars) != 3 || codeOf(r, "index") != "testing_prior_high" {
		t.Errorf("forming bar counted: %d bars, %q", len(r.Index.Bars), codeOf(r, "index"))
	}
	m.index(m.at(4), 95, 89, 88, 87)
	if got := tagOf(m.read(m.at(4)), "index"); got == nil || got.Code != "bounce_failed" || got.Tone != "negative" {
		t.Errorf("held below the prior low: %+v", got)
	}
}

func TestMarketReadBreakoutReadsVolumeAgainstTheSameTimeOfDay(t *testing.T) {
	for _, tc := range []struct {
		today int64
		code  string
		tone  string
	}{{130, "continuation", "positive"}, {70, "breakout_thin_volume", "caution"}, {100, "above_prior_high", "neutral"}} {
		m := newReadMarket(t)
		now := m.at(3)
		m.index(now, 101, 102, 103)
		m.volume(now, 3, 100, tc.today, tc.today, tc.today)
		r := m.read(now)
		if tag := tagOf(r, "index"); tag == nil || tag.Code != tc.code || tag.Tone != tc.tone {
			t.Errorf("today %d per bucket against 100: %+v, want %s", tc.today, tag, tc.code)
		}
		v := r.Index.Volume
		if v == nil || v.Relative == nil || v.BaselineSessions != 3 || v.Cumulative != 3*tc.today || *v.BaselineCumulative != 300 {
			t.Errorf("volume: %+v", v)
		}
	}
}

func TestMarketReadVolumeBaselineNeedsThreePriorSessions(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(3)
	m.index(now, 101, 102, 103)
	m.volume(now, 2, 100, 150, 150, 150)
	r := m.read(now)
	v := r.Index.Volume
	if v == nil || v.Relative != nil || v.BaselineCumulative != nil || v.RelativeUnavailable == "" || v.BaselineSessions != 2 {
		t.Fatalf("two prior sessions: %+v", v)
	}
	if got := codeOf(r, "index"); got != "above_prior_high" {
		t.Errorf("breakout without a baseline: %q, want above_prior_high", got)
	}
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), `"relative":`) || !strings.Contains(string(raw), `"relative_unavailable":`) {
		t.Errorf("missing relative volume must be absent with a reason: %s", raw)
	}
}

func TestMarketReadVolumeTagsHoldOverTwoBars(t *testing.T) {
	rising := []float64{95, 95.5, 96, 96.5, 97, 97.5, 98, 98.5, 99}
	falling := []float64{99, 98.5, 98, 97.5, 97, 96.5, 96, 95.5, 95}
	for _, tc := range []struct {
		name    string
		closes  []float64
		volumes []int64
		code    string
	}{
		{"rally on light volume", rising, []int64{100, 100, 50, 50, 50, 50, 50, 50, 50}, "rally_fading"},
		{"sell-off on heavy volume", falling, []int64{100, 100, 150, 150, 150, 150, 150, 150, 150}, "selling_on_volume"},
		{"rally on usual volume", rising, []int64{100, 100, 100, 100, 100, 100, 100, 100, 100}, ""},
	} {
		m := newReadMarket(t)
		now := m.at(len(tc.closes))
		m.index(now, tc.closes...)
		m.volume(now, 4, 100, tc.volumes...)
		r := m.read(now)
		tag := tagOf(r, "volume")
		if got := codeOf(r, "volume"); got != tc.code {
			t.Errorf("%s: volume tag %q, want %q", tc.name, got, tc.code)
			continue
		}
		if tag != nil && tag.Evidence["window_ratio"] == 0 {
			t.Errorf("%s: no window evidence: %v", tc.name, tag.Evidence)
		}
	}
	// The first bar the condition is met on is not enough.
	m := newReadMarket(t)
	now := m.at(8)
	m.index(now, rising[:8]...)
	m.volume(now, 4, 100, 100, 100, 100, 100, 100, 100, 100, 10)
	if got := codeOf(m.read(now), "volume"); got != "" {
		t.Errorf("one bar's light volume: %q", got)
	}
}

func TestMarketReadVIXTags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prior  float64
		closes []float64
		code   string
	}{
		{"falling through the line", 26, []float64{24, 23.5}, "fear_easing"},
		{"a fall as large as a rising day", 20, []float64{18.8, 18.5}, "fear_easing"},
		{"a calm day drifting lower", 14, []float64{13.9, 13.86}, ""},
		{"a small fall under the line", 20, []float64{19.5, 19.4}, ""},
		{"below the line but up", 20, []float64{21, 20.5}, ""},
		{"above the line", 26, []float64{26.5, 26.8}, "stress_elevated"},
		{"above the line and up 5%", 25, []float64{26.5, 26.8}, "stress_rising"},
		{"one close above", 24, []float64{24.5, 25.5}, ""},
	} {
		m := newReadMarket(t)
		now := m.at(len(tc.closes))
		m.vix(now, tc.prior, tc.closes...)
		if got := codeOf(m.read(now), "vix"); got != tc.code {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.code)
		}
	}
}

func TestMarketReadLeaderStates(t *testing.T) {
	for _, tc := range []struct {
		open, last float64
		state      string
	}{
		{102, 101.5, rpc.LeaderHoldsGapUp},
		{102, 100.5, rpc.LeaderHoldsGapUp}, // between half the gap and the prior close
		{102, 100, rpc.LeaderGapUpFilled},
		{102, 97, rpc.LeaderBelowPriorLow},
		{100.1, 99, rpc.LeaderNoGap},
		{100.1, 97.5, rpc.LeaderBelowPriorLow}, // the prior low wins over no gap
		{99, 98.8, rpc.LeaderHoldsGapDown},
		{99, 100, rpc.LeaderGapDownReclaimed},
		{99, 99.7, rpc.LeaderHoldsGapDown},
	} {
		row := rpc.MarketReadLeader{PriorClose: new(100.0), PriorLow: new(98.0), Open: new(tc.open), Last: new(tc.last)}
		markettape.ReadLeaderState(&row)
		if row.State != tc.state || row.StateUnavailable != "" {
			t.Errorf("open %v last %v: %q (%s), want %q", tc.open, tc.last, row.State, row.StateUnavailable, tc.state)
		}
	}
}

// A company under the prior session's low is under it whatever it opened
// at: the state needs the last price and that low, never the open. Six of
// ten leaders once had no opening price and read as unjudged while they
// traded under their lows, and the count said "4 of 4".
func TestMarketReadLeaderBelowPriorLowNeedsNoOpen(t *testing.T) {
	row := rpc.MarketReadLeader{PriorClose: new(100.0), PriorLow: new(98.0), Last: new(97.0),
		StateUnavailable: "session open not quoted and no intraday bar retained"}
	markettape.ReadLeaderState(&row)
	if row.State != rpc.LeaderBelowPriorLow || row.StateUnavailable != "" || row.GapPct != nil {
		t.Fatalf("state %q (%s), gap %v; want below the prior low with no gap measured", row.State, row.StateUnavailable, row.GapPct)
	}
	// It counts under the low and, with no gap measured, in no gap count.
	if stated, below := markettape.ReadLeaderBelowPriorLow([]rpc.MarketReadLeader{row}); stated != 1 || below != 1 {
		t.Fatalf("stated %d below %d", stated, below)
	}
	if down, holding, _ := markettape.ReadLeaderDownCounts([]rpc.MarketReadLeader{row}); down != 0 || holding != 0 {
		t.Fatalf("an unmeasured gap was counted: down %d holding %d", down, holding)
	}
	// Above the low the open is still needed, and the reason stays.
	held := rpc.MarketReadLeader{PriorClose: new(100.0), PriorLow: new(98.0), Last: new(99.0),
		StateUnavailable: "session open not quoted and no intraday bar retained"}
	markettape.ReadLeaderState(&held)
	if held.State != "" || held.StateUnavailable == "" {
		t.Fatalf("a gap state without an open: %q (%s)", held.State, held.StateUnavailable)
	}
}

// The same through the assembled read of an open session: a leader with no
// opening price under its low is counted, and the read's tags are built.
func TestMarketReadAssemblesALeaderBelowItsLowWithoutAnOpen(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(3)
	m.index(now, 99, 98, 97)
	m.leader("AAA", nil, new(97.0))
	m.leader("BBB", new(99.0), new(97.5))
	m.leader("CCC", nil, new(99.5))
	out := m.read(now)
	states := map[string]string{}
	for _, row := range out.Leaders.Rows {
		states[row.Symbol] = row.State + "|" + row.StateUnavailable
	}
	if states["AAA"] != rpc.LeaderBelowPriorLow+"|" || states["BBB"] != rpc.LeaderBelowPriorLow+"|" || !strings.HasPrefix(states["CCC"], "|session open") {
		t.Fatalf("states %v", states)
	}
	if out.Leaders.BelowPriorLow != 2 || out.Leaders.GappedDown != 1 {
		t.Fatalf("below %d, gapped down %d; want 2 and 1", out.Leaders.BelowPriorLow, out.Leaders.GappedDown)
	}
}

func TestMarketReadLeadersTagCountsGapsThatHold(t *testing.T) {
	open, holds, fills := new(102.0), new(101.8), new(99.5)
	m := newReadMarket(t)
	now := m.at(3)
	m.leader("AAA", open, holds)
	m.leader("BBB", open, holds)
	m.leader("CCC", open, holds)
	m.leader("DDD", nil, holds) // no open: no state, not counted
	r := m.read(now)
	if tag := tagOf(r, "leaders"); tag == nil || tag.Code != "leaders_hold" || !tag.Since.IsZero() || tag.SinceUnavailable == "" {
		t.Fatalf("three of three hold: %+v", tag)
	}
	if r.Leaders.GappedUp != 3 || r.Leaders.HoldingGapUp != 3 {
		t.Errorf("counts %d/%d", r.Leaders.HoldingGapUp, r.Leaders.GappedUp)
	}
	missing := r.Leaders.Rows[3]
	if missing.State != "" || missing.StateUnavailable == "" || missing.GapPct != nil {
		t.Errorf("leader without an open: %+v", missing)
	}

	m = newReadMarket(t)
	m.leader("AAA", open, holds)
	m.leader("BBB", open, fills)
	m.leader("CCC", open, new(97.0)) // below its prior low, still a gap-up name
	if got := codeOf(m.read(now), "leaders"); got != "leaders_fading" {
		t.Errorf("one of three holds: %q, want leaders_fading", got)
	}

	m = newReadMarket(t)
	m.leader("AAA", open, holds)
	m.leader("BBB", open, holds)
	if got := codeOf(m.read(now), "leaders"); got != "" {
		t.Errorf("two gapped up: %q, want no tag", got)
	}
}

func TestMarketReadBeforeTheOpenDrawsNoTags(t *testing.T) {
	m := newReadMarket(t)
	open := m.session.Open
	m.index(open.Add(-time.Hour), 101, 102, 103)
	m.vix(open.Add(-time.Hour), 22, 21, 20)
	m.leader("AAA", new(102.0), new(101.8))
	pre := m.read(open.Add(-time.Hour))
	if pre.Session.State != rpc.MarketReadPre || pre.Session.Date != m.session.Date || len(pre.Tags) != 0 || len(pre.TagEvents) != 0 {
		t.Fatalf("before the open: %+v, tags %+v", pre.Session, pre.Tags)
	}
	if row := pre.Leaders.Rows[0]; row.Open != nil || row.State != "" || row.StateUnavailable == "" {
		t.Errorf("a leader before the open: %+v", row)
	}
	if pre.Index.Prior == nil || pre.Index.Prior.Date != m.prior.Date {
		t.Errorf("before the open the prior session is still the last one: %+v", pre.Index.Prior)
	}

	// A Saturday reads the Friday session, closed.
	saturday := time.Date(2026, 9, 26, 15, 0, 0, 0, time.UTC)
	m.index(saturday, 101, 102, 103)
	closed := m.read(saturday)
	if closed.Session.State != rpc.MarketReadClosed || closed.Session.Date != "2026-09-25" || len(closed.Tags) != 0 || len(closed.TagEvents) != 0 {
		t.Fatalf("weekend without Friday's bars: %+v, tags %+v", closed.Session, closed.Tags)
	}
	if closed.Index.Prior != nil || closed.Index.PriorUnavailable == "" {
		t.Errorf("Friday's prior session has no bar in the fixture, yet: %+v", closed.Index.Prior)
	}
}

// Late bars are served, marked stale with when they were read, so a chart
// keeps its line; no tag is drawn from them, and the events they show end at
// the last bar served.
func TestMarketReadStaleBarsAreServedButDrawNoTags(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(10)
	m.index(m.at(4), 95, 99, 101, 102)
	m.volume(m.at(4), 3, 1000, 1500, 1500, 1500, 1500)
	m.vix(m.at(4), 30, 31, 32, 33, 34)
	r := m.read(now)
	if len(r.Index.Bars) != 4 || !r.Index.BarsStale || r.Index.BarsStaleReason == "" || !r.Index.BarsAsOf.Equal(m.at(4)) || r.Index.BarsUnavailable != "" {
		t.Fatalf("stale index bars: %+v", r.Index)
	}
	if strings.Contains(r.Index.BarsStaleReason, "T") && strings.Contains(r.Index.BarsStaleReason, ":") {
		t.Errorf("reason embeds a timestamp: %q", r.Index.BarsStaleReason)
	}
	if r.Index.Volume == nil || !r.Index.Volume.BarsStale || !r.Index.Volume.BarsAsOf.Equal(m.at(4)) || r.Index.Volume.BarsStaleReason == "" {
		t.Fatalf("stale volume: %+v (%s)", r.Index.Volume, r.Index.VolumeUnavailable)
	}
	if len(r.VIX.Bars) != 4 || !r.VIX.BarsStale || !r.VIX.BarsAsOf.Equal(m.at(4)) || r.VIX.BarsStaleReason == "" {
		t.Fatalf("stale vix bars: %+v", r.VIX)
	}
	for _, scope := range []string{"index", "volume", "vix"} {
		if code := codeOf(r, scope); code != "" {
			t.Errorf("%s tag %q drawn from stale bars", scope, code)
		}
	}
	last := m.session.Open.Add(4 * markettape.ReadBar)
	for _, e := range r.TagEvents {
		if e.From.After(last) || e.To.After(last) {
			t.Errorf("event past the last bar served: %+v", e)
		}
	}
	// Fresh bars are not marked.
	r = m.read(m.at(4))
	if r.Index.BarsStale || r.VIX.BarsStale || r.Index.Volume.BarsStale || r.Index.BarsStaleReason != "" || !r.Index.BarsAsOf.Equal(m.at(4)) {
		t.Fatalf("fresh bars marked stale: %+v", r.Index)
	}
}

func TestMarketReadMissingSourcesAreAbsentWithAReason(t *testing.T) {
	m := newReadMarket(t)
	m.src.SPXDaily = nil
	r := m.read(m.at(3))
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	index := doc["index"].(map[string]any)
	for _, key := range []string{"prior", "last", "position", "volume"} {
		if _, present := index[key]; present {
			t.Errorf("index.%s present without data: %s", key, raw)
		}
		if reason, _ := index[key+"_unavailable"].(string); reason == "" {
			t.Errorf("index.%s has no reason", key)
		}
	}
	vix := doc["vix"].(map[string]any)
	for _, key := range []string{"last", "prior_close", "change_pct"} {
		if _, present := vix[key]; present {
			t.Errorf("vix.%s present without data", key)
		}
	}
	if th := doc["thresholds"].(map[string]any); th["heuristic"] != true || th["vix_line"] != 25.0 {
		t.Errorf("thresholds: %v", th)
	}
}

// Callers within the cache window share one read; a caller after it gets a
// new one. Without a broker every input is missing, and the read says so.
func TestMarketReadAnswersPollersFromOneRead(t *testing.T) {
	now := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	s := &Server{now: func() time.Time { return now }}
	first, err := s.handleMarketRead(t.Context(), &rpc.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Session.State != rpc.MarketReadOpen || first.Index.PriorUnavailable == "" || len(first.Tags) != 0 {
		t.Fatalf("read without a broker: %+v", first)
	}
	now = now.Add(marketReadCacheFor - time.Second)
	if again, err := s.handleMarketRead(t.Context(), &rpc.Request{}); err != nil || again != first {
		t.Fatalf("a caller inside the window started another read: %v", err)
	}
	now = now.Add(2 * time.Second)
	if later, err := s.handleMarketRead(t.Context(), &rpc.Request{}); err != nil || later == first || !later.AsOf.Equal(now) {
		t.Fatalf("a caller after the window got the old read: %v", err)
	}
	if _, err := s.handleMarketRead(t.Context(), &rpc.Request{Params: []byte(`{"symbol":"SPY"}`)}); err == nil {
		t.Error("a caller-supplied symbol was accepted")
	}
}

// Once the session has closed the read keeps what stood at its last bar:
// the tags, and the leaders' states at their closing prices.
func TestMarketReadClosedSessionKeepsItsRead(t *testing.T) {
	m := newReadMarket(t)
	after := m.session.Close.Add(time.Hour)
	m.index(after, 95, 101, 102)
	m.vix(after, 26, 24, 23.5)
	sessionDay, _ := time.Parse(time.DateOnly, m.session.Date)
	for _, last := range []float64{101.8, 101.9, 101.7} {
		m.leader("L", new(102.0), new(90.0)) // an after-hours print the read must not use
		l := &m.src.Leaders[len(m.src.Leaders)-1]
		l.Daily.Points = append(l.Daily.Points, rpc.MarketHistoryPoint{At: sessionDay, Value: last, Open: new(102.0), High: new(103.0), Low: new(101.0)})
	}
	r := m.read(after)
	if r.Session.State != rpc.MarketReadClosed {
		t.Fatalf("state %q", r.Session.State)
	}
	if got := codeOf(r, "index"); got != "above_prior_high" {
		t.Errorf("index tag at the close: %q", got)
	}
	if got := codeOf(r, "vix"); got != "fear_easing" {
		t.Errorf("vix tag at the close: %q", got)
	}
	for _, row := range r.Leaders.Rows {
		if row.State != rpc.LeaderHoldsGapUp || row.Last == nil || *row.Last < 101 || !row.LastAt.Equal(m.session.Close) {
			t.Errorf("leader at the close: %+v", row)
		}
	}
	if got := codeOf(r, "leaders"); got != "leaders_hold" {
		t.Errorf("leader tag at the close: %q", got)
	}
	// Without the session's daily bar there is no closing price to read.
	m.src.Leaders[0].Daily.Points = m.src.Leaders[0].Daily.Points[:1]
	if row := m.read(after).Leaders.Rows[0]; row.State != "" || row.StateUnavailable == "" || row.Last != nil {
		t.Errorf("leader without its close: %+v", row)
	}
}

// Each run of a bar-based tag is one event, from the close of its first bar
// to the close of the bar that ended it; the run still standing has no end.
func TestMarketReadTagEventsTraceEachRun(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(5)
	m.index(now, 95, 101, 102, 99, 98)
	m.vix(now, 20, 19.5, 19.4, 19.2, 19.1, 18.5)
	r := m.read(now)
	end := func(bar int) time.Time { return m.session.Open.Add(time.Duration(bar) * markettape.ReadBar) }
	var index []rpc.MarketReadTagEvent
	for i, e := range r.TagEvents {
		if i > 0 && e.From.Before(r.TagEvents[i-1].From) {
			t.Errorf("events out of order: %+v", r.TagEvents)
		}
		if e.Scope == "index" {
			index = append(index, e)
		}
	}
	want := []rpc.MarketReadTagEvent{
		{Code: "inside_prior_range", Scope: "index", Tone: "neutral", From: end(1), To: end(2)},
		{Code: "testing_prior_high", Scope: "index", Tone: "neutral", From: end(2), To: end(3)},
		{Code: "above_prior_high", Scope: "index", Tone: "neutral", From: end(3), To: end(4)},
		{Code: "inside_prior_range", Scope: "index", Tone: "neutral", From: end(4)},
	}
	if len(index) != len(want) {
		t.Fatalf("index events: %+v", index)
	}
	for i := range want {
		if index[i] != want[i] {
			t.Errorf("event %d: %+v, want %+v", i, index[i], want[i])
		}
	}
	if tag := tagOf(r, "index"); tag == nil || !tag.Since.Equal(end(4)) {
		t.Errorf("standing tag since: %+v", tag)
	}
	// VIX fell 7.5% only at its fifth bar: one standing fear_easing event.
	var vix []rpc.MarketReadTagEvent
	for _, e := range r.TagEvents {
		if e.Scope == "vix" {
			vix = append(vix, e)
		}
	}
	if len(vix) != 1 || vix[0].Code != "fear_easing" || !vix[0].From.Equal(end(5)) || !vix[0].To.IsZero() {
		t.Errorf("vix events: %+v", vix)
	}
	raw, _ := json.Marshal(index[len(index)-1])
	if strings.Contains(string(raw), `"to"`) {
		t.Errorf("a standing run carries an end: %s", raw)
	}
}

// A session that opens beyond the prior range and then moves sideways is a
// gap that holds, not an advance: the whole move came before the first bar.
func TestMarketReadGapThatHoldsIsNotContinuation(t *testing.T) {
	// The prior session closed at 95 with a high of 100; this one opens at 105.
	opening := func(m *readMarket, now time.Time, closes ...float64) {
		m.index(now, closes...)
		m.src.SPXIntraday.Points[0].Open, m.src.SPXIntraday.Points[0].High, m.src.SPXIntraday.Points[0].Low = new(105.0), new(106.0), new(104.0)
	}
	m := newReadMarket(t)
	now := m.at(3)
	opening(m, now, 105.2, 105.1, 105.3)
	m.volume(now, 3, 100, 150, 150, 150)
	if tag := tagOf(m.read(now), "index"); tag == nil || tag.Code != "gap_holds" || tag.Evidence["session_open"] != 105 {
		t.Errorf("a gap above the range that went sideways: %+v", tag)
	}
	// Advancing at least half the gap past the open, for two closes, is
	// continuation again; one such close is not yet (the next test).
	m = newReadMarket(t)
	opening(m, now, 105.5, 111, 112)
	m.volume(now, 3, 100, 150, 150, 150)
	if got := codeOf(m.read(now), "index"); got != "continuation" {
		t.Errorf("an advance past the gap: %q", got)
	}
	// Mirror: a gap below the prior low that stays there.
	m = newReadMarket(t)
	m.index(now, 85.1, 85.2, 84.9)
	m.src.SPXIntraday.Points[0].Open, m.src.SPXIntraday.Points[0].High, m.src.SPXIntraday.Points[0].Low = new(85.0), new(86.0), new(84.0)
	if got := codeOf(m.read(now), "index"); got != "gap_down_holds" {
		t.Errorf("a gap below the range that went sideways: %q", got)
	}
}

// An index trading at the line where a gap counts as added to does not swap
// gap_holds and a breakout tag bar by bar (in one session the S&P 500 opened
// above the prior range, closed either side of that line all day, and
// breakout_thin_volume began five times, twice for one bar). The session has
// added to its gap once two closes in a row stand past the line, and has
// given that back once two in a row stand inside it.
func TestMarketReadGapAdvanceNeedsTwoClosesEitherWay(t *testing.T) {
	// The prior session closed at 95 with a high of 100; this one opens at
	// 105, so the gap counts as added to from 110.
	read := func(closes ...float64) *rpc.MarketReadResult {
		m := newReadMarket(t)
		now := m.at(len(closes))
		m.index(now, closes...)
		m.src.SPXIntraday.Points[0].Open, m.src.SPXIntraday.Points[0].High, m.src.SPXIntraday.Points[0].Low = new(105.0), new(106.0), new(104.0)
		return m.read(now)
	}
	runs := func(r *rpc.MarketReadResult) []string {
		var codes []string
		for _, e := range r.TagEvents {
			if e.Scope == "index" {
				codes = append(codes, e.Code)
			}
		}
		return codes
	}
	// One close past the line at a time, three times: the gap holds throughout.
	if got := runs(read(105.2, 105.3, 110.5, 105.3, 110.6, 105.4, 110.7, 105.5)); !slices.Equal(got, []string{"testing_prior_high", "gap_holds"}) {
		t.Errorf("single closes across the advance line: runs %v, want one gap_holds run", got)
	}
	// Two closes past it in a row add to the gap; one close back inside does
	// not take that away, two in a row do.
	added := read(105.2, 105.3, 110.5, 110.6, 109, 110.7)
	if got := runs(added); len(got) != 3 || got[1] != "gap_holds" || got[2] == "gap_holds" {
		t.Errorf("two closes past the line, then one back: runs %v, want gap_holds then one standing advance", got)
	}
	if got := runs(read(105.2, 105.3, 110.5, 110.6, 109, 108)); len(got) != 4 || got[3] != "gap_holds" {
		t.Errorf("two closes back inside the line: runs %v, want gap_holds again", got)
	}
	// Mirror: a gap below the prior low of 90, opened at 85, added to from 80.
	down := func(closes ...float64) []string {
		m := newReadMarket(t)
		now := m.at(len(closes))
		m.index(now, closes...)
		m.src.SPXIntraday.Points[0].Open, m.src.SPXIntraday.Points[0].High, m.src.SPXIntraday.Points[0].Low = new(85.0), new(86.0), new(84.0)
		return runs(m.read(now))
	}
	if got := down(84.9, 84.8, 79.5, 84.7, 79.4, 84.6); !slices.Equal(got, []string{"testing_prior_low", "gap_down_holds"}) {
		t.Errorf("single closes across the advance line below: runs %v, want one gap_down_holds run", got)
	}
}

// VIX far above its line but falling hard is easing, not stress building.
func TestMarketReadVIXFallingAboveTheLineIsStressEasing(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(2)
	m.vix(now, 36, 27, 27.1)
	if tag := tagOf(m.read(now), "vix"); tag == nil || tag.Code != "stress_easing" {
		t.Errorf("VIX 36 to 27: %+v", tag)
	}
	m.vix(now, 28, 27, 27.1)
	if got := codeOf(m.read(now), "vix"); got != "stress_elevated" {
		t.Errorf("VIX 28 to 27: %q", got)
	}
}

// VIX hovering at its line does not swap fear_easing and stress_elevated
// every few bars: once a side holds, crossing back needs two closes beyond
// the line by the band.
func TestMarketReadVIXSideNeedsTheBandToCrossBack(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(4)
	m.vix(now, 26, 24.4, 24.3, 25.2, 25.3)
	if got := codeOf(m.read(now), "vix"); got != "fear_easing" {
		t.Errorf("two closes just over the line after holding below: %q, want fear_easing", got)
	}
	now = m.at(6)
	m.vix(now, 26, 24.4, 24.3, 25.2, 25.3, 25.7, 25.8)
	if got := codeOf(m.read(now), "vix"); got != "stress_elevated" {
		t.Errorf("two closes beyond the band: %q, want stress_elevated", got)
	}
	// The first side still needs only two closes beyond the line.
	now = m.at(2)
	m.vix(now, 24.5, 25.1, 25.2)
	if got := codeOf(m.read(now), "vix"); got != "stress_elevated" {
		t.Errorf("first hold above the line: %q", got)
	}
}

// Holding below the prior low on heavy volume is a breakdown; without the
// volume, or without a baseline, it stays bounce_failed.
func TestMarketReadBreakdownNeedsVolume(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sessions int
		today    int64
		code     string
	}{
		{"heavy volume", 3, 130, "breakdown_on_volume"},
		{"usual volume", 3, 100, "bounce_failed"},
		{"no baseline", 2, 130, "bounce_failed"},
	} {
		m := newReadMarket(t)
		now := m.at(3)
		m.index(now, 89, 88, 87)
		m.volume(now, tc.sessions, 100, tc.today, tc.today, tc.today)
		tag := tagOf(m.read(now), "index")
		if tag == nil || tag.Code != tc.code || tag.Tone != "negative" {
			t.Errorf("%s: %+v, want %s", tc.name, tag, tc.code)
		}
	}
	// A gap down that only holds still reads gap_down_holds, heavy volume or not.
	m := newReadMarket(t)
	now := m.at(3)
	m.index(now, 85.1, 85.2, 84.9)
	m.src.SPXIntraday.Points[0].Open, m.src.SPXIntraday.Points[0].High, m.src.SPXIntraday.Points[0].Low = new(85.0), new(86.0), new(84.0)
	m.volume(now, 3, 100, 130, 130, 130)
	if got := codeOf(m.read(now), "index"); got != "gap_down_holds" {
		t.Errorf("gap down that holds, on volume: %q", got)
	}
}

// Most leaders under their prior low is a breakdown among them, ahead of
// leaders_fading.
func TestMarketReadLeadersBreakingDown(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(3)
	open := new(102.0)
	m.leader("AAA", open, new(97.0)) // gapped up, now below its prior low
	m.leader("BBB", open, new(97.5))
	m.leader("CCC", open, new(101.8))
	m.leader("DDD", new(99.0), new(97.0))
	m.leader("EEE", new(99.5), new(96.0))
	r := m.read(now)
	if r.Leaders.BelowPriorLow != 4 {
		t.Errorf("below prior low count %d, want 4", r.Leaders.BelowPriorLow)
	}
	if tag := tagOf(r, "leaders"); tag == nil || tag.Code != "leaders_breaking_down" || tag.Tone != "negative" || tag.Evidence["below_prior_low"] != 4 {
		t.Errorf("four of five below their prior low: %+v", tag)
	}
	// Two of five below is not a breakdown; with one of three gap-ups holding
	// it is fading.
	m = newReadMarket(t)
	m.leader("AAA", open, new(97.0))
	m.leader("BBB", open, new(99.9))
	m.leader("CCC", open, new(101.8))
	m.leader("DDD", new(99.0), new(97.0))
	m.leader("EEE", new(99.5), new(99.4))
	if got := codeOf(m.read(now), "leaders"); got != "leaders_fading" {
		t.Errorf("two of five below: %q, want leaders_fading", got)
	}
}

// inside_prior_range means the latest completed close is inside the range.
// A close beyond a level that has not yet held is testing it.
func TestMarketReadUnheldBreakIsTestingNotInside(t *testing.T) {
	m := newReadMarket(t)
	now := m.at(2)
	m.index(now, 95, 88) // the latest close is under the prior low of 90
	r := m.read(now)
	if got := codeOf(r, "index"); got != "testing_prior_low" || r.Index.Position != "below_prior_low" {
		t.Errorf("one close under the low: %q, position %q", got, r.Index.Position)
	}
	m.index(now, 95, 101)
	if tag := tagOf(m.read(now), "index"); tag == nil || tag.Code != "testing_prior_high" || tag.Tone != "neutral" {
		t.Errorf("one close over the high: %+v", tag)
	}
	// A session that opened beyond the range and has not held yet tests it.
	m.index(m.at(1), 105.2)
	m.src.SPXIntraday.Points[0].Open, m.src.SPXIntraday.Points[0].High, m.src.SPXIntraday.Points[0].Low = new(105.0), new(106.0), new(104.0)
	if got := codeOf(m.read(m.at(1)), "index"); got != "testing_prior_high" {
		t.Errorf("first bar of a gap above the range: %q", got)
	}
	// Back inside, it is inside again, and the timeline carries each code.
	now = m.at(4)
	m.index(now, 95, 101, 99, 98)
	r = m.read(now)
	var codes []string
	for _, e := range r.TagEvents {
		if e.Scope == "index" {
			codes = append(codes, e.Code)
		}
	}
	if strings.Join(codes, ",") != "inside_prior_range,testing_prior_high,inside_prior_range" {
		t.Errorf("index timeline: %v", codes)
	}
}
