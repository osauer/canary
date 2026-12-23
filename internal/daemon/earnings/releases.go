// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/earningsdates"
	"github.com/osauer/canary/v4/internal/publichttp"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/xdgcache"
)

const (
	releaseListURL      = "https://osauer.dev/canary/" + earningsdates.ListPath
	releaseListFilename = "earnings-releases.json"
	releaseListTimeout  = 30 * time.Second
	releaseListMaxBytes = 16 << 20
	// The list is rebuilt each weekday, so a week without a newer one means
	// its publication stopped. A window built from it still stands: last
	// year's dates do not age. A list as old as the oldest provider date the
	// cache will serve is not used at all.
	releaseListOverdue = 7 * 24 * time.Hour
	releaseListTTL     = earningsTTL
)

// Gaps the reader adds to the list's own (earningsdates.Gap).
const (
	// GapNotListed marks a name the list does not carry: SEC does not list it
	// on NYSE or Nasdaq.
	GapNotListed earningsdates.Gap = "not_listed"
	// GapNoList means no usable list has arrived yet.
	GapNoList earningsdates.Gap = "no_list"
)

// ReleaseList reads the published list of past earnings releases, the source
// of the expected window for a name with no current published date. It
// fetches one file a day, the same for every reader, so the request names no
// holding; the last accepted file is kept in the cache directory. It is safe
// for concurrent use.
type ReleaseList struct {
	mu     sync.Mutex
	path   string // empty keeps the list in memory only
	url    string
	client *http.Client
	logf   func(format string, args ...any)
	clock  func() time.Time

	loaded    bool // the kept file has been read
	fetching  bool
	wait      time.Duration // the current refusal streak's wait
	next      time.Time     // when the next fetch is due
	failed    bool          // the latest fetch failed
	header    earningsdates.List
	companies map[string]*earningsdates.Company
	// expected and wanted are the latest book's names with a window and
	// without a current published date, for data health.
	expected, wanted int
}

// NewReleaseList returns a reader keeping its file in dir; an empty dir keeps
// nothing. It reads and fetches nothing until a name needs it.
func NewReleaseList(dir string, logf func(string, ...any)) *ReleaseList {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	l := &ReleaseList{url: releaseListURL, logf: logf, clock: time.Now, client: &http.Client{
		Timeout: releaseListTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the list's address does not redirect")
		},
	}}
	if dir != "" {
		l.path = filepath.Join(dir, releaseListFilename)
	}
	return l
}

// SetURL points the reader at another address; call it before first use.
func (l *ReleaseList) SetURL(url string) { l.url = url }

// ExpectedWindow is where a name's next release is expected, from its past
// ones.
type ExpectedWindow struct {
	earningsdates.Window
	// Irregular is true when the company's recent releases did not land
	// where this method expects them often enough to rely on the window.
	Irregular bool
	// FilingsThrough is the newest filing date the list has seen.
	FilingsThrough string
}

// WantsExpected reports whether a name lacks a current published date, so the
// expected window is worth showing. Louder findings stand alone: sources that
// disagree, a withdrawn date, a security with no issuer earnings.
func (v ResolutionView) WantsExpected() bool {
	switch v.Status {
	case rpc.EarningsStatusDate:
		return v.Stale
	case rpc.EarningsStatusNoDatePublished:
		return v.Reason != ReasonDateWithdrawn
	case "", rpc.EarningsStatusReported, rpc.EarningsStatusTransportFailure, rpc.EarningsStatusFormatChange:
		return true
	}
	return false
}

// Expected returns the window for a US-listed symbol's next release, or why
// there is none. It reads the kept file on first use and never the network.
func (l *ReleaseList) Expected(symbol string, session earningsdates.IsSession) (ExpectedWindow, earningsdates.Gap) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	if !l.usableLocked() {
		return ExpectedWindow{}, GapNoList
	}
	company, ok := l.companies[releaseListSymbol(symbol)]
	if !ok {
		return ExpectedWindow{}, GapNotListed
	}
	window, gap := company.Next(session)
	if gap != "" {
		return ExpectedWindow{}, gap
	}
	return ExpectedWindow{Window: window, Irregular: !company.Measured, FilingsThrough: l.header.FilingsThrough}, ""
}

// NoteBook records, for data health, how many held names lack a current
// published date and how many of them have an expected window.
func (l *ReleaseList) NoteBook(expected, wanted int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expected, l.wanted = expected, wanted
}

// Kick starts a background fetch when one is due.
func (l *ReleaseList) Kick(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	if l.fetching || l.clock().Before(l.next) {
		return
	}
	l.fetching = true
	go l.fetch(context.WithoutCancel(ctx))
}

func (l *ReleaseList) usableLocked() bool {
	return l.companies != nil && l.clock().Sub(l.header.BuiltAt) <= releaseListTTL
}

// loadLocked reads the kept file once. Its modification time is when it was
// fetched, so a restart does not fetch again before the day is over.
func (l *ReleaseList) loadLocked() {
	if l.loaded {
		return
	}
	l.loaded = true
	if l.path == "" {
		return
	}
	raw, err := os.ReadFile(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var fetchedAt time.Time
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(l.path); err == nil {
			fetchedAt = info.ModTime()
			err = l.acceptLocked(raw)
		}
	}
	if err != nil {
		l.logf("earnings release list: kept file not used: %v", err)
		return
	}
	if !fetchedAt.After(l.clock()) {
		l.next = fetchedAt.Add(FreshWindow)
	}
}

// acceptLocked checks a file and puts it in force. A list built from an older
// archive than the one held is refused.
func (l *ReleaseList) acceptLocked(raw []byte) error {
	var list earningsdates.List
	if err := json.Unmarshal(raw, &list); err != nil {
		return err
	}
	if err := list.Check(l.clock()); err != nil {
		return err
	}
	if l.companies != nil && list.ArchiveModified.Before(l.header.ArchiveModified) {
		return fmt.Errorf("filings through %s are older than the list held, through %s", list.FilingsThrough, l.header.FilingsThrough)
	}
	companies := make(map[string]*earningsdates.Company, len(list.Companies))
	for i := range list.Companies {
		for _, symbol := range list.Companies[i].Symbols {
			companies[releaseListSymbol(symbol)] = &list.Companies[i]
		}
	}
	list.Companies = nil
	l.header, l.companies = list, companies
	return nil
}

func (l *ReleaseList) fetch(ctx context.Context) {
	raw, err := l.download(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fetching = false
	if err == nil {
		err = l.acceptLocked(raw)
	}
	if l.failed = err != nil; l.failed {
		l.wait = SourceRefusalBackoff(l.wait)
		l.next = l.clock().Add(l.wait)
		l.logf("earnings release list: not refreshed, asking again in %s: %v", l.wait, err)
		return
	}
	l.wait, l.next = 0, l.clock().Add(FreshWindow)
	if l.path == "" {
		return
	}
	if err := xdgcache.WriteAtomic(l.path, raw); err != nil {
		l.logf("earnings release list: not kept on disk: %v", err)
	}
}

func (l *ReleaseList) download(ctx context.Context) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, l.url, nil)
	if err != nil {
		return nil, err
	}
	publichttp.SetUserAgent(request)
	response, err := l.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, releaseListMaxBytes+1))
	if err == nil && len(raw) > releaseListMaxBytes {
		err = fmt.Errorf("larger than %d bytes", releaseListMaxBytes)
	}
	return raw, err
}

// releaseListSymbol is the list's spelling of a symbol: SEC writes a share
// class after a hyphen where IBKR writes a space.
func releaseListSymbol(symbol string) string {
	return strings.NewReplacer(" ", "-", ".", "-", "/", "-").Replace(strings.ToUpper(strings.TrimSpace(symbol)))
}

// releaseListHealth is what the data-health rows say about the list.
type releaseListHealth struct {
	present, usable, overdue, failed bool
	builtAt, next                    time.Time
	filingsThrough                   string
	expected, wanted                 int
}

func (h releaseListHealth) coverage() string {
	return fmt.Sprintf("%d of %d held US names without a current published date have an expected one", h.expected, h.wanted)
}

func (l *ReleaseList) health() releaseListHealth {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loadLocked()
	h := releaseListHealth{present: l.companies != nil, usable: l.usableLocked(), failed: l.failed, next: l.next,
		builtAt: l.header.BuiltAt, filingsThrough: l.header.FilingsThrough, expected: l.expected, wanted: l.wanted}
	h.overdue = h.present && l.clock().Sub(l.header.BuiltAt) > releaseListOverdue
	return h
}
