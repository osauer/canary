// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A minor or major release that follows its predecessor too soon is warned
// about with the figures a reader needs; everything else is silent.
func TestCadenceWarning(t *testing.T) {
	// Two lines interleave as they do in a real changelog: v4 maintenance
	// releases are the newest entries, and one of them is a minor.
	const lines = "## v4.7.0 — 2027-03-12 09:00 CET\n\n" +
		"## v5.1.1 — 2027-03-11 09:00 CET\n\n" +
		"## v5.1.0 — 2027-03-10 23:50 CET\n\n" +
		"## v5.0.0 — 2027-03-01 09:00 CET\n\n" +
		"## v4.6.0 — 2027-01-05 09:00 CET\n\n" +
		"## v4.0.0 — 2027-01-01 09:00 CET\n"
	for _, tc := range []struct {
		name, changelog, version, today string
		want                            []string // empty: silent
	}{
		{"minor after 3 days", lines, "v5.2.0", "2027-03-13", []string{"v5.2.0", "v5.1.0", "2027-03-10", "3 days", "at least 7 days"}},
		{"minor after 1 day", lines, "v5.2.0", "2027-03-11", []string{"1 day after", "at least 7 days"}},
		{"minor after 6 days", lines, "v5.2.0", "2027-03-16", []string{"6 days"}},
		{"minor after 7 days", lines, "v5.2.0", "2027-03-17", nil},
		{"minor after 8 days", lines, "v5.2.0", "2027-03-18", nil},
		{"minor after a major", "## v5.0.0 — 2027-03-01 09:00 CET\n", "v5.1.0", "2027-03-03", []string{"v5.0.0", "2027-03-01", "2 days"}},
		{"its own entry does not count", "## v5.2.0 — 2027-03-13 09:00 CET\n\n" + lines, "v5.2.0", "2027-03-13", []string{"v5.1.0", "3 days"}},
		{"major after 30 days", lines, "v6.0.0", "2027-03-31", []string{"v6.0.0", "v5.0.0", "2027-03-01", "30 days", "at least 90 days"}},
		{"major after 89 days", lines, "v6.0.0", "2027-05-29", []string{"89 days"}},
		{"major after 90 days", lines, "v6.0.0", "2027-05-30", nil},
		{"major after 91 days", lines, "v6.0.0", "2027-05-31", nil},
		{"a patch", lines, "v5.1.2", "2027-03-11", nil},
		{"a pre-release", lines, "v5.2.0-rc.1", "2027-03-11", nil},
		{"a maintenance minor counts its own line", lines, "v4.8.0", "2027-03-14", []string{"v4.7.0", "2 days"}},
		{"another line's release does not count", "## v4.7.0 — 2027-03-12 09:00 CET\n\n## v5.1.0 — 2027-03-01 09:00 CET\n", "v5.2.0", "2027-03-13", nil},
		{"a pre-release entry does not count", "## v5.2.0-rc.1 — 2027-03-12 09:00 CET\n\n## v5.1.0 — 2027-03-01 09:00 CET\n", "v5.2.0", "2027-03-13", nil},
		{"first major", "## v1.0.0 — 2027-03-01 09:00 CET\n", "v1.0.0", "2027-03-01", nil},
		{"no earlier minor or major of the line", "## v4.7.0 — 2027-03-12 09:00 CET\n", "v5.1.0", "2027-03-13", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cadenceWarning(tc.changelog, tc.version, tc.today)
			if err != nil {
				t.Fatal(err)
			}
			if (got == "") != (len(tc.want) == 0) {
				t.Fatalf("warning %q, want parts %q", got, tc.want)
			}
			for _, part := range tc.want {
				if !strings.Contains(got, part) {
					t.Errorf("warning %q lacks %q", got, part)
				}
			}
		})
	}
}

// The command prints the warning and still exits zero; a version or a file it
// cannot read is an error, never a silent pass.
func TestCadenceCommandWarnsAndExitsZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CHANGELOG.md")
	today := time.Now().Format("2006-01-02")
	if err := os.WriteFile(path, []byte("## v5.1.0 — "+today+" 00:00 CET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if code := run([]string{"cadence", "--path", path, "v5.2.0"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "WARNING") {
		t.Fatalf("exit %d, output %q, errors %q; want 0 and a warning", code, out.String(), errOut.String())
	}
	for _, args := range [][]string{
		{"cadence"},
		{"cadence", "--path", path, "5.2"},
		{"cadence", "--path", path + ".missing", "v5.2.0"},
	} {
		if code := run(args, &out, &errOut); code == 0 {
			t.Errorf("%q exited zero", args)
		}
	}
}

// A patch does not wait for the weekly release, so its entry tells the reader
// why. Only the entry being released is judged.
func TestPatchEntrySaysWhyItCouldNotWait(t *testing.T) {
	entry := func(version, first string) string {
		return canonicalChangelogPreamble + "\n\n## " + version + " — 2027-03-12 09:00 CET\n\n### What's new\n\n" + first +
			"- Something else.\n\n### Fixed\n\n- A fault.\n\n## v5.1.1 — 2027-03-10 09:00 CET\n\n### What's new\n\n- This release could not wait: safety.\n"
	}
	for _, tc := range []struct {
		name, version, first string
		historical, ok       bool
	}{
		{"safety", "v5.1.2", "- This release could not wait: safety.\n", false, true},
		{"security, with detail", "v5.1.2", "- This release could not wait: security. Update now.\n", false, true},
		{"data loss", "v5.1.2", "- This release could not wait: data loss.\n", false, true},
		{"broker compatibility", "v5.1.2", "- This release could not wait: broker compatibility.\n", false, true},
		{"no line; the one of the entry beneath does not count", "v5.1.2", "", false, false},
		{"another reason", "v5.1.2", "- This release could not wait: speed.\n", false, false},
		{"no line in an old tag", "v5.1.2", "", true, true},
		{"a minor needs none", "v5.2.0", "", false, true},
		{"a pre-release needs none", "v5.2.0-rc.1", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "CHANGELOG.md")
			if err := os.WriteFile(path, []byte(entry(tc.version, tc.first)), 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkChangelogEntry(path, tc.version, tc.historical, "2027-03-12")
			if (err == nil) != tc.ok {
				t.Fatalf("got %v, want ok %v", err, tc.ok)
			}
			if err == nil {
				return
			}
			for _, part := range []string{"- This release could not wait: <reason>.", "What's new", "safety, security, data loss, broker compatibility"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("message %q lacks %q", err, part)
				}
			}
		})
	}
}
