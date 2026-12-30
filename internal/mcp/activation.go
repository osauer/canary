// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/update"
)

type clientActivation struct {
	Version            string `json:"version"`
	ActivationRequired bool   `json:"activation_required"`
	RestartCommand     string `json:"restart_command,omitempty"`
	Guidance           string `json:"guidance,omitempty"`
	UpdateNotice       string `json:"update_notice,omitempty"`
}

type reportingSetupGuidance struct {
	SetupTool           string `json:"setup_tool,omitempty"`
	SetupCommand        string `json:"setup_command,omitempty"`
	GuideURL            string `json:"guide_url"`
	HostRestartRequired bool   `json:"host_restart_required"`
	Guidance            string `json:"guidance"`
}

const (
	reportingGuideURL  = "https://osauer.dev/canary/docs/start/reporting.html"
	extensionBundleURL = "https://github.com/osauer/canary/releases/latest/download/canary.mcpb"
)

// Status keeps the daemon's observations intact and adds this MCP process's
// version and explicit activation guidance. Reading never restarts a process.
func (s *Server) statusWithActivation(ctx context.Context, conn *dial.Conn, raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	var health rpc.HealthResult
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(raw, &health) != nil {
		return raw
	}
	info := clientActivation{Version: s.version, ActivationRequired: s.version != "" && health.DaemonVersion != "" && s.version != health.DaemonVersion}
	if info.ActivationRequired {
		var settings rpc.PlatformSettings
		if update.IsDevelopmentBuild(s.version) || !update.EvaluateAvailability(health.DaemonVersion, s.version).Available {
			info.Guidance = "MCP and daemon versions differ, but replacing the daemon with this MCP build is not a verified upgrade. Update the older installation to the intended release and recheck canary_status; do not downgrade the daemon."
		} else if err := rpc.Call(ctx, conn, api.SettingsGet, rpc.NoParams{}, &settings); err != nil || settings.Build.TradingWritesAvailable.Source != rpc.SettingsSourceBuild {
			info.Guidance = "MCP and daemon versions differ. The daemon build could not be verified. Use the updated installation matching the daemon's build to restart it, then recheck canary_status."
		} else if settings.Build.TradingWritesAvailable.Value != mcpTradingBuild {
			info.Guidance = "MCP and daemon versions differ and their trading capabilities differ. Update and restart the daemon from its matching build; do not replace a trading daemon with the standard MCPB binary. Then recheck canary_status."
		} else if exe, err := os.Executable(); err == nil {
			info.RestartCommand = activationCommand(exe, os.Getenv)
			if info.RestartCommand != "" {
				info.Guidance = "Run restart_command in your terminal to activate this installed version for the shared daemon, then recheck canary_status. This also refreshes an app already running in the selected scope."
			} else {
				info.Guidance = "The MCP home directory is unavailable, so a safe scoped restart command cannot be generated. Restart from the matching installation in its original environment and recheck canary_status."
			}
		} else {
			info.Guidance = "MCP and daemon versions differ. The embedded executable path is unavailable; restart from the updated matching installation and recheck canary_status."
		}
	}
	info.UpdateNotice = extensionUpdateNotice(s.executable, s.version, health.DaemonVersion)
	fields["mcp_client"], _ = json.Marshal(info)
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// extensionUpdateNotice says when this process is a Claude Desktop extension
// (canary.mcpb) older than the daemon it talks to. Nothing updates such a copy
// but its user. The daemon's version is the only yardstick: the release check
// lives in the paired app's memory and in `canary update`, and a tool call
// makes no network request of its own. An extension that started the daemon
// itself therefore gets no notice. Versions that cannot be ordered, and a
// daemon newer than anything published, give none either.
func extensionUpdateNotice(executable, version, daemonVersion string) string {
	if !slices.Contains(strings.Split(executable, string(filepath.Separator)), "Claude Extensions") {
		return ""
	}
	compared := update.EvaluateAvailability(version, daemonVersion)
	switch compared.State {
	case update.AvailabilityAvailable, update.AvailabilityDifferentMajor:
	default:
		return ""
	}
	if update.IsDevelopmentBuild(daemonVersion) || semver.Prerelease(compared.LatestVersion) != "" ||
		semver.Compare(compared.InstalledVersion, compared.LatestVersion) >= 0 {
		return ""
	}
	return fmt.Sprintf("Tell the user: the Canary extension in Claude Desktop is version %s, older than the Canary %s running on this computer, and it does not update itself. To update it, download %s, open the file with Claude Desktop and install it, then quit Claude Desktop completely and reopen it.",
		compared.InstalledVersion, compared.LatestVersion, extensionBundleURL)
}

func activationCommand(exe string, getenv func(string) string) string {
	return scopedExecutableCommand(exe, getenv, "restart")
}

func reportingSetupCommand(exe string, getenv func(string) string) string {
	return scopedExecutableCommand(exe, getenv, "setup", "reporting")
}

func scopedExecutableCommand(exe string, getenv func(string) string, args ...string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	parts := []string{"env"}
	scopeKeys := []string{"CANARY_SOCKET", "CANARY_CONFIG", "CANARY_LOG", "CANARY_APP_STATE_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"}
	for _, key := range scopeKeys {
		parts = append(parts, "-u", key)
	}
	if home := getenv("HOME"); home != "" {
		if abs, err := filepath.Abs(home); err == nil {
			home = abs
		}
		parts = append(parts, quote("HOME="+home))
	} else {
		return ""
	}
	// Only path scope is copied. Never expose provider keys or other credentials.
	for _, key := range scopeKeys {
		if value := getenv(key); value != "" {
			if abs, err := filepath.Abs(value); err == nil {
				value = abs
			}
			parts = append(parts, quote(key+"="+value))
		}
	}
	parts = append(parts, quote(exe))
	parts = append(parts, args...)
	return strings.Join(parts, " ")
}

// withReportingSetupGuidance attaches a read-only terminal setup command
// targeting this exact binary (including bundled Claude Desktop .mcpb installs
// not on PATH) whenever a statement-backed MCP tool reports missing or
// actionable IBKR Flex reporting configuration. Reading never writes config.
func (s *Server) withReportingSetupGuidance(toolName string, raw json.RawMessage) json.RawMessage {
	if !toolResultNeedsReportingSetup(toolName, raw) {
		return raw
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	info := reportingSetupGuidance{
		SetupTool:           reportingSetupTool.Name,
		GuideURL:            reportingGuideURL,
		HostRestartRequired: false,
		Guidance:            "Offer to call `canary_reporting_setup` so Canary opens its local browser setup window (no Terminal needed), or fall back to running setup_command in a terminal. Never paste your Flex token or account ID into chat. No Claude Desktop restart is needed afterwards; ask again once setup finishes.",
	}
	if exe, err := os.Executable(); err == nil {
		info.SetupCommand = reportingSetupCommand(exe, os.Getenv)
	}
	if info.SetupCommand == "" {
		info.Guidance = "Offer to call `canary_reporting_setup` so Canary opens its local browser setup window (no Terminal needed), or run `canary setup reporting` in a terminal. Never paste your Flex token or account ID into chat. No MCP host restart is needed afterwards."
	}
	fields["mcp_setup"], _ = json.Marshal(info)
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

func toolResultNeedsReportingSetup(toolName string, raw json.RawMessage) bool {
	switch toolName {
	case "canary_reporting", "canary_edge":
		var payload struct {
			State string `json:"state"`
		}
		return json.Unmarshal(raw, &payload) == nil && payload.State == rpc.ReportingStateActionRequired
	case "canary_reporting_fx":
		var payload struct {
			State  string `json:"state"`
			Reason string `json:"reason"`
		}
		return json.Unmarshal(raw, &payload) == nil && payload.State == "unavailable" && payload.Reason == "reporting_authority_unavailable"
	case "canary_reporting_performance":
		var payload struct {
			Evidence struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
			} `json:"evidence"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			return false
		}
		return isFlexSetupReason(payload.Evidence.Reason)
	case "canary_recon_status":
		var payload struct {
			Report struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
			} `json:"report"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			return false
		}
		return payload.Report.State == rpc.ReconReportStateActionRequired || isFlexSetupReason(payload.Report.Reason)
	default:
		return false
	}
}

func isFlexSetupReason(reason string) bool {
	switch reason {
	case rpc.ReconReportReasonFlexDisabled, rpc.ReconReportReasonQueryMissing,
		rpc.ReconReportReasonTokenMissing, rpc.ReconReportReasonTokenInvalid,
		rpc.ReconReportReasonTokenExpired, rpc.ReconReportReasonQueryInvalid,
		rpc.ReconReportReasonServiceInactive, rpc.ReconReportReasonIPRestricted,
		rpc.ReportingReasonTokenPermissions, rpc.ReportingReasonFlexQueryIncomplete,
		"reporting_authority_unavailable":
		return true
	default:
		return false
	}
}
