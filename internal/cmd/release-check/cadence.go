// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

const (
	// minorReleaseGapDays keeps feature releases to a weekly pace, so users
	// can trust an update and are not asked to install one every day.
	minorReleaseGapDays = 7
	// majorReleaseGapDays gives users a quarter on a major version before the
	// next one asks them to move by hand.
	majorReleaseGapDays = 90

	// patchReasonLead opens the What's new bullet in which a patch says why it
	// did not wait, and patchReasons are the words that may follow: the same
	// reasons for which an older line still gets a release.
	patchReasonLead = "- This release could not wait: "
	patchReasons    = "safety, security, data loss, broker compatibility"
)

var patchReasonRE = regexp.MustCompile(`^` + regexp.QuoteMeta(patchReasonLead) +
	`(?:` + strings.ReplaceAll(patchReasons, ", ", "|") + `)\.(?: |$)`)

// cmdCadence warns when a minor or major release follows the previous one too
// soon. The warning stops nothing: only bad input exits non-zero.
func cmdCadence(args []string, stdout io.Writer) (int, error) {
	path := "CHANGELOG.md"
	if len(args) == 3 && args[0] == "--path" {
		path, args = args[1], args[2:]
	}
	if len(args) != 1 {
		return 2, errors.New("usage: release-check cadence [--path CHANGELOG.md] vX.Y.Z")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 1, err
	}
	warning, err := cadenceWarning(string(raw), args[0], time.Now().Format(time.DateOnly))
	if err != nil {
		return 1, err
	}
	if warning != "" {
		fmt.Fprintln(stdout, warning)
	}
	return 0, nil
}

// cadenceWarning is the warning for releasing version today, or "" when there
// is none. A minor is measured from the newest earlier minor or major of its
// own major line, a major from the previous major. The changelog's headings
// give the dates. Patches, pre-releases and a release with no predecessor in
// the changelog are not judged.
func cadenceWarning(changelog, version, today string) (string, error) {
	if !releaseVersionRE.MatchString(version) {
		return "", fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	if semver.Prerelease(version) != "" || isPatchRelease(version) {
		return "", nil
	}
	major := semver.MajorMinor(version) == semver.Major(version)+".0"
	kind, before, gap := "minor", "minor or major", minorReleaseGapDays
	if major {
		kind, before, gap = "major", "major", majorReleaseGapDays
	}

	var prev, prevDate string
	for line := range strings.SplitSeq(changelog, "\n") {
		m := changelogHeadingFullRE.FindStringSubmatch(line)
		if m == nil || isPatchRelease(m[1]) || semver.Compare(m[1], version) >= 0 {
			continue
		}
		if major && semver.MajorMinor(m[1]) != semver.Major(m[1])+".0" ||
			!major && semver.Major(m[1]) != semver.Major(version) {
			continue
		}
		if prev == "" || semver.Compare(m[1], prev) > 0 {
			prev, prevDate = m[1], m[3][:len(time.DateOnly)]
		}
	}
	if prev == "" {
		return "", nil
	}
	from, err := time.Parse(time.DateOnly, prevDate)
	if err != nil {
		return "", fmt.Errorf("%s heading: %w", prev, err)
	}
	to, err := time.Parse(time.DateOnly, today)
	if err != nil {
		return "", err
	}
	days := int(to.Sub(from).Hours() / 24)
	if days >= gap {
		return "", nil
	}
	unit := "days"
	if days == 1 {
		unit = "day"
	}
	return fmt.Sprintf("WARNING: %s comes %d %s after %s (%s). A %s release follows the previous %s release by at least %d days.\n"+
		"         This stops nothing. Wait until %s, or say in the go/no-go why not.",
		version, days, unit, prev, prevDate, kind, before, gap, from.AddDate(0, 0, gap).Format(time.DateOnly)), nil
}
