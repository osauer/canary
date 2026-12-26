// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	pluginManifestPath = "claude-plugin/.claude-plugin/plugin.json"
	sessionHookPath    = "claude-plugin/hooks/session-start.sh"
	landingPagePath    = "site/index.html"
)

var (
	stampVersionRE        = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	jsonVersionStampRE    = regexp.MustCompile(`"version": "([^"]*)"`)
	placeholderStampRE    = regexp.MustCompile(`placeholder: "(v[0-9]+\.[0-9]+\.[0-9]+[^"]*)"`)
	softwareVersionRE     = regexp.MustCompile(`"softwareVersion": "([^"]*)"`)
	landingDateModifiedRE = regexp.MustCompile(`"dateModified": "([0-9]{4}-[0-9]{2}-[0-9]{2})"`)
)

// stampedFile is one file with its text before and after stamping.
type stampedFile struct {
	rel, note     string
	mode          os.FileMode
	before, after []byte
}

func (f stampedFile) changed() bool { return !bytes.Equal(f.before, f.after) }

func cmdStamp(args []string, stdout io.Writer) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: release-check stamp vX.Y.Z")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := stampVersion(root, args[0], time.Now().Format("2006-01-02"), stdout); err != nil {
		return 1, err
	}
	return 0, nil
}

// stampVersion sets every mechanical version stamp under root to version. It
// works out all the new texts before it writes the first, so a missing or
// ambiguous stamp leaves the tree as it was.
func stampVersion(root, version, today string, stdout io.Writer) error {
	// The gates disagree on where a prerelease suffix belongs, so none is stamped.
	if !stampVersionRE.MatchString(version) {
		return fmt.Errorf("version must look like vX.Y.Z, without a suffix (got %s)", version)
	}
	if err := checkMajor(version, filepath.Join(root, "go.mod")); err != nil {
		return err
	}
	files, err := planStamps(root, version, today)
	if err != nil {
		return fmt.Errorf("%w; nothing was written", err)
	}
	if err := writeStamps(root, files); err != nil {
		return err
	}

	for _, f := range files {
		state := "unchanged"
		if f.changed() {
			state = "stamped"
		}
		fmt.Fprintf(stdout, "%-9s  %s%s\n", state, f.rel, f.note)
		if f.rel == sessionHookPath && f.changed() {
			fmt.Fprintln(stdout, "           ^ a code edit: commit it and pass `make check` before the release starts")
		}
	}
	fmt.Fprintf(stdout, "\nStill by hand for %s:\n", version)
	fmt.Fprintln(stdout, "  CHANGELOG.md   the version heading, its date and the entry")
	fmt.Fprintln(stdout, "  site/llms.txt  the \"Updated: ... Current release:\" line")
	if !isPatchRelease(version) {
		fmt.Fprintf(stdout, "  site/llms.txt  a paragraph that opens \"Version %s \"\n", releaseMajorMinor(version))
	}
	return nil
}

func isPatchRelease(version string) bool { return !strings.HasSuffix(version, ".0") }

func releaseMajorMinor(version string) string {
	mm, _ := majorMinor(strings.TrimPrefix(version, "v"))
	return mm
}

func readStampFile(root, rel string) (stampedFile, error) {
	path := filepath.Join(root, rel)
	if err := checkRegularNonSymlink(path); err != nil {
		return stampedFile{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return stampedFile{}, err
	}
	raw, err := os.ReadFile(path)
	return stampedFile{rel: rel, mode: info.Mode().Perm(), before: raw, after: raw}, err
}

func planStamps(root, version, today string) ([]stampedFile, error) {
	plain := strings.TrimPrefix(version, "v")
	var files []stampedFile
	for _, m := range []struct {
		rel    string
		parent string // the object that holds "version"; empty for the document itself
	}{
		{pluginManifestPath, ""},
		{"server.json", ""},
		{"packaging/npm/canary-mcp/package.json", ""},
		{"site/mcp-server.json", ""},
		{"site/.well-known/mcp/server-card.json", "serverInfo"},
	} {
		doc, err := readJSONObject(filepath.Join(root, m.rel))
		if err != nil {
			return nil, err
		}
		if m.parent != "" {
			doc, _ = doc[m.parent].(map[string]any)
		}
		f, err := readStampFile(root, m.rel)
		if err != nil {
			return nil, err
		}
		var old string
		if f.after, old, err = replaceStamp(f.before, jsonVersionStampRE, plain); err != nil {
			return nil, fmt.Errorf("%s: %w", m.rel, err)
		}
		// The text replaced must be the field that is published, not a
		// "version" belonging to some other object.
		if old == "" || jsonStringField(doc, "version") != old {
			return nil, fmt.Errorf("%s: its only \"version\" text is not the version field that is published", m.rel)
		}
		files = append(files, f)
	}

	form, err := readStampFile(root, ".github/ISSUE_TEMPLATE/bug_report.yml")
	if err != nil {
		return nil, err
	}
	if form.after, _, err = replaceStamp(form.before, placeholderStampRE, version); err != nil {
		return nil, fmt.Errorf("%s: %w", form.rel, err)
	}
	files = append(files, form)

	// checkHookVersion compares major.minor only, so a patch release leaves the
	// hook, which is code, alone.
	hook, err := readStampFile(root, sessionHookPath)
	if err != nil {
		return nil, err
	}
	hookText, oldHook, err := replaceStamp(hook.before, hookFallbackSemverRE, plain)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", hook.rel, err)
	}
	if mm, ok := majorMinor(oldHook); !ok || mm != releaseMajorMinor(version) {
		hook.after = hookText
	} else {
		hook.note = " (already " + mm + "; only major.minor counts)"
	}
	files = append(files, hook)

	if isPatchRelease(version) {
		return files, nil
	}
	page, err := readStampFile(root, landingPagePath)
	if err != nil {
		return nil, err
	}
	pageText, oldPage, err := replaceStamp(page.before, softwareVersionRE, plain)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", page.rel, err)
	}
	pageText, _, err = replaceStamp(pageText, landingDateModifiedRE, today)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", page.rel, err)
	}
	// The page's date moves with its version, so a second run on a later day
	// changes nothing.
	if oldPage != plain {
		page.after = pageText
		page.note = " (softwareVersion, dateModified)"
	}
	return append(files, page), nil
}

// replaceStamp replaces the first group of re's only match in text and returns
// the value it held.
func replaceStamp(text []byte, re *regexp.Regexp, value string) (out []byte, old string, err error) {
	matches := re.FindAllSubmatchIndex(text, -1)
	if len(matches) != 1 {
		return nil, "", fmt.Errorf("expected exactly one stamp matching %s, found %d", re, len(matches))
	}
	start, end := matches[0][2], matches[0][3]
	return bytes.Join([][]byte{text[:start], []byte(value), text[end:]}, nil), string(text[start:end]), nil
}

// writeStamps writes the changed files and puts back the ones already written
// when a later one fails.
func writeStamps(root string, files []stampedFile) error {
	for i, f := range files {
		if !f.changed() {
			continue
		}
		err := atomicWriteRegular(filepath.Join(root, f.rel), f.after, f.mode)
		if err == nil {
			continue
		}
		err = fmt.Errorf("write %s: %w", f.rel, err)
		for _, done := range files[:i] {
			if !done.changed() {
				continue
			}
			if undo := atomicWriteRegular(filepath.Join(root, done.rel), done.before, done.mode); undo != nil {
				err = errors.Join(err, fmt.Errorf("restore %s: %w", done.rel, undo))
			}
		}
		return err
	}
	return nil
}
