// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/osauer/canary/v5/internal/earningsdates"
)

// publishedURL is where the site serves the list; a variable so the tests
// can serve it locally.
var publishedURL = "https://osauer.dev/canary/" + earningsdates.ListPath

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: earnings-list build|backtest [flags]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	flags := flag.NewFlagSet("earnings-list "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	archivePath := flags.String("archive", "", "read this downloaded copy of SEC's archive instead of fetching it")
	var err error
	switch args[0] {
	case "build":
		out := flags.String("out", "", "where to write the list")
		refresh := flags.Bool("refresh", false, "read SEC when its archive is newer than the published list")
		replace := flags.Bool("replace", false, "with -refresh: publish the new list even when it lost history against the published one")
		if flags.Parse(args[1:]) != nil {
			return 2
		}
		if *out == "" || (*replace && !*refresh) {
			fmt.Fprintln(stderr, "earnings-list build: -out is required, and -replace needs -refresh")
			return 2
		}
		mode := carry
		switch {
		case *replace:
			mode = replaceList
		case *refresh:
			mode = refreshList
		}
		err = build(ctx, stdout, *out, mode, *archivePath, time.Now().UTC())
	case "backtest":
		if flags.Parse(args[1:]) != nil {
			return 2
		}
		err = backtest(ctx, stdout, *archivePath)
	default:
		fmt.Fprintf(stderr, "earnings-list: unknown command %q\n", args[0])
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "earnings-list: %v\n", err)
		return 1
	}
	return 0
}

// fetchPublished downloads the list now on the site. A site without one
// returns nil and no error; any other failure is an error, so a run that
// cannot see the published list never replaces it blind.
func fetchPublished(ctx context.Context) ([]byte, *earningsdates.List, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, publishedURL, nil)
	if err != nil {
		return nil, nil, err
	}
	response, err := shortClient.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("published list: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return nil, nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("published list: %s", response.Status)
	}
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("published list: %w", err)
	}
	var list earningsdates.List
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, nil, fmt.Errorf("published list: %w", err)
	}
	if err := list.Check(time.Now()); err != nil {
		return nil, nil, fmt.Errorf("published list: %w", err)
	}
	return raw, &list, nil
}

// buildMode says how far a run may go.
type buildMode int

const (
	// carry writes the published list back and never contacts SEC.
	carry buildMode = iota
	// refreshList builds a new list when SEC's archive is newer, and keeps
	// the published one when the new list lost history.
	refreshList
	// replaceList is refreshList that publishes the new list even when it
	// lost history: the repair, from a manual run, for a refusal that is
	// SEC's own correction.
	replaceList
)

func build(ctx context.Context, stdout io.Writer, out string, mode buildMode, archivePath string, now time.Time) error {
	publishedRaw, published, err := fetchPublished(ctx)
	if err != nil {
		return err
	}
	if mode == carry {
		if published == nil {
			fmt.Fprintln(stdout, "earnings-list: the site has no list yet; the next scheduled run builds one")
			return nil
		}
		fmt.Fprintf(stdout, "earnings-list: carried the published list forward (filings through %s)\n", published.FilingsThrough)
		return writeFile(out, publishedRaw)
	}

	var modified time.Time
	if archivePath != "" {
		info, err := os.Stat(archivePath)
		if err != nil {
			return err
		}
		modified = info.ModTime().UTC()
	} else {
		if modified, err = archiveModified(ctx); err != nil {
			return err
		}
	}
	if published != nil && !modified.After(published.ArchiveModified) {
		fmt.Fprintf(stdout, "earnings-list: SEC's archive (%s) is not newer than the published list; carried it forward\n", modified.Format(time.RFC3339))
		return writeFile(out, publishedRaw)
	}

	companies, err := tickerMap(ctx)
	if err != nil {
		return err
	}
	if archivePath == "" {
		path, downloaded, err := downloadArchive(ctx)
		if err != nil {
			return err
		}
		defer os.Remove(path)
		archivePath, modified = path, downloaded
	}
	source, err := openArchive(archivePath)
	if err != nil {
		return err
	}
	defer source.Close()

	next, missing, err := assemble(source, companies)
	if err != nil {
		return err
	}
	next.BuiltAt = now.Truncate(time.Second)
	next.ArchiveModified = modified
	if err := next.Check(now); err != nil {
		return fmt.Errorf("new list: %w", err)
	}

	if published != nil {
		comparison := earningsdates.Compare(published, next)
		next.DroppedReleases = comparison.Dropped
		fmt.Fprintf(stdout, "earnings-list: against the published list: %d of %d companies remain, %d lost a release, %d releases dropped\n",
			comparison.Remaining, comparison.Previous, comparison.LostRelease, comparison.Dropped)
		if err := comparison.Acceptable(); err != nil && mode == replaceList {
			fmt.Fprintf(stdout, "earnings-list: replacing the published list although %v\n", err)
		} else if err != nil {
			if writeErr := writeFile(out, publishedRaw); writeErr != nil {
				return errors.Join(err, writeErr)
			}
			return fmt.Errorf("new list refused, the published list stays: %w", err)
		}
	}

	encoded, err := json.Marshal(next)
	if err != nil {
		return err
	}
	releases, measured := 0, 0
	for _, c := range next.Companies {
		releases += len(c.Releases)
		if c.Measured {
			measured++
		}
	}
	fmt.Fprintf(stdout, "earnings-list: %d companies (%d not in SEC's archive, %d measured), %d releases, filings through %s, archive of %s, %d bytes\n",
		len(next.Companies), missing, measured, releases, next.FilingsThrough, modified.Format(time.RFC3339), len(encoded))
	return writeFile(out, encoded)
}

// assemble reads every company's whole history from the archive, judges
// whether it is measured, and keeps its latest
// releases. A company the ticker map lists and the archive lacks is counted
// and left out.
func assemble(source *archive, companies []company) (*earningsdates.List, int, error) {
	list := &earningsdates.List{
		SchemaVersion: earningsdates.SchemaVersion,
		Source:        earningsdates.Source,
	}
	missing := 0
	for _, c := range companies {
		read, err := source.read(c.cik, "")
		if errors.Is(err, errNotInArchive) {
			missing++
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		list.FilingsThrough = max(list.FilingsThrough, read.newest)
		releases := earningsdates.Releases(read.filings)
		var misses []int
		for _, score := range earningsdates.Scores(releases, read.category, earningsdates.Weekdays) {
			misses = append(misses, score.Miss)
		}
		latest := releases[max(0, len(releases)-earningsdates.PublishedReleases):]
		if latest == nil {
			latest = []earningsdates.Release{}
		}
		list.Companies = append(list.Companies, earningsdates.Company{
			CIK:           c.cik,
			Symbols:       c.symbols,
			Exchange:      c.exchange,
			Category:      read.category,
			ForeignIssuer: read.foreign,
			Measured:      earningsdates.Measured(misses),
			Releases:      latest,
		})
	}
	sortCompanies(list.Companies)
	return list, missing, nil
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		data = append(data, '\n')
	}
	return os.WriteFile(path, data, 0o644)
}
