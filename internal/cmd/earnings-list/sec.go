// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/earningsdates"
)

// identity is the job's name and contact for SEC, which refuses a client
// without one.
const identity = "Canary-list/1.0 (+https://osauer.dev/canary/; canary-data@osauer.dev)"

// SEC's ticker map and nightly archive. Variables so the tests can serve
// them locally.
var (
	tickerMapURL = "https://www.sec.gov/files/company_tickers_exchange.json"
	archiveURL   = "https://www.sec.gov/Archives/edgar/daily-index/bulkdata/submissions.zip"
)

// listedExchanges are the exchanges whose companies the list carries.
var listedExchanges = map[string]bool{"NYSE": true, "Nasdaq": true}

// company is one registrant from SEC's ticker map.
type company struct {
	cik      int
	name     string
	symbols  []string
	exchange string
}

// shortClient bounds every request but the archive download, which the
// command's own deadline bounds.
var shortClient = &http.Client{Timeout: time.Minute}

// secGet asks SEC with the job's identity.
func secGet(ctx context.Context, method, url string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", identity)
	client := shortClient
	if method == http.MethodGet && url == archiveURL {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("%s %s: %s", method, url, response.Status)
	}
	return response, nil
}

// tickerMap returns every company SEC lists on NYSE or Nasdaq, in the
// map's order, with its tickers on those exchanges.
func tickerMap(ctx context.Context) ([]company, error) {
	response, err := secGet(ctx, http.MethodGet, tickerMapURL)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var table struct {
		Fields []string `json:"fields"`
		Data   [][]any  `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&table); err != nil {
		return nil, fmt.Errorf("ticker map: %w", err)
	}
	if strings.Join(table.Fields, ",") != "cik,name,ticker,exchange" {
		return nil, fmt.Errorf("ticker map fields %v", table.Fields)
	}
	byCIK := map[int]*company{}
	var order []int
	for _, row := range table.Data {
		if len(row) != 4 {
			continue
		}
		cik, _ := row[0].(float64)
		name, _ := row[1].(string)
		ticker, _ := row[2].(string)
		exchange, _ := row[3].(string)
		if cik <= 0 || ticker == "" || !listedExchanges[exchange] {
			continue
		}
		entry, ok := byCIK[int(cik)]
		if !ok {
			entry = &company{cik: int(cik), name: name, exchange: exchange}
			byCIK[int(cik)] = entry
			order = append(order, int(cik))
		}
		entry.symbols = append(entry.symbols, ticker)
	}
	out := make([]company, 0, len(order))
	for _, cik := range order {
		out = append(out, *byCIK[cik])
	}
	if len(out) < 1000 {
		return nil, fmt.Errorf("ticker map lists %d NYSE and Nasdaq companies, expected thousands", len(out))
	}
	return out, nil
}

// archiveModified asks SEC when the archive was last rebuilt.
func archiveModified(ctx context.Context) (time.Time, error) {
	response, err := secGet(ctx, http.MethodHead, archiveURL)
	if err != nil {
		return time.Time{}, err
	}
	response.Body.Close()
	return http.ParseTime(response.Header.Get("Last-Modified"))
}

// downloadArchive saves the archive to a temporary file and returns its
// path and modification time. The caller removes the file.
func downloadArchive(ctx context.Context) (string, time.Time, error) {
	response, err := secGet(ctx, http.MethodGet, archiveURL)
	if err != nil {
		return "", time.Time{}, err
	}
	defer response.Body.Close()
	modified, err := http.ParseTime(response.Header.Get("Last-Modified"))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("archive Last-Modified: %w", err)
	}
	file, err := os.CreateTemp("", "sec-submissions-*.zip")
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err := io.Copy(file, response.Body); err != nil {
		file.Close()
		os.Remove(file.Name())
		return "", time.Time{}, fmt.Errorf("archive download: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(file.Name())
		return "", time.Time{}, err
	}
	return file.Name(), modified, nil
}

// archive reads companies' submissions from SEC's nightly zip. Each filer
// has CIK##########.json and, for long histories, older pages named
// CIK##########-submissions-NNN.json.
type archive struct {
	reader  *zip.ReadCloser
	entries map[string]*zip.File
}

func openArchive(path string) (*archive, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]*zip.File, len(reader.File))
	for _, entry := range reader.File {
		entries[entry.Name] = entry
	}
	return &archive{reader: reader, entries: entries}, nil
}

func (a *archive) Close() error { return a.reader.Close() }

// columns is SEC's column-wise filing table.
type columns struct {
	Accession  []string `json:"accessionNumber"`
	FilingDate []string `json:"filingDate"`
	ReportDate []string `json:"reportDate"`
	Accepted   []string `json:"acceptanceDateTime"`
	Form       []string `json:"form"`
	Items      []string `json:"items"`
}

type submissions struct {
	Category string `json:"category"`
	Filings  struct {
		Recent columns `json:"recent"`
		Files  []struct {
			Name     string `json:"name"`
			FilingTo string `json:"filingTo"`
		} `json:"files"`
	} `json:"filings"`
}

// filer is what the archive holds for one company.
type filer struct {
	category string
	// foreign is true when the latest annual report is a 20-F or 40-F.
	foreign bool
	// annual is the filing date of that latest annual report.
	annual string
	// newest is the latest filing date of any form.
	newest  string
	filings []earningsdates.Filing
}

var errNotInArchive = errors.New("not in the archive")

// read returns a company's kept filings filed on or after from; an empty
// from reads the whole history.
func (a *archive) read(cik int, from string) (filer, error) {
	key := fmt.Sprintf("CIK%010d", cik)
	entry, ok := a.entries[key+".json"]
	if !ok {
		return filer{}, errNotInArchive
	}
	var doc submissions
	if err := decodeEntry(entry, &doc); err != nil {
		return filer{}, fmt.Errorf("%s: %w", entry.Name, err)
	}
	out := filer{category: doc.Category}
	out.add(doc.Filings.Recent, from)
	for _, page := range doc.Filings.Files {
		if from != "" && page.FilingTo < from {
			continue
		}
		pageEntry, ok := a.entries[page.Name]
		if !ok {
			return filer{}, fmt.Errorf("%s: page %s missing", key, page.Name)
		}
		var older columns
		if err := decodeEntry(pageEntry, &older); err != nil {
			return filer{}, fmt.Errorf("%s: %w", page.Name, err)
		}
		out.add(older, from)
	}
	earningsdates.SortFilings(out.filings)
	return out, nil
}

func (f *filer) add(table columns, from string) {
	for i, form := range table.Form {
		if i >= len(table.FilingDate) || i >= len(table.Accession) {
			break
		}
		filed := table.FilingDate[i]
		f.newest = max(f.newest, filed)
		if annual := isAnnual(form); annual != "" && filed > f.annual {
			f.annual, f.foreign = filed, annual == "foreign"
		}
		if filed < from {
			continue
		}
		var items []string
		if i < len(table.Items) && table.Items[i] != "" {
			items = strings.Split(table.Items[i], ",")
		}
		if !earningsdates.Kept(form, items) {
			continue
		}
		f.filings = append(f.filings, earningsdates.Filing{
			Form:      form,
			Filed:     filed,
			Report:    cell(table.ReportDate, i),
			Accepted:  acceptedUTC(cell(table.Accepted, i)),
			Accession: table.Accession[i],
		})
	}
}

// isAnnual says whether a form is a domestic or a foreign annual report.
func isAnnual(form string) string {
	switch {
	case strings.HasPrefix(form, "10-K"):
		return "domestic"
	case strings.HasPrefix(form, "20-F"), strings.HasPrefix(form, "40-F"):
		return "foreign"
	}
	return ""
}

func cell(values []string, i int) string {
	if i < len(values) {
		return values[i]
	}
	return ""
}

// acceptedUTC normalises SEC's acceptance time, which is UTC with
// milliseconds, to whole seconds.
func acceptedUTC(value string) string {
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return ""
	}
	return at.UTC().Format("2006-01-02T15:04:05Z")
}

func decodeEntry(entry *zip.File, into any) error {
	reader, err := entry.Open()
	if err != nil {
		return err
	}
	defer reader.Close()
	return json.NewDecoder(reader).Decode(into)
}
