// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package spx

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/publichttp"
)

// WikipediaURL is the canonical source the project scrapes for the
// S&P-500 constituent list. Single constant so the release-time script
// and the daemon's runtime refresher land on the same page; changing
// one without the other would silently desync.
const WikipediaURL = "https://en.wikipedia.org/wiki/List_of_S%26P_500_companies"

// HTTPTimeout bounds the Wikipedia fetch. 15 s comfortably covers a
// healthy round-trip; longer would mostly hide a degraded link rather
// than help the caller. A failed fetch falls back to whatever's already
// loaded — neither caller blocks user-visible work waiting for retry.
const HTTPTimeout = 15 * time.Second

// MinMembers / MaxMembers bound a "looks like the S&P-500" sanity
// check. The index actually carries ~500–505 names with dual-class
// entries (BRK.B, GOOG/GOOGL); the bounds are intentionally wider than
// reality to absorb transient mid-rebalance edits on the source page
// without rejecting the parse. A result outside the band is treated as
// "Wikipedia HTML structure broke" and falls back to the previously
// known list.
const (
	MinMembers = 450
	MaxMembers = 520
)

// constituentsTableRE locates the constituents table on the Wikipedia
// page. The table is consistently tagged with id="constituents" — a
// stable anchor since the article was restructured in 2014. The non-
// greedy match stops at the closing </table>, so additional wikitables
// further down the page (e.g. "Selected changes") don't get scanned.
var constituentsTableRE = regexp.MustCompile(`(?s)<table[^>]*id="constituents"[^>]*>(.*?)</table>`)

// rowRE breaks the table body into <tr>...</tr> blocks. (?s) makes .
// match newlines so a single regex captures multi-line rows.
var rowRE = regexp.MustCompile(`(?s)<tr[^>]*>(.*?)</tr>`)

// firstCellRE captures the first <td>...</td> of each row. Ticker
// cells are always the first cell since the table's first column has
// been "Symbol" since the article's 2014 restructure.
var firstCellRE = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)

// linkTextRE captures the visible text of the first <a> tag inside a
// cell. The ticker can be wrapped in either an external NYSE/NASDAQ
// quote link or an internal /wiki/ link; both forms have the symbol
// as the visible link text.
var linkTextRE = regexp.MustCompile(`(?s)<a[^>]*>(.*?)</a>`)

// tickerRE validates the extracted text looks like a ticker: 1-6
// characters, starting with an uppercase letter, allowing digits and
// `.` (BRK.B, BF.B) or `-` (occasional class suffixes). This is the
// last line of defence against the regex chain swallowing stray
// non-ticker link text (e.g. a citation marker).
var tickerRE = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,5}$`)

// tagRE strips inline HTML tags so a cell like `<b>FOO</b>` collapses
// to `FOO`. Unsophisticated but sufficient — the cells we parse
// contain anchor and span tags, nothing complex.
var tagRE = regexp.MustCompile(`<[^>]*>`)

// headerCellRE captures each <th>...</th> of the header row so the GICS
// sector column is located by name rather than by a fixed position.
var headerCellRE = regexp.MustCompile(`(?s)<th[^>]*>(.*?)</th>`)

// ParseHTML extracts the S&P-500 ticker list from a Wikipedia
// "List of S&P 500 companies" page body. The result is uppercase,
// deduplicated, and sorted ascending — the form members_data.go's
// generator and the daemon's runtime refresher both expect.
//
// Returns an error when the constituents table can't be located or
// when no candidate rows survive (Wikipedia page restructure). The
// MinMembers / MaxMembers sanity bound is NOT enforced here — that's
// the caller's job because the two callers (release script,
// runtime refresher) handle a bounds-fail differently (script
// log.Fatals; daemon warns and falls back).
func ParseHTML(html []byte) ([]string, error) {
	members, _, err := ParseHTMLWithSectors(html)
	return members, err
}

// ParseHTMLWithSectors extracts the ticker list and, when the table carries a
// "GICS Sector" column, each ticker's GICS sector. A page without that column
// still yields the members with an empty sector map, so the membership path
// never depends on the classification path.
func ParseHTMLWithSectors(html []byte) ([]string, map[string]string, error) {
	tbl := constituentsTableRE.FindSubmatch(html)
	if tbl == nil {
		return nil, nil, fmt.Errorf("constituents table not found (Wikipedia structure may have changed)")
	}
	rows := rowRE.FindAllSubmatch(tbl[1], -1)
	if len(rows) == 0 {
		return nil, nil, fmt.Errorf("no rows found inside constituents table")
	}

	sectorCol := -1
	for _, row := range rows {
		heads := headerCellRE.FindAllSubmatch(row[1], -1)
		if len(heads) == 0 {
			continue
		}
		for i, h := range heads {
			if strings.EqualFold(strings.TrimSpace(stripTags(string(h[1]))), "GICS Sector") {
				sectorCol = i
			}
		}
		break
	}

	seen := make(map[string]struct{}, MaxMembers)
	out := make([]string, 0, MaxMembers)
	sectors := map[string]string{}
	for _, row := range rows {
		cells := firstCellRE.FindAllSubmatch(row[1], -1)
		if len(cells) == 0 {
			// Header row (only <th> cells), or malformed — skip.
			continue
		}
		cell := cells[0]
		var ticker string
		link := linkTextRE.FindSubmatch(cell[1])
		if link == nil {
			// Some cells contain plain text rather than a link: take the
			// cell body itself, stripped of tags.
			ticker = stripTags(string(cell[1]))
		} else {
			ticker = strings.TrimSpace(stripTags(string(link[1])))
		}
		// Wikipedia uses ASCII hyphens internally, but the source markup
		// can leave spaces inside a class-share ticker such as BRK.B.
		// Remove them before validation.
		ticker = strings.ReplaceAll(ticker, " ", "")
		if !tickerRE.MatchString(ticker) {
			continue
		}
		if _, dup := seen[ticker]; dup {
			continue
		}
		seen[ticker] = struct{}{}
		out = append(out, ticker)
		if sectorCol >= 0 && sectorCol < len(cells) {
			if sector := strings.TrimSpace(stripTags(string(cells[sectorCol][1]))); sector != "" {
				sectors[ticker] = sector
			}
		}
	}
	sort.Strings(out)
	return slices.Clip(out), sectors, nil
}

// FetchAndParse pulls the constituent list from url (typically
// WikipediaURL) and parses it. Returns the symbols plus the wall-clock
// time the fetch completed (UTC) — the latter is what callers stamp
// into their on-disk envelope as the as_of key.
//
// Network errors, non-200 responses, and parse failures all surface as
// errors; sanity-bound enforcement (MinMembers ≤ N ≤ MaxMembers) is the
// CALLER's job because release-time and runtime want different
// behaviour on bounds-fail. Request identity follows the shared anonymous
// public-data policy used by both runtime and release-time collection.
func FetchAndParse(ctx context.Context, url string) ([]string, time.Time, error) {
	symbols, _, asOf, err := FetchAndParseWithSectors(ctx, url)
	return symbols, asOf, err
}

// FetchAndParseWithSectors is FetchAndParse plus the GICS sector map the same
// page carries. One round-trip serves both membership and classification.
func FetchAndParseWithSectors(ctx context.Context, url string) ([]string, map[string]string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	publichttp.SetUserAgent(req)
	req.Header.Set("Accept", "text/html")

	client := &http.Client{Timeout: HTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, time.Time{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, time.Time{}, fmt.Errorf("read body: %w", err)
	}
	symbols, sectors, err := ParseHTMLWithSectors(body)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	return symbols, sectors, time.Now().UTC(), nil
}

func stripTags(s string) string {
	return strings.TrimSpace(tagRE.ReplaceAllString(s, ""))
}
