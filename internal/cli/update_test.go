// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	selfupdate "github.com/osauer/canary/v4/internal/update"
)

func TestRunUpdateCoreRefusesDevelopmentBuildAndStableDowngrades(t *testing.T) {
	t.Parallel()
	for _, installed := range []string{"v3.0.1-39-g7b62a7d4", "v2.8.5-0.20260813190449-dcc9af72fc6b+dirty", "v3.1.0"} {
		t.Run(installed, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			installedCalled := false
			opts := updateOptions{
				installedVersion: installed,
				noRestart:        true,
				out:              &stdout,
				err:              &stderr,
			}
			exit := runUpdateCore(
				context.Background(),
				&opts,
				func(context.Context, string) (*selfupdate.Release, error) {
					return &selfupdate.Release{TagName: "v3.0.1"}, nil
				},
				func(context.Context, *selfupdate.Plan) error {
					installedCalled = true
					return nil
				},
				nil,
			)
			if exit != 0 || installedCalled || stderr.Len() != 0 {
				t.Fatalf("exit=%d installed=%t stderr=%q", exit, installedCalled, stderr.String())
			}
			if got := stdout.String(); !strings.Contains(got, "no update is offered") && !strings.Contains(got, "refusing to downgrade") {
				t.Fatalf("output=%q, want fail-closed explanation", got)
			}
		})
	}
}

// `canary update` stays on the installed major. When a later major line has a
// stable release, every outcome names it and says how to move; without one
// the output is unchanged.
func TestRunUpdateCoreNamesNewerMajor(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		installed, latest, newerMajor string
		check                         bool
		wantNotice                    bool
	}{
		"current":            {installed: "v3.1.0", latest: "v3.1.0", newerMajor: "v4.0.0", wantNotice: true},
		"check with update":  {installed: "v3.0.0", latest: "v3.1.0", newerMajor: "v4.0.0", check: true, wantNotice: true},
		"current, no newer":  {installed: "v3.1.0", latest: "v3.1.0"},
		"check, no newer":    {installed: "v3.0.0", latest: "v3.1.0", check: true},
		"development, newer": {installed: "v3.0.1-39-g7b62a7d4", latest: "v3.1.0", newerMajor: "v4.0.0", wantNotice: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			opts := updateOptions{installedVersion: tc.installed, check: tc.check, noRestart: true, out: &stdout, err: &stderr}
			exit := runUpdateCore(
				context.Background(),
				&opts,
				func(context.Context, string) (*selfupdate.Release, error) {
					return &selfupdate.Release{TagName: tc.latest, NewerMajor: tc.newerMajor}, nil
				},
				func(context.Context, *selfupdate.Plan) error {
					t.Fatal("install must not run")
					return nil
				},
				nil,
			)
			if exit != 0 || stderr.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q", exit, stderr.String())
			}
			got := stdout.String()
			named := strings.Contains(got, "v4.0.0") && strings.Contains(got, "new major version") && strings.Contains(got, "https://osauer.dev/canary/docs/start/updating.html#moving-to-a-new-major-version")
			if named != tc.wantNotice || !tc.wantNotice && strings.Contains(got, "major version") {
				t.Fatalf("output=%q, want newer-major notice=%t", got, tc.wantNotice)
			}
		})
	}
}

// A binary whose major line has left GitHub's release list is told so, and
// told which newer line to install, instead of a network error.
func TestRunUpdateCoreOffListMajorNamesNewerMajor(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	opts := updateOptions{installedVersion: "v2.8.4", check: true, out: &stdout, err: &stderr}
	exit := runUpdateCore(
		context.Background(),
		&opts,
		func(context.Context, string) (*selfupdate.Release, error) {
			return nil, &selfupdate.NoReleaseOnMajorError{Major: "v2", NewerMajor: "v3.56.1"}
		},
		nil,
		nil,
	)
	if exit != 1 {
		t.Fatalf("exit=%d, want 1", exit)
	}
	if got := stderr.String(); strings.Contains(got, "could not reach") || !strings.Contains(got, "v2") {
		t.Fatalf("stderr=%q, want the missing v2 line named, not a network failure", got)
	}
	if got := stdout.String(); !strings.Contains(got, "v3.56.1") || !strings.Contains(got, majorUpdateGuideURL) {
		t.Fatalf("stdout=%q, want the newer-major notice", got)
	}
}

// The notice is the last line on every outcome, an install that stops
// part-way included: here the release has no asset for this host.
func TestRunUpdateCoreNamesNewerMajorWhenInstallStops(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	opts := updateOptions{installedVersion: "v3.0.0", noRestart: true, out: &stdout, err: &stderr}
	exit := runUpdateCore(
		context.Background(),
		&opts,
		func(context.Context, string) (*selfupdate.Release, error) {
			return &selfupdate.Release{TagName: "v3.1.0", NewerMajor: "v4.0.0"}, nil
		},
		func(context.Context, *selfupdate.Plan) error {
			t.Fatal("install must not run without an asset")
			return nil
		},
		nil,
	)
	if exit != 1 || !strings.Contains(stderr.String(), "no release asset") {
		t.Fatalf("exit=%d stderr=%q, want the missing-asset stop", exit, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "v4.0.0") || !strings.Contains(got, majorUpdateGuideURL) {
		t.Fatalf("stdout=%q, want the newer-major notice", got)
	}
}
