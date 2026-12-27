// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/publichttp"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

var httpClient = &http.Client{
	Timeout: 10 * time.Second,
	// Nasdaq's symdir endpoints 302-redirect to an HTML error page when
	// a dated file does not exist (e.g. today's Reg SHO threshold list
	// before its evening publication). Following the redirect yields an
	// HTTP 200 HTML body that parses as an EMPTY success, caching "no
	// threshold symbols" for 12 h and never reaching the most recent
	// real file. Refusing redirects turns the 302 into a status error,
	// so the dated-file walk proceeds to the prior day.
	CheckRedirect: noRedirect,
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

type RegSHOEntry struct {
	FetchedAt time.Time               `json:"fetched_at"`
	AsOf      time.Time               `json:"as_of"`
	SourceURL string                  `json:"source_url"`
	Symbols   map[string]RegSHORecord `json:"symbols"`
}

type RegSHORecord struct {
	Symbol         string `json:"symbol"`
	SecurityName   string `json:"security_name,omitempty"`
	MarketCategory string `json:"market_category,omitempty"`
	Rule3210       string `json:"rule_3210,omitempty"`
}

type HaltsEntry struct {
	FetchedAt time.Time    `json:"fetched_at"`
	AsOf      time.Time    `json:"as_of"`
	SourceURL string       `json:"source_url"`
	Records   []haltRecord `json:"records"`
}

type haltRecord struct {
	Symbol              string    `json:"symbol"`
	IssueName           string    `json:"issue_name,omitempty"`
	Market              string    `json:"market,omitempty"`
	ReasonCode          string    `json:"reason_code"`
	HaltedAt            time.Time `json:"halted_at"`
	ResumptionQuoteAt   time.Time `json:"resumption_quote_at,omitzero"`
	ResumptionTradeAt   time.Time `json:"resumption_trade_at,omitzero"`
	PauseThresholdPrice string    `json:"pause_threshold_price,omitempty"`
}

// fetchCurrentLocked reports whether a list fetched at fetchedAt is still
// current. A fetch after now is not: a clock set back leaves its age unknown.
// The clock is read here, because the caller's own start can lie before a list
// that another read has stored since.
func (c *Cache) fetchCurrentLocked(fetchedAt time.Time, freshFor time.Duration) bool {
	age := c.now().Sub(fetchedAt)
	return !fetchedAt.IsZero() && age >= 0 && age <= freshFor
}

func (c *Cache) loadRegSHO(ctx context.Context, now time.Time) (RegSHOEntry, rpc.SourceHealth, error) {
	if c.offline {
		return RegSHOEntry{}, sourceHealth("reg_sho", rpc.SourceStatusNotApplicable, time.Time{}, now, c.regSHOFreshFor, "none", []string{"simulated broker"}), nil
	}
	c.mu.Lock()
	if c.fetchCurrentLocked(c.regSHO.FetchedAt, c.regSHOFreshFor) {
		entry := cloneRegSHOEntry(c.regSHO)
		c.mu.Unlock()
		return entry, sourceHealth("reg_sho_threshold", rpc.SourceStatusOK, entry.AsOf, now, regSHOMaxAge, "high", regSHOSourceNotes()), nil
	}
	if !c.regSHOFailedAt.IsZero() && now.Sub(c.regSHOFailedAt) <= regSHORetryAfter {
		cached := cloneRegSHOEntry(c.regSHO)
		c.mu.Unlock()
		return regSHOFallback(cached, now, errRetrySuppressed)
	}
	c.mu.Unlock()

	entry, err := c.fetchRegSHO(ctx, now)
	if err != nil {
		c.mu.Lock()
		c.regSHOFailedAt = now
		cached := cloneRegSHOEntry(c.regSHO)
		c.mu.Unlock()
		return regSHOFallback(cached, now, err)
	}
	entry.FetchedAt = now
	if err := c.persistRegSHO(ctx, entry); err != nil {
		c.mu.Lock()
		c.regSHOFailedAt = now
		cached := cloneRegSHOEntry(c.regSHO)
		c.mu.Unlock()
		return regSHOFallback(cached, now, fmt.Errorf("persist normalized Reg SHO snapshot: %w", err))
	}
	c.mu.Lock()
	c.regSHO = cloneRegSHOEntry(entry)
	c.regSHOFailedAt = time.Time{}
	c.mu.Unlock()
	return entry, sourceHealth("reg_sho_threshold", rpc.SourceStatusOK, entry.AsOf, now, regSHOMaxAge, "high", regSHOSourceNotes()), nil
}

// regSHOFallback serves the stale cached list when one exists, the
// unknown-health envelope otherwise. Shared by the fetch-error and
// retry-suppressed paths so both degrade identically.
func regSHOFallback(cached RegSHOEntry, now time.Time, cause error) (RegSHOEntry, rpc.SourceHealth, error) {
	if len(cached.Symbols) > 0 {
		health := sourceHealth("reg_sho_threshold", rpc.SourceStatusStale, cached.AsOf, now, regSHOMaxAge, "medium-low", []string{"using stale cached Nasdaq Reg SHO threshold list: " + cause.Error()})
		health.AgeSeconds = int64(now.Sub(cached.FetchedAt).Seconds())
		return cached, health, nil
	}
	return RegSHOEntry{}, sourceHealth("reg_sho_threshold", rpc.SourceStatusUnknown, now, now, regSHOMaxAge, "low", []string{cause.Error()}), cause
}

func (c *Cache) loadHalts(ctx context.Context, now time.Time) (HaltsEntry, rpc.SourceHealth, error) {
	if c.offline {
		return HaltsEntry{}, sourceHealth("trading_halts", rpc.SourceStatusNotApplicable, time.Time{}, now, c.haltsFreshFor, "none", []string{"simulated broker"}), nil
	}
	c.mu.Lock()
	if c.fetchCurrentLocked(c.halts.FetchedAt, c.haltsFreshFor) {
		entry := cloneHaltsEntry(c.halts)
		c.mu.Unlock()
		return entry, haltsOKHealth(entry, now, c.haltsFreshFor), nil
	}
	if !c.haltsFailedAt.IsZero() && now.Sub(c.haltsFailedAt) <= haltsRetryAfter {
		cached := cloneHaltsEntry(c.halts)
		c.mu.Unlock()
		return haltsFallback(cached, now, c.haltsFreshFor, errRetrySuppressed)
	}
	c.mu.Unlock()

	entry, err := c.fetchHalts(ctx)
	if err != nil {
		c.mu.Lock()
		c.haltsFailedAt = now
		cached := cloneHaltsEntry(c.halts)
		c.mu.Unlock()
		return haltsFallback(cached, now, c.haltsFreshFor, err)
	}
	entry.FetchedAt = now
	c.mu.Lock()
	// The feed restamps its own date on every read, so only the records say
	// whether anything changed.
	unchangedHalts := !c.haltsPersistedAt.IsZero() &&
		slices.Equal(entry.Records, c.halts.Records) &&
		now.Sub(c.haltsPersistedAt) >= 0 &&
		now.Sub(c.haltsPersistedAt) < unchangedSaveEvery
	c.mu.Unlock()
	if !unchangedHalts {
		if err := c.persistHalts(ctx, entry); err != nil {
			c.mu.Lock()
			c.haltsFailedAt = now
			cached := cloneHaltsEntry(c.halts)
			c.mu.Unlock()
			return haltsFallback(cached, now, c.haltsFreshFor, fmt.Errorf("persist normalized trading-halts snapshot: %w", err))
		}
	}
	c.mu.Lock()
	c.halts = cloneHaltsEntry(entry)
	if !unchangedHalts {
		c.haltsPersistedAt = now
	}
	c.haltsFailedAt = time.Time{}
	c.mu.Unlock()
	return entry, haltsOKHealth(entry, now, c.haltsFreshFor), nil
}

// haltsOKHealth ages the successful row by the fetch, not the feed's own
// pubDate: MaxAgeSeconds describes the fetch cadence, and the RSS channel
// stamp routinely lags it by a minute or more on a quiet tape, which read as
// a stale flap downstream. AsOf keeps the feed stamp for display; AgeSeconds
// is the authoritative scale consumers compare against MaxAgeSeconds, the
// same convention the fallback paths already use.
func haltsOKHealth(entry HaltsEntry, now time.Time, freshFor time.Duration) rpc.SourceHealth {
	health := sourceHealth("trading_halts", rpc.SourceStatusOK, entry.AsOf, now, freshFor, "high", nil)
	if !entry.FetchedAt.IsZero() {
		health.AgeSeconds = int64(now.Sub(entry.FetchedAt).Seconds())
	}
	return health
}

// haltsFallback mirrors regSHOFallback for the trade-halts feed.
func haltsFallback(cached HaltsEntry, now time.Time, freshFor time.Duration, cause error) (HaltsEntry, rpc.SourceHealth, error) {
	if len(cached.Records) > 0 {
		health := sourceHealth("trading_halts", rpc.SourceStatusStale, cached.AsOf, now, freshFor, "medium-low", []string{"using stale cached Nasdaq trade-halt RSS feed: " + cause.Error()})
		health.AgeSeconds = int64(now.Sub(cached.FetchedAt).Seconds())
		return cached, health, nil
	}
	return HaltsEntry{}, sourceHealth("trading_halts", rpc.SourceStatusUnknown, now, now, freshFor, "low", []string{cause.Error()}), cause
}

func fetchLatestNasdaqRegSHO(ctx context.Context, now time.Time) (RegSHOEntry, error) {
	ny := marketcal.NewYork()
	base := now.In(ny)
	var lastErr error
	for daysBack := range 8 {
		date := base.AddDate(0, 0, -daysBack)
		endpoint := "https://www.nasdaqtrader.com/dynamic/symdir/regsho/nasdaqth" + date.Format("20060102") + ".txt"
		entry, err := fetchNasdaqRegSHO(ctx, endpoint)
		if err == nil {
			if entry.AsOf.IsZero() {
				entry.AsOf = time.Date(date.Year(), date.Month(), date.Day(), 23, 0, 0, 0, ny).UTC()
			}
			return entry, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return RegSHOEntry{}, lastErr
	}
	return RegSHOEntry{}, fmt.Errorf("no Nasdaq Reg SHO threshold file found")
}

func fetchNasdaqRegSHO(ctx context.Context, endpoint string) (RegSHOEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return RegSHOEntry{}, err
	}
	publichttp.SetUserAgent(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		return RegSHOEntry{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return RegSHOEntry{}, fmt.Errorf("GET %s: HTTP %s", endpoint, resp.Status)
	}
	entry, err := parseNasdaqRegSHO(resp.Body)
	if err != nil {
		return RegSHOEntry{}, err
	}
	entry.SourceURL = endpoint
	return entry, nil
}

func parseNasdaqRegSHO(r io.Reader) (RegSHOEntry, error) {
	reader := csv.NewReader(r)
	reader.Comma = '|'
	reader.FieldsPerRecord = -1
	entry := RegSHOEntry{Symbols: map[string]RegSHORecord{}}
	for {
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return RegSHOEntry{}, fmt.Errorf("read Nasdaq Reg SHO row: %w", err)
		}
		if len(rec) == 1 {
			raw := strings.TrimSpace(rec[0])
			if len(raw) >= 14 {
				if ts, err := time.Parse("20060102150405", raw[:14]); err == nil {
					entry.AsOf = ts.UTC()
				}
			}
			continue
		}
		if len(rec) < 5 || strings.EqualFold(strings.TrimSpace(rec[0]), "Symbol") {
			continue
		}
		flag := strings.ToUpper(strings.TrimSpace(rec[3]))
		if flag != "Y" {
			continue
		}
		sym := wording.Code(rec[0])
		if sym == "" {
			continue
		}
		entry.Symbols[sym] = RegSHORecord{
			Symbol:         sym,
			SecurityName:   strings.TrimSpace(rec[1]),
			MarketCategory: strings.TrimSpace(rec[2]),
			Rule3210:       strings.TrimSpace(rec[4]),
		}
	}
	return entry, nil
}

func regSHOSourceNotes() []string {
	return []string{"Nasdaq-listed threshold securities source; non-Nasdaq listing-exchange threshold feeds remain outside V1."}
}

func fetchNasdaqTradeHalts(ctx context.Context) (HaltsEntry, error) {
	const endpoint = "https://www.nasdaqtrader.com/rss.aspx?feed=tradehalts"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return HaltsEntry{}, err
	}
	publichttp.SetUserAgent(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		return HaltsEntry{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HaltsEntry{}, fmt.Errorf("GET %s: HTTP %s", endpoint, resp.Status)
	}
	entry, err := parseNasdaqTradeHalts(resp.Body)
	if err != nil {
		return HaltsEntry{}, err
	}
	entry.SourceURL = endpoint
	return entry, nil
}

type nasdaqTradeHaltsRSS struct {
	Channel nasdaqTradeHaltsChannel `xml:"channel"`
}

type nasdaqTradeHaltsChannel struct {
	PubDate string                 `xml:"pubDate"`
	Items   []nasdaqTradeHaltsItem `xml:"item"`
}

type nasdaqTradeHaltsItem struct {
	HaltDate            string `xml:"HaltDate"`
	HaltTime            string `xml:"HaltTime"`
	IssueSymbol         string `xml:"IssueSymbol"`
	IssueName           string `xml:"IssueName"`
	Market              string `xml:"Market"`
	ReasonCode          string `xml:"ReasonCode"`
	PauseThresholdPrice string `xml:"PauseThresholdPrice"`
	ResumptionDate      string `xml:"ResumptionDate"`
	ResumptionQuoteTime string `xml:"ResumptionQuoteTime"`
	ResumptionTradeTime string `xml:"ResumptionTradeTime"`
}

func parseNasdaqTradeHalts(r io.Reader) (HaltsEntry, error) {
	var feed nasdaqTradeHaltsRSS
	decoder := xml.NewDecoder(r)
	if err := decoder.Decode(&feed); err != nil {
		return HaltsEntry{}, fmt.Errorf("decode Nasdaq trade halt RSS: %w", err)
	}
	entry := HaltsEntry{}
	if pubDate := strings.TrimSpace(feed.Channel.PubDate); pubDate != "" {
		if t, err := time.Parse(time.RFC1123, pubDate); err == nil {
			entry.AsOf = t.UTC()
		} else if t, err := time.Parse(time.RFC1123Z, pubDate); err == nil {
			entry.AsOf = t.UTC()
		}
	}
	for _, item := range feed.Channel.Items {
		sym := wording.Code(item.IssueSymbol)
		if sym == "" {
			continue
		}
		rec := haltRecord{
			Symbol:              sym,
			IssueName:           strings.TrimSpace(item.IssueName),
			Market:              strings.TrimSpace(item.Market),
			ReasonCode:          strings.ToUpper(strings.TrimSpace(item.ReasonCode)),
			PauseThresholdPrice: strings.TrimSpace(item.PauseThresholdPrice),

			HaltedAt:          parseNasdaqHaltTime(item.HaltDate, item.HaltTime),
			ResumptionQuoteAt: parseNasdaqHaltTime(item.ResumptionDate, item.ResumptionQuoteTime),
			ResumptionTradeAt: parseNasdaqHaltTime(item.ResumptionDate, item.ResumptionTradeTime)}
		entry.Records = append(entry.Records, rec)
	}
	return entry, nil
}

func parseNasdaqHaltTime(rawDate, rawTime string) time.Time {
	rawDate = strings.TrimSpace(rawDate)
	rawTime = strings.TrimSpace(rawTime)
	if rawDate == "" || rawTime == "" {
		return time.Time{}
	}
	ny := marketcal.NewYork()
	for _, layout := range []string{"01/02/2006 15:04:05.000", "01/02/2006 15:04:05"} {
		if t, err := time.ParseInLocation(layout, rawDate+" "+rawTime, ny); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func regSHOFlag(sym string, rec RegSHORecord, source RegSHOEntry, now time.Time) rpc.MarketEventFlag {
	return rpc.MarketEventFlag{
		ID:         rpc.MarketEventRegSHOThreshold,
		Symbol:     sym,
		Label:      "Reg SHO",
		Status:     rpc.MarketEventStatusActive,
		Severity:   rpc.MarketEventSeverityWatch,
		Role:       rpc.MarketEventRoleContext,
		Source:     "Nasdaq Reg SHO threshold list",
		SourceURL:  source.SourceURL,
		AsOf:       source.AsOf,
		ObservedAt: now,
		Details: rpc.CompactDetails(
			"threshold security",
			"market_category="+rec.MarketCategory,
			"rule_3210="+rec.Rule3210,
			rec.SecurityName,
		),
	}
}

func haltFlag(sym string, rec haltRecord, source HaltsEntry, now time.Time) (rpc.MarketEventFlag, bool) {
	status := rpc.MarketEventStatusActive
	if !rec.ResumptionTradeAt.IsZero() {
		if now.Sub(rec.ResumptionTradeAt) > recentHaltWindow {
			return rpc.MarketEventFlag{}, false
		}
		status = rpc.MarketEventStatusRecent
	}
	id := rpc.MarketEventHaltRegulatoryOrNews
	label := "Halt"
	severity := rpc.MarketEventSeverityBlock
	role := rpc.MarketEventRoleHardBlocker
	if status == rpc.MarketEventStatusRecent {
		severity = rpc.MarketEventSeverityWatch
		role = rpc.MarketEventRoleProposalModifier
	}
	if luldReason(rec.ReasonCode) {
		id = rpc.MarketEventLULDRecent
		label = "LULD"
		if status == rpc.MarketEventStatusActive {
			label = "LULD active"
		} else {
			label = "LULD recent"
		}
	}
	flag := rpc.MarketEventFlag{
		ID:         id,
		Symbol:     sym,
		Label:      label,
		Status:     status,
		Severity:   severity,
		Role:       role,
		Source:     "Nasdaq trade halt RSS",
		SourceURL:  source.SourceURL,
		AsOf:       source.AsOf,
		ObservedAt: now,
		Details: rpc.CompactDetails(
			"reason_code="+rec.ReasonCode,
			rec.IssueName,
			rec.Market,
			"pause_threshold="+rec.PauseThresholdPrice,
		),
	}
	if status == rpc.MarketEventStatusActive {
		flag.ExpiresAt = rec.ResumptionTradeAt
	}
	return flag, true
}

func luldReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "M", "T7":
		return true
	default:
		return false
	}
}

func cloneRegSHOEntry(in RegSHOEntry) RegSHOEntry {
	out := in
	if in.Symbols != nil {
		out.Symbols = make(map[string]RegSHORecord, len(in.Symbols))
		maps.Copy(out.Symbols, in.Symbols)
	}
	return out
}

func cloneHaltsEntry(in HaltsEntry) HaltsEntry {
	out := in
	out.Records = slices.Clone(in.Records)
	return out
}
