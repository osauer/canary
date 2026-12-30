// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
)

func activationSettingsConn(t *testing.T, build rpc.SettingsBool) *dial.Conn {
	t.Helper()
	path := filepath.Join("/tmp", fmt.Sprintf("canary-activation-%d.sock", time.Now().UnixNano()))
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close(); _ = os.Remove(path) })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var req rpc.Request
		if json.NewDecoder(c).Decode(&req) != nil {
			return
		}
		if req.Method != rpc.MethodSettingsGet {
			return
		}
		result := rpc.PlatformSettings{Build: rpc.PlatformBuildSettings{TradingWritesAvailable: build}}
		raw, _ := json.Marshal(result)
		_ = json.NewEncoder(c).Encode(rpc.Response{ID: req.ID, Ok: true, Result: raw})
	}()
	conn, err := dial.Connect(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func decodeActivation(t *testing.T, raw json.RawMessage) clientActivation {
	t.Helper()
	var result struct {
		Client  clientActivation `json:"mcp_client"`
		Version string           `json:"daemon_version"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Version == "" {
		t.Fatal("daemon evidence was lost")
	}
	return result.Client
}

func TestMCPActivationRequiresVerifiedUpgradeAndMatchingBuild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		name, client, daemon string
		build                rpc.SettingsBool
		command              bool
	}{
		{"upgrade", "v3.23.1", "v3.23.0", rpc.SettingsBool{Value: mcpTradingBuild, Source: rpc.SettingsSourceBuild}, true},
		{"capability mismatch", "v3.23.1", "v3.23.0", rpc.SettingsBool{Value: !mcpTradingBuild, Source: rpc.SettingsSourceBuild}, false},
		{"unverified build", "v3.23.1", "v3.23.0", rpc.SettingsBool{}, false},
		{"newer daemon", "v3.23.1", "v3.24.0", rpc.SettingsBool{}, false},
		{"daemon development", "v3.23.1", "v3.23.0-4-gabcdef", rpc.SettingsBool{}, false},
		{"client development", "v3.23.1-dirty", "v3.23.0", rpc.SettingsBool{}, false},
		{"unknown version", "dev", "v3.23.0", rpc.SettingsBool{}, false},
		{"different major", "v4.0.0", "v3.23.0", rpc.SettingsBool{}, false},
		{"current", "v3.23.1", "v3.23.1", rpc.SettingsBool{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := activationSettingsConn(t, tc.build)
			raw, _ := json.Marshal(rpc.HealthResult{DaemonVersion: tc.daemon})
			got := decodeActivation(t, (&Server{version: tc.client}).statusWithActivation(t.Context(), conn, raw))
			if (got.RestartCommand != "") != tc.command {
				t.Fatalf("unexpected activation=%+v", got)
			}
		})
	}
}

// A bundle installed in Claude Desktop carries its own program and nothing
// updates it, so status tells its user when the daemon has moved ahead.
func TestMCPStatusTellsAnOutdatedExtensionToUpdate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bundled := filepath.Join(t.TempDir(), "Claude Extensions", "example.one", "server", "bin", "canary")
	for _, tc := range []struct {
		name, exe, client, daemon string
		notice                    bool
	}{
		{"behind the daemon", bundled, "v5.0.1", "v5.1.2", true},
		{"behind by a major version", bundled, "v4.9.0", "v5.1.2", true},
		{"equal", bundled, "v5.1.2", "v5.1.2", false},
		{"newer", bundled, "v5.1.2", "v5.0.1", false},
		{"newer by a major version", bundled, "v5.1.2", "v4.9.0", false},
		{"unknown version", bundled, "", "v5.1.2", false},
		{"development build", bundled, "v5.0.1-dirty", "v5.1.2", false},
		{"development daemon", bundled, "v5.0.1", "v5.1.2-4-gabcdef", false},
		{"unnamed development daemon", bundled, "v5.0.1", "dev", false},
		{"daemon ahead of any published release", bundled, "v5.0.1", "v5.1.0-rc.1", false},
		{"installed binary", "/usr/local/bin/canary", "v5.0.1", "v5.1.2", false},
		{"folder that only resembles it", "/opt/My Claude Extensions Old/canary", "v5.0.1", "v5.1.2", false},
		{"unknown path", "", "v5.0.1", "v5.1.2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := activationSettingsConn(t, rpc.SettingsBool{})
			raw, _ := json.Marshal(rpc.HealthResult{DaemonVersion: tc.daemon})
			srv := &Server{version: tc.client, executable: tc.exe}
			got := decodeActivation(t, srv.statusWithActivation(t.Context(), conn, raw)).UpdateNotice
			if (got != "") != tc.notice {
				t.Fatalf("notice = %q, want one: %v", got, tc.notice)
			}
			if !tc.notice {
				return
			}
			for _, want := range []string{tc.client, tc.daemon, "https://github.com/osauer/canary/releases/latest/download/canary.mcpb", "quit Claude Desktop"} {
				if !strings.Contains(got, want) {
					t.Fatalf("notice %q lacks %q", got, want)
				}
			}
		})
	}
}

func TestMCPActivationCommandPinsScopeAndQuotesPaths(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "bundle's binary")
	script := "#!/bin/sh\nprintf '%s\\n' \"$1\" \"$HOME\" \"${CANARY_SOCKET-unset}\" \"$CANARY_CONFIG\"\n"
	if err := os.WriteFile(exe, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "config ' $(touch SHOULD_NOT_EXIST).toml")
	values := map[string]string{"HOME": dir, "CANARY_CONFIG": config, "SYNTHETIC_SECRET": "must-not-appear"}
	command := activationCommand(exe, func(key string) string { return values[key] })
	if strings.Contains(command, "must-not-appear") {
		t.Fatal("credential escaped allowlist")
	}
	cmd := exec.Command("sh", "-c", command)
	cmd.Env = append(os.Environ(), "HOME=/wrong/home", "CANARY_SOCKET=/wrong/daemon.sock", "CANARY_CONFIG=/wrong/config")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("command failed: %v %s", err, out)
	}
	want := "restart\n" + dir + "\nunset\n" + config + "\n"
	if string(out) != want {
		t.Fatalf("scope changed: got %q want %q", out, want)
	}
	if activationCommand(exe, func(string) string { return "" }) != "" {
		t.Fatal("missing home must withhold command")
	}
}

func TestMCPReportingSetupGuidanceTargetsBundledExecutableWithoutHostRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv := &Server{version: "v3.52.2"}

	raw, _ := json.Marshal(rpc.ReportingStatusResult{
		SchemaVersion:   rpc.ReportingSchemaVersion,
		State:           rpc.ReportingStateActionRequired,
		Reason:          rpc.ReconReportReasonFlexDisabled,
		ManifestVersion: "canary-reporting-flex-v2",
		Broker:          rpc.ReportingBrokerStatus{State: rpc.ReconReportStateActionRequired, Reason: rpc.ReconReportReasonFlexDisabled, Reachability: rpc.ReportingReachabilityUnknown},
		Evidence:        rpc.ReportingEvidenceStatus{State: rpc.ReportingEvidenceNotReceived},
		Requirements:    []rpc.ReportingSectionRequirement{{Key: "equity", Label: "NAV", Status: "not_received", Fields: []string{"total"}}},
	})
	enriched := srv.withReportingSetupGuidance("canary_reporting", raw)
	var decoded struct {
		State string                  `json:"state"`
		Setup *reportingSetupGuidance `json:"mcp_setup"`
	}
	if err := json.Unmarshal(enriched, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Setup == nil || decoded.Setup.SetupTool != "canary_reporting_setup" || !strings.HasSuffix(decoded.Setup.SetupCommand, " setup reporting") || decoded.Setup.HostRestartRequired {
		t.Fatalf("unexpected mcp_setup = %+v", decoded.Setup)
	}
	if !strings.Contains(decoded.Setup.Guidance, "Never paste your Flex token") {
		t.Fatalf("guidance missing token safety warning: %q", decoded.Setup.Guidance)
	}

	// Current reporting status must not attach mcp_setup.
	currentRaw, _ := json.Marshal(rpc.ReportingStatusResult{
		SchemaVersion:   rpc.ReportingSchemaVersion,
		State:           rpc.ReportingStateCurrent,
		ManifestVersion: "canary-reporting-flex-v2",
		Local:           rpc.ReportingLocalStatus{Enabled: true, QueryConfigured: true, TokenFilePresent: true, TokenFilePrivate: true},
		Broker:          rpc.ReportingBrokerStatus{State: rpc.ReconReportStateCurrent, Reachability: rpc.ReportingReachabilityReachable},
		Evidence:        rpc.ReportingEvidenceStatus{State: rpc.ReportingEvidenceObserved, SchemaFingerprint: "flex_schema_0123456789abcdef"},
		Requirements:    []rpc.ReportingSectionRequirement{{Key: "equity", Label: "NAV", Status: "observed", Fields: []string{"total"}}},
	})
	unchanged := srv.withReportingSetupGuidance("canary_reporting", currentRaw)
	if strings.Contains(string(unchanged), `"mcp_setup"`) {
		t.Fatalf("current status unexpectedly included mcp_setup: %s", unchanged)
	}

	// FX unavailable due to unconfigured Flex also attaches mcp_setup.
	fxRaw := json.RawMessage(`{"state":"unavailable","reason":"reporting_authority_unavailable"}`)
	fxEnriched := srv.withReportingSetupGuidance("canary_reporting_fx", fxRaw)
	if !strings.Contains(string(fxEnriched), `"mcp_setup"`) {
		t.Fatalf("unconfigured FX result missing mcp_setup: %s", fxEnriched)
	}
}
