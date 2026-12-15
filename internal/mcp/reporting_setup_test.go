// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReportingSetupToolSafetyBoundaryAndMonitorExclusion(t *testing.T) {
	tool, ok := lookupTool("canary_reporting_setup")
	if !ok {
		t.Fatal("missing canary_reporting_setup")
	}
	if tool.ReadOnlyHint == nil || *tool.ReadOnlyHint {
		t.Fatal("canary_reporting_setup must set ReadOnlyHint=false so MCP hosts ask human confirmation")
	}
	if !tool.DaemonOptional {
		t.Fatal("canary_reporting_setup must be DaemonOptional so setup works before the daemon starts")
	}
	if strings.Contains(string(tool.JSONSchema), "token") || strings.Contains(string(tool.JSONSchema), "query") {
		t.Fatalf("canary_reporting_setup schema must accept no credentials: %s", tool.JSONSchema)
	}
	for _, visible := range (&Server{profile: ProfileMonitor}).visibleTools() {
		if visible.Name == "canary_reporting_setup" {
			t.Fatal("canary_reporting_setup escaped into monitor profile")
		}
	}
	desc := strings.ToLower(tool.Description)
	for _, phrase := range []string{"127.0.0.1", "canary_reporting", "never ask the user to paste", "no parameters", "no claude desktop restart"} {
		if !strings.Contains(desc, phrase) {
			t.Errorf("description missing %q: %s", phrase, tool.Description)
		}
	}
}

func TestLaunchReportingSetupWindowOpenedOmitsNonceAndFiltersEnv(t *testing.T) {
	dir := t.TempDir()
	envOut := filepath.Join(dir, "env.txt")
	fakeBin := filepath.Join(dir, "fake-canary")
	script := "#!/bin/sh\n" +
		"env > '" + envOut + "'\n" +
		"printf '{\"url\":\"http://127.0.0.1:45678/?s=secret-nonce-123\",\"opened\":true,\"expires_in_seconds\":600}\\n'\n" +
		"sleep 30\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	origExe := reportingSetupExecutable
	reportingSetupExecutable = func() (string, error) { return fakeBin, nil }
	t.Cleanup(func() {
		reportingSetupExecutable = origExe
		stopActiveReportingSetup()
	})
	t.Setenv("HOME", dir)
	t.Setenv("SYNTHETIC_HOST_API_KEY", "must-not-leak")

	raw, err := launchReportingSetupWindow(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var res reportingSetupLaunchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Opened {
		t.Fatalf("expected opened=true, got %+v", res)
	}
	if res.URL != "" || strings.Contains(string(raw), "secret-nonce-123") {
		t.Fatalf("opened setup leaked one-time nonce URL into MCP result: %s", raw)
	}
	if res.HostRestartRequired {
		t.Fatalf("expected host_restart_required=false, got %+v", res)
	}
	capturedEnv, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(capturedEnv), "must-not-leak") {
		t.Fatal("unrelated MCP host secret leaked into setup subprocess environment")
	}
}

func TestLaunchReportingSetupWindowFallbackReturnsLoopbackURLAndRejectsRemote(t *testing.T) {
	dir := t.TempDir()
	fallbackBin := filepath.Join(dir, "fake-fallback")
	if err := os.WriteFile(fallbackBin, []byte("#!/bin/sh\nprintf '{\"url\":\"http://127.0.0.1:45679/?s=nonce-abc\",\"opened\":false,\"expires_in_seconds\":600}\\n'\nsleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	origExe := reportingSetupExecutable
	reportingSetupExecutable = func() (string, error) { return fallbackBin, nil }
	t.Cleanup(func() {
		reportingSetupExecutable = origExe
		stopActiveReportingSetup()
	})

	raw, err := launchReportingSetupWindow(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var res reportingSetupLaunchResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Opened || res.URL != "http://127.0.0.1:45679/?s=nonce-abc" {
		t.Fatalf("unexpected fallback result: %+v", res)
	}

	// Non-loopback URL must be rejected.
	badBin := filepath.Join(dir, "fake-bad")
	if err := os.WriteFile(badBin, []byte("#!/bin/sh\nprintf '{\"url\":\"http://0.0.0.0:45679/?s=nonce-abc\",\"opened\":false,\"expires_in_seconds\":600}\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	reportingSetupExecutable = func() (string, error) { return badBin, nil }
	if _, err := launchReportingSetupWindow(t.Context()); err == nil {
		t.Fatal("non-loopback setup URL was accepted")
	}
}

// The helper restarts the daemon, so it carries the variables that decide
// the daemon's scope and feeds; unrelated host variables stay out.
func TestReportingSetupEnvCarriesWhatADaemonRestartNeeds(t *testing.T) {
	host := map[string]string{
		"HOME":                            "/home/u",
		"CANARY_SPX_MEMBERS_AUTO_REFRESH": "0",
		"HTTPS_PROXY":                     "http://proxy.example:3128",
		"TZ":                              "Europe/Berlin",
		"UNRELATED_HOST_SECRET":           "x",
	}
	env := reportingSetupSafeEnv(func(key string) string { return host[key] })
	for _, want := range []string{"CANARY_SPX_MEMBERS_AUTO_REFRESH=0", "HTTPS_PROXY=http://proxy.example:3128", "TZ=Europe/Berlin"} {
		if !slices.Contains(env, want) {
			t.Errorf("helper environment lacks %s", want)
		}
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "UNRELATED_HOST_SECRET=") {
			t.Error("an unrelated host variable reached the helper")
		}
	}
	seen := map[string]bool{}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if seen[key] {
			t.Errorf("%s is passed twice", key)
		}
		seen[key] = true
	}
}
