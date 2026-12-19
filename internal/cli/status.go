// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/config"
	"github.com/osauer/canary/v3/internal/dial"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/internal/rpc/api"
)

// handshakeWaitBudget bounds how long `canary status` waits for the daemon's
// IB Gateway handshake to land. The daemon publishes a bounded connection
// error when TCP succeeds but the API handshake does not; this larger budget
// also covers TLS fallback and slow healthy gateways.
const handshakeWaitBudget = 25 * time.Second

// handshakePollInterval is the cadence at which `status` re-asks the
// daemon for its health snapshot during the wait.
const handshakePollInterval = 500 * time.Millisecond

func runStatus(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "status")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	gatewayDiagnostics := fs.Bool("details", false, "add the broker's API settings, read on a separate short-lived connection")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	var res rpc.HealthResult
	if err := rpc.Call(ctx, env.Conn, api.StatusHealth, rpc.HealthParams{}, &res); err != nil {
		return fail(env, "status: %v", err)
	}

	fetch := func(ctx context.Context) (rpc.HealthResult, error) {
		var r rpc.HealthResult
		err := rpc.Call(ctx, env.Conn, api.StatusHealth, rpc.HealthParams{}, &r)
		return r, err
	}
	res = waitForStatusVerdict(ctx, env.Stderr, *jsonOut, res, fetch)
	if *gatewayDiagnostics {
		if err := rpc.Call(ctx, env.Conn, api.StatusHealth, rpc.HealthParams{GatewayDiagnostics: true}, &res); err != nil {
			return fail(env, "status diagnostics: %v", err)
		}
	}

	if *jsonOut {
		if code := printJSON(env, res); code != 0 {
			return code
		}
		if !res.Connected {
			return 1
		}
		return 0
	}
	// Best-effort: an older daemon without the method just loses the row.
	var alerts *rpc.AlertCandidateSnapshot
	var snapshot rpc.AlertCandidateSnapshot
	if err := rpc.Call(ctx, env.Conn, api.AlertCandidates, rpc.AlertCandidatesParams{}, &snapshot); err == nil {
		alerts = &snapshot
	}
	renderStatusText(env, &res, alerts)
	if !res.Connected {
		return 1
	}
	return 0
}

// renderStatusText prints the health snapshot as the user-facing status
// screen. Split out from runStatus so tests can exercise the rendering
// without a live socket.
func renderStatusText(env *Env, res *rpc.HealthResult, alerts *rpc.AlertCandidateSnapshot) {
	out := env.Stdout
	cliVersion := env.Version

	fmt.Fprintln(out)
	fmt.Fprintf(out, "Canary  %s\n", env.statusBadge(apiStatusConcern(res.Verdict.State, res.Verdict.State)))
	if res.Verdict.Reason != "" && res.Verdict.State != "READY" {
		statusRow(env, out, "Reason", env.concernText(apiStatusConcern(res.Verdict.State, res.Verdict.Reason)))
	}
	// The one question most readers came with is answered under the headline.
	if res.Trading.Mode != "" {
		statusRow(env, out, "Trading", formatTradingStatusValue(env, res.Trading))
	}
	// Three groups in the order a reader checks them: is the broker there,
	// can I trade, is Canary itself well.
	group := func(name string) { fmt.Fprintf(out, "\n%s\n", env.bold(name)) }

	group("Broker")
	statusHealthRow(env, out, "Session", formatSessionValue(env, *res))
	statusHealthRow(env, out, "Market data", formatMarketDataValue(env, *res))
	if len(res.DataFarms) > 0 {
		statusHealthRow(env, out, "Data farms", env.yellow(formatDataFarmsValue(res.DataFarms)))
	}
	if len(res.MarketDataAccess) > 0 {
		statusHealthRow(env, out, "Market access", formatMarketDataAccessStatus(env, res.MarketDataAccess))
	}
	if res.OpenD != nil {
		renderOpenDRows(env, out, res)
	}
	switch {
	case res.OpenD != nil:
	case res.Connected:
		// A plain connection is already said by the Session row; the row
		// appears when the backend link is down or a diagnosis was asked for.
		if api := res.GatewayAPI; res.GatewayPhase == rpc.GatewayPhaseBackendLinkDown || res.ServerVersion == 0 || api != nil && api.ConfigState != "not_requested" {
			statusHealthRow(env, out, "TWS", formatTWSValue(*res))
		}
	case isHandshakeInFlight(*res):
		statusHealthRow(env, out, "TWS", env.dim("handshake in progress"))
	case res.GatewayPhase == rpc.GatewayPhasePortRejecting:
		statusHealthRow(env, out, "TWS", env.red(formatPortRejectionValue(*res)))
	default:
		statusHealthRow(env, out, "TWS", env.red("not connected"))
	}
	if attempt := statusLastAttempt(*res); attempt != "" {
		// The daemon's verdict on its last connect attempt: the cause it
		// found and the next step for the app it found, printed as written.
		statusHealthRow(env, out, "Last attempt", attempt)
	}
	// The protocol and API settings are a diagnosis, shown when asked for
	// with --details.
	if api := res.GatewayAPI; api != nil && api.ConfigState != "not_requested" {
		statusHealthRow(env, out, "API protocol", fmt.Sprintf("%d negotiated · %d client ceiling", res.ServerVersion, api.TradingProtocolMax))
		value := api.ConfigState
		if api.Reason != "" {
			value += " · " + api.Reason
		}
		if api.DiagnosticProtocol > 0 {
			value += fmt.Sprintf(" · probe protocol %d", api.DiagnosticProtocol)
		}
		statusHealthRow(env, out, "API settings", value)
		if settings := api.Settings; settings != nil {
			statusHealthRow(env, out, "API read-only", formatDiagnosticBool(settings.ReadOnly))
			statusHealthRow(env, out, "Recover orders", formatDiagnosticBool(settings.RetainOrdersOnReconnect))
			statusHealthRow(env, out, "Volume in lots", formatDiagnosticBool(settings.VolumeInLots))
			statusHealthRow(env, out, "Order download", formatDiagnosticBool(settings.DownloadOpenOrders))
			statusHealthRow(env, out, "Rate rejection", formatDiagnosticBool(settings.RejectAboveRate))
			statusHealthRow(env, out, "Master client", formatDiagnosticInt(settings.MasterClientID, "not set"))
			statusHealthRow(env, out, "Localhost only", formatDiagnosticBool(settings.LocalhostOnly)+" · loopback trusted "+formatDiagnosticBool(settings.LoopbackTrusted))
			statusHealthRow(env, out, "API log", formatAPILogValue(*settings))
		}
		if p := api.Precautions; p != nil {
			statusHealthRow(env, out, "Precautions", formatPrecautionsValue(*p))
		}
		if l := api.LockAndExit; l != nil {
			statusHealthRow(env, out, "Lock and exit", formatLockAndExitValue(*l))
		}
	}
	if setup := res.GatewaySetup; setup != nil {
		for i, line := range formatGatewaySetupLines(env, *setup) {
			label := ""
			if i == 0 {
				label = "Gateway setup"
			}
			statusHealthRow(env, out, label, line)
		}
	}
	if link := res.BackendLink; link != nil && link.Losses > 0 {
		value := formatBackendLinkValue(*link)
		// Yellow means attention: the link is down now, or losses happened
		// outside the broker's scheduled maintenance. A session whose only
		// losses were expected resets renders plain.
		if link.Down || link.Losses > link.LossesInMaintenanceWindow {
			value = env.yellow(value)
		}
		statusHealthRow(env, out, "Backend link", value)
	}
	if restart := res.GatewayRestart; restart != nil && restart.Source == "operator" {
		statusHealthRow(env, out, "GW restart", restart.Time+" "+restart.Timezone+" · "+restart.State+" · "+restart.Reason)
	}
	for _, lane := range res.AnswerPath {
		if lane.State == rpc.AnswerPathStalled {
			statusHealthRow(env, out, "Answers", env.yellow(formatStalledAnswerPath(lane)))
		}
	}

	if len(res.Trading.BrokerPermissions) > 0 || res.Executions != nil || len(res.Strategies) > 0 {
		group("Trading")
	}
	if len(res.Trading.BrokerPermissions) > 0 {
		statusHealthRow(env, out, "Broker access", formatBrokerAccessValue(env, res.Trading.BrokerPermissions))
	}
	if res.Executions != nil {
		statusHealthRow(env, out, "Executions", formatExecutionVisibilityValue(env, *res.Executions))
	}
	for i, st := range res.Strategies {
		label := ""
		if i == 0 {
			label = "Strategies"
		}
		statusHealthRow(env, out, label, formatStrategyHealthValue(env, st))
	}

	group("Canary")
	statusHealthRow(env, out, "Version", formatDaemonValue(*res))
	if daemonVersionDrift(res.DaemonVersion, cliVersion) {
		statusHealthRow(env, out, "Local client", fmt.Sprintf("CLI %s differs from daemon %s", cliVersion, res.DaemonVersion))
	}
	if len(res.BackgroundTasks) > 0 {
		statusHealthRow(env, out, "Background", formatBackgroundTasks(res.BackgroundTasks))
	}
	if len(res.Subsystems) > 0 {
		statusHealthRow(env, out, "Services", formatSubsystemsValue(env, res.Subsystems))
	}
	if res.DataHealth != nil {
		statusHealthRow(env, out, "Data health", res.DataHealth.Summary.Label)
		for _, concern := range res.DataHealth.Concerns {
			if concern.Label != "" && res.Verdict.State != "READY" && (res.Verdict.Reason == concern.Label || strings.HasPrefix(res.Verdict.Reason, concern.Label+" · ")) {
				continue // The daemon's primary concern is already printed above.
			}
			statusHealthRow(env, out, "Source concern", env.yellow(sanitizeRunText(concern.Label)))
		}
	}
	if len(res.DataQuality) > 0 {
		statusHealthRow(env, out, "Data quality", env.yellow(formatDataQualityValue(res.DataQuality)))
	}
	if members := formatMembersValue(res.Members); members != "" {
		statusHealthRow(env, out, "S&P 500 list", members)
	}
	if alerts != nil {
		if value := formatAlertCoverageValue(env, alerts.Coverage); value != "" {
			statusHealthRow(env, out, "Alerts", value)
		}
	}
	if res.PushDelivery != nil {
		statusHealthRow(env, out, "Phone push", formatPushDeliveryValue(env, *res.PushDelivery, time.Now()))
	}

	if isHandshakeInFlight(*res) {
		fmt.Fprintln(out)
		if statusLastAttempt(*res) != "" {
			// The Last attempt row already carries the daemon's verdict and
			// what to check; the generic checklist would repeat it.
			fmt.Fprintf(out, "  Handshake did not complete within %s.\n", handshakeWaitBudget)
		} else {
			fmt.Fprintf(out, "  Handshake did not complete within %s. Check the daemon log for\n", handshakeWaitBudget)
			fmt.Fprintln(out, "  the underlying error, then verify in IB Gateway:")
			fmt.Fprintln(out, "    Configure → Settings → API → Settings → 'Enable ActiveX and Socket Clients'")
			fmt.Fprintln(out, "    Trusted IPs include 127.0.0.1 (or empty)")
			fmt.Fprintln(out, "    Login fully completed (not paused at 2FA)")
		}
		fmt.Fprintln(out, env.dim("  Daemon log: "+dial.DisplayPath(dial.DefaultLogPath())))
	} else if !res.Connected {
		fmt.Fprintln(out)
		fmt.Fprintln(out, env.dim("  Daemon log: "+dial.DisplayPath(dial.DefaultLogPath())))
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, env.dim("Amber rows need attention. Broker settings: canary status --details"))
	fmt.Fprintln(out)
}

// statusLastAttempt is the daemon's published verdict on its last connect
// attempt while the gateway is not connected: no IBKR app running, a refused
// pinned port, a handshake that did not finish, or a port that drops
// connections, each with the next step the daemon wrote for it. The CLI
// prints it and draws no verdict of its own from it.
func statusLastAttempt(res rpc.HealthResult) string {
	if res.Connected {
		return ""
	}
	return strings.TrimSpace(sanitizeRunText(res.LastError))
}

// formatExecutionVisibilityValue says which of the account's fills reach
// Canary. Visibility is proven by a fill from another client, never assumed,
// so the unproven row names the TWS setting that widens it; the owner
// decides that setting.
func formatExecutionVisibilityValue(env *Env, v rpc.ExecutionVisibilityHealth) string {
	if v.Visibility == rpc.ExecutionVisibilityAllClients {
		value := "all clients"
		if !v.ProvenAt.IsZero() {
			value += " (proven " + v.ProvenAt.Local().Format("15:04") + ")"
		}
		return env.green(value)
	}
	return env.yellow(fmt.Sprintf("other-client fills not yet observed · required TWS Master API client ID: %d", v.ClientID))
}

// formatPortRejectionValue renders the port_rejecting phase as one fact:
// which port accepts connections and how it ends them, plus the app that
// owns it when the daemon found one.
func formatPortRejectionValue(res rpc.HealthResult) string {
	r := res.PortRejection
	if r == nil {
		return "port accepts connections and drops them before the API handshake"
	}
	ended := "drops"
	switch r.Ended {
	case "closed":
		ended = "closes"
	case "reset":
		ended = "resets"
	}
	value := fmt.Sprintf("port %d accepts connections and %s them before the API handshake", r.Port, ended)
	if r.App != "" {
		value += fmt.Sprintf(" (%s pid %d)", r.App, r.PID)
	}
	return value
}

// formatAlertCoverageValue is the push-delivery readiness headline: delivery
// waits on every expected alert source claiming coverage at once, so the row
// names the stragglers instead of a bare fraction.
func formatAlertCoverageValue(env *Env, coverage rpc.AlertCoverage) string {
	total := len(coverage.ExpectedSources)
	if total == 0 {
		return ""
	}
	covered := make(map[rpc.AlertSource]struct{}, len(coverage.CoveredSources))
	for _, source := range coverage.CoveredSources {
		covered[source] = struct{}{}
	}
	missing := make([]string, 0, total)
	for _, source := range coverage.ExpectedSources {
		if _, ok := covered[source]; !ok {
			missing = append(missing, alertSourceLabel(source))
		}
	}
	if len(missing) == 0 && coverage.Freshness == rpc.AlertCoverageCurrent {
		return env.green(fmt.Sprintf("%d/%d sources covered", total, total))
	}
	value := fmt.Sprintf("%d/%d sources covered", total-len(missing), total)
	if coverage.Freshness != rpc.AlertCoverageCurrent && coverage.Freshness != "" {
		value += fmt.Sprintf(" (%s)", coverage.Freshness)
	}
	if len(missing) > 0 {
		value += " — missing: " + strings.Join(missing, ", ")
	}
	return env.yellow(value)
}

// alertSourceLabel names an alert source for a reader. The stress source keeps
// the wire value "canary" (internal/risk/alert_candidate.go), which says
// nothing on a status line; the others read as words.
func alertSourceLabel(source rpc.AlertSource) string {
	if source == rpc.AlertSourceStress {
		return "stress"
	}
	return strings.ReplaceAll(string(source), "_", " ")
}

func statusRow(env *Env, out io.Writer, label, value string) {
	labeledRow(env, out, "", 15, label, value)
}

// statusHealthRow is a row inside one of the status groups.
func statusHealthRow(env *Env, out io.Writer, label, value string) {
	labeledRow(env, out, "  ", 15, label, value)
}

type statusConcernLevel int

const (
	statusConcernNone statusConcernLevel = iota
	statusConcernNotice
	statusConcernWarn
	statusConcernBad
)

type statusConcern struct {
	Text  string
	Level statusConcernLevel
}

func statusVerdict(res rpc.HealthResult, cliVersion string) statusConcern {
	concern := nextConcern(res, cliVersion)
	switch {
	case isHandshakeInFlight(res):
		return statusConcern{Text: "STARTING", Level: statusConcernNotice}
	case !res.Connected:
		return statusConcern{Text: "OFFLINE", Level: statusConcernBad}
	case (concern.Level == statusConcernWarn || concern.Level == statusConcernBad) && !isDataQualityConcern(concern):
		return statusConcern{Text: "ATTENTION", Level: statusConcernWarn}
	default:
		return statusConcern{Text: "READY", Level: statusConcernNone}
	}
}

func (e *Env) statusBadge(c statusConcern) string {
	text := e.bold(c.Text)
	switch c.Level {
	case statusConcernBad:
		return e.red(text)
	case statusConcernWarn:
		return e.yellow(text)
	case statusConcernNotice:
		return e.dim(text)
	default:
		return e.green(text)
	}
}

func (e *Env) concernText(c statusConcern) string {
	switch c.Level {
	case statusConcernBad:
		return e.red(c.Text)
	case statusConcernWarn:
		return e.yellow(c.Text)
	case statusConcernNotice:
		return e.dim(c.Text)
	default:
		return e.green(c.Text)
	}
}

func nextConcern(res rpc.HealthResult, cliVersion string) statusConcern {
	switch {
	case res.GatewayPhase == rpc.GatewayPhaseBackendLinkDown:
		return statusConcern{Text: "Gateway backend link is down (TWS API remains reachable)", Level: statusConcernBad}
	case !res.Connected && res.LastError != "":
		return statusConcern{Text: "Gateway offline: " + res.LastError, Level: statusConcernBad}
	case isHandshakeInFlight(res):
		return statusConcern{Text: "Gateway handshake still in progress", Level: statusConcernNotice}
	case daemonVersionDrift(res.DaemonVersion, cliVersion):
		return statusConcern{
			Text:  fmt.Sprintf("CLI version %s differs from daemon %s; run `canary restart` to pick up the new binary", cliVersion, res.DaemonVersion),
			Level: statusConcernWarn,
		}
	case len(res.DataFarms) > 0:
		return statusConcern{Text: "Data farm issue: " + formatDataFarmsValue(res.DataFarms), Level: statusConcernWarn}
	// Ranked below the farms it can be an artifact of: while a market-data
	// farm is down, "the gateway refused this name" is a symptom of the
	// outage, not of the account's subscriptions.
	case len(res.MarketDataAccess) > 0:
		return statusConcern{Text: "Market data access: " + formatMarketDataAccessValue(res.MarketDataAccess), Level: statusConcernWarn}
	case firstSubsystemConcernText(res.Subsystems) != "":
		return statusConcern{Text: "Subsystem issue: " + firstSubsystemConcernText(res.Subsystems), Level: statusConcernWarn}
	case res.Connected && !rpc.IsLiveDataType(res.DataType):
		return statusConcern{Text: "Market data is " + dataTypeLabel(res.DataType), Level: statusConcernWarn}
	case res.Connected && res.GatewayTLS != res.NegotiatedTLS:
		return statusConcern{
			Text:  fmt.Sprintf("TLS fallback: configured %v, negotiated %v", res.GatewayTLS, res.NegotiatedTLS),
			Level: statusConcernWarn,
		}
	case membersRefreshNeedsAttention(res.Members):
		return statusConcern{Text: "SPX members refresh " + res.Members.RefreshState, Level: statusConcernWarn}
	case res.Trading.Mode != config.TradingModeDisabled && res.Trading.Blocked:
		return statusConcern{Text: "Trading blocked: " + firstTradingBlockerMessage(res.Trading), Level: statusConcernWarn}
	case len(res.BackgroundTasks) > 0:
		return statusConcern{Text: "Background work: " + formatBackgroundTasks(res.BackgroundTasks), Level: statusConcernNotice}
	default:
		return statusConcern{Text: "None", Level: statusConcernNone}
	}
}

func firstSubsystemIssue(subs []rpc.SubsystemHealth) (rpc.SubsystemHealth, bool) {
	for _, sub := range subs {
		switch strings.ToLower(strings.TrimSpace(sub.Status)) {
		case "degraded", "unavailable", "error":
			return sub, true
		}
	}
	return rpc.SubsystemHealth{}, false
}

func firstSubsystemConcernText(subs []rpc.SubsystemHealth) string {
	sub, ok := firstSubsystemIssue(subs)
	if !ok {
		return ""
	}
	return formatSubsystemConcern(sub)
}

func formatSubsystemConcern(sub rpc.SubsystemHealth) string {
	name := strings.TrimSpace(sub.Name)
	if name == "" {
		name = "unknown"
	}
	status := strings.TrimSpace(sub.Status)
	if status == "" {
		status = "unhealthy"
	}
	out := name + " " + status
	if msg := strings.TrimSpace(sub.Message); msg != "" {
		out += ": " + msg
	}
	return out
}

func firstTradingBlockerMessage(st rpc.TradingStatus) string {
	if len(st.Blockers) == 0 {
		return "local gate blocked"
	}
	return st.Blockers[0].Message
}

func isDataQualityConcern(c statusConcern) bool {
	return c.Level == statusConcernWarn && strings.HasPrefix(c.Text, "Data quality:")
}

func daemonVersionDrift(daemonVersion, cliVersion string) bool {
	return daemonVersion != "" && daemonVersion != "dev" &&
		cliVersion != "" && cliVersion != "dev" &&
		daemonVersion != cliVersion
}

func formatSessionValue(env *Env, res rpc.HealthResult) string {
	account := statusAccountID(res)
	if res.OpenD != nil && res.OpenD.AccountEnding != "" {
		account = "account ending " + res.OpenD.AccountEnding
	}
	if mode := formatStatusAccountMode(env, res.AccountMode); mode != "" {
		account += " (" + mode + ")"
	}
	endpoint := formatGatewayAddress(res)
	if res.OpenD != nil {
		value := fmt.Sprintf("%s via %s", account, endpoint)
		if res.OpenD.ConnID != 0 {
			value += fmt.Sprintf(", conn %d", res.OpenD.ConnID)
		}
		return value
	}
	// How the port was chosen is a diagnosis: said while the connection is
	// down or being examined, left out of the everyday row.
	value := fmt.Sprintf("%s via %s, client %d", account, endpoint, res.ClientID)
	if api := res.GatewayAPI; !res.Connected || res.GatewayTLS != res.NegotiatedTLS || api != nil && api.ConfigState != "not_requested" {
		value = fmt.Sprintf("%s via %s %s, client %d", account, endpoint, formatGatewayBadge(res), res.ClientID)
	}
	if len(res.Alternates) > 0 {
		value += "; also up: " + joinPorts(res.Alternates)
	}
	return value
}

func statusAccountID(res rpc.HealthResult) string {
	// A login carrying several accounts advertises the comma-joined
	// managedAccounts list, which is a session inventory rather than an account
	// code. Printing it would name every sibling and claim the session is
	// scoped to all of them; the configured pin is the account it is actually
	// scoped to.
	if account := strings.TrimSpace(res.ConnectedAccount); account != "" && !strings.ContainsAny(account, ", \t") {
		return account
	}
	return nonEmpty(res.Account, "auto-detect")
}

func formatStatusAccountMode(env *Env, mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case rpc.AccountModePaper:
		return env.bold("PAPER")
	case rpc.AccountModeLive:
		return "live"
	case rpc.AccountModeUnknown:
		return env.dim("unknown")
	default:
		return strings.TrimSpace(mode)
	}
}

func formatGatewayAddress(res rpc.HealthResult) string {
	host := nonEmpty(res.GatewayHost, "auto-detect")
	if res.GatewayPort == 0 {
		return host
	}
	return fmt.Sprintf("%s:%d", host, res.GatewayPort)
}

func formatMarketDataValue(env *Env, res rpc.HealthResult) string {
	if !res.Connected {
		return env.dim("unavailable until connected")
	}
	label := dataTypeLabel(nonEmpty(res.DataType, rpc.MarketDataLive))
	if !rpc.IsLiveDataType(res.DataType) {
		return env.yellow(label + " ⚠")
	}
	return label
}

func formatDataFarmsValue(farms []rpc.DataFarmHealth) string {
	parts := make([]string, 0, len(farms))
	for _, farm := range farms {
		name := strings.TrimSpace(farm.Name)
		if name == "" {
			name = strings.TrimSpace(farm.Type)
		}
		if name == "" {
			name = "unknown"
		}
		if farm.Type != "" {
			name = farm.Type + ":" + name
		}
		status := strings.TrimSpace(farm.Status)
		if status == "" {
			status = "unhealthy"
		}
		part := name + " " + status
		if farm.Code != 0 {
			part += fmt.Sprintf(" (IBKR %d)", farm.Code)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, ", ")
}

// marketDataAccessNamed bounds how many refused route keys the one-line
// status row names before collapsing the rest into a count.
const marketDataAccessNamed = 3

// A received delayed fallback is a delivery mode, not a new access failure.
// Keep the observation visible without assigning a second health verdict.
// Missing fallback evidence stays amber, even for an ordinarily delayed index.
func formatMarketDataAccessStatus(env *Env, items []rpc.MarketDataAccessHealth) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		text := sanitizeRunText(formatMarketDataAccessItem(item))
		if !item.FallbackReceivedAt.IsZero() && (item.FallbackDataType == rpc.MarketDataDelayed || item.FallbackDataType == rpc.MarketDataDelayedFrozen) {
			text = env.dim("INFO · " + text)
		} else {
			text = env.yellow("CHECK · " + text)
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, "; ")
}

// formatMarketDataAccessValue renders the route keys the gateway is currently
// refusing market data for. It reports the observation and the window, never a
// verdict about the account's entitlements: a name absent from this list was
// not necessarily requested, and features holding cached results keep serving
// while their key is listed.
func formatMarketDataAccessValue(items []rpc.MarketDataAccessHealth) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if len(parts) == marketDataAccessNamed && len(items) > marketDataAccessNamed {
			parts = append(parts, fmt.Sprintf("+%d more", len(items)-marketDataAccessNamed))
			break
		}
		parts = append(parts, formatMarketDataAccessItem(item))
	}
	return strings.Join(parts, "; ")
}

func formatMarketDataAccessItem(item rpc.MarketDataAccessHealth) string {
	name := strings.TrimSpace(item.Symbol)
	if name == "" {
		name = strings.TrimSpace(item.RouteKey)
	}
	if name == "" {
		name = "unknown"
	}
	part := name + " " + marketDataAccessReasonLabel(item.Reason)
	if !item.FallbackReceivedAt.IsZero() && (item.FallbackDataType == rpc.MarketDataDelayed || item.FallbackDataType == rpc.MarketDataDelayedFrozen) {
		label := "delayed data in use"
		if item.FallbackDataType == rpc.MarketDataDelayedFrozen {
			label = "delayed last-session data in use"
		}
		part = name + " live access unavailable; " + label
	}
	detail := make([]string, 0, 3)
	if item.Code != 0 {
		detail = append(detail, fmt.Sprintf("IBKR %d", item.Code))
	}
	if !item.ObservedAt.IsZero() {
		detail = append(detail, "seen "+item.ObservedAt.Local().Format("15:04"))
	}
	if !item.RetryAt.IsZero() {
		detail = append(detail, "retry "+item.RetryAt.Local().Format("15:04"))
	}
	if len(detail) == 0 {
		return part
	}
	return part + " (" + strings.Join(detail, ", ") + ")"
}

func marketDataAccessReasonLabel(reason string) string {
	switch reason {
	case rpc.MarketDataAccessNotSubscribed:
		return "not subscribed"
	default:
		return "refused"
	}
}

func dataTypeLabel(dt string) string {
	dt = nonEmpty(dt, rpc.MarketDataLive)
	switch dt {
	case rpc.MarketDataLive:
		return "Live"
	case rpc.MarketDataFrozen:
		return "Frozen"
	case rpc.MarketDataDelayed:
		return "Delayed"
	case rpc.MarketDataDelayedFrozen:
		return "Delayed frozen"
	default:
		return dt
	}
}

func formatDaemonValue(res rpc.HealthResult) string {
	uptime := time.Duration(res.UptimeSeconds) * time.Second
	if uptime <= 0 {
		return nonEmpty(res.DaemonVersion, "unknown") + ", just started"
	}
	return fmt.Sprintf("%s, up %s", nonEmpty(res.DaemonVersion, "unknown"), uptime)
}

// formatStalledAnswerPath names a connection whose Gateway holds history
// unanswered, in local time.
func formatStalledAnswerPath(lane rpc.ConnectionAnswerPath) string {
	value := lane.Lane + " connection answers no history since " + lane.StalledSince.Local().Format("15:04")
	switch {
	case !lane.RedialDue.IsZero():
		value += " · redial at " + lane.RedialDue.Local().Format("15:04")
	case !lane.RedialedAt.IsZero():
		value += " · redialled at " + lane.RedialedAt.Local().Format("15:04") + "; restart the Gateway"
	}
	return value
}

func formatBackendLinkValue(link rpc.BackendLinkHealth) string {
	state := "restored"
	if link.Down {
		state = "down"
	}
	value := fmt.Sprintf("%s; %d losses this session", state, link.Losses)
	if link.LossesInMaintenanceWindow > 0 {
		value += fmt.Sprintf(" (%d in maintenance windows)", link.LossesInMaintenanceWindow)
	}
	if link.LastOutageSeconds > 0 {
		value += fmt.Sprintf(", last outage %s", time.Duration(link.LastOutageSeconds)*time.Second)
	}
	if link.LongestOutageSeconds > link.LastOutageSeconds {
		value += fmt.Sprintf(", longest %s", time.Duration(link.LongestOutageSeconds)*time.Second)
	}
	return value
}

func formatTWSValue(res rpc.HealthResult) string {
	if res.GatewayPhase == rpc.GatewayPhaseBackendLinkDown {
		if res.ServerVersion == 0 {
			return "API connected, IBKR backend link down"
		}
		return fmt.Sprintf("API server %d, IBKR backend link down", res.ServerVersion)
	}
	if res.ServerVersion == 0 {
		return "connected, API server unknown"
	}
	return fmt.Sprintf("API server %d", res.ServerVersion)
}

func formatBackgroundTasks(tasks []rpc.BackgroundTaskStatus) string {
	phrases := make([]string, 0, len(tasks))
	for _, t := range tasks {
		phrases = append(phrases, backgroundTaskPhrase(t.Name))
	}
	return strings.Join(phrases, ", ")
}

// formatMembersValue renders the S&P 500 members metadata that lives
// under the breadth surface. Returns the empty string when the daemon
// hasn't populated the field yet.
func formatMembersValue(m rpc.MembersHealth) string {
	if m.Source == "" {
		return ""
	}
	asOf := "unknown"
	if !m.AsOf.IsZero() {
		asOf = m.AsOf.Format("2006-01-02")
	}
	name := "names"
	if m.Count == 1 {
		name = "name"
	}
	base := fmt.Sprintf("%s:%s, %d %s", m.Source, asOf, m.Count, name)
	if !membersRefreshNeedsAttention(m) {
		return base
	}
	return base + ", refresh " + m.RefreshState
}

func formatSubsystemsValue(env *Env, subs []rpc.SubsystemHealth) string {
	// Ten "name:ready" entries carry no information; only the exceptions do.
	// Collapse the healthy majority and keep every non-ready entry verbatim.
	ready := 0
	parts := make([]string, 0, len(subs))
	for _, s := range subs {
		if s.Name == "" || s.Status == "" {
			continue
		}
		if s.Status == "ready" {
			ready++
			continue
		}
		status := s.Status
		switch s.Status {
		case "degraded":
			status = env.yellow(status)
		case "unavailable", "error":
			status = env.red(status)
		default:
			status = env.dim(status)
		}
		part := s.Name + ":" + status
		if s.Progress > 0 {
			part += fmt.Sprintf(" %d%%", s.Progress)
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		if ready == 0 {
			return ""
		}
		return env.green(fmt.Sprintf("all %d ready", ready))
	}
	if ready > 0 {
		parts = append(parts, env.dim(fmt.Sprintf("+%d ready", ready)))
	}
	return strings.Join(parts, ", ")
}

func formatDataQualityValue(items []rpc.DataQualityHealth) string {
	return formatDataQualityValueAt(items, time.Now())
}

func formatDataQualityValueAt(items []rpc.DataQualityHealth, now time.Time) string {
	parts := make([]string, 0, len(items))
	for _, q := range items {
		surface := strings.TrimSpace(q.Surface)
		summary := strings.TrimSpace(q.Summary)
		if surface == "" {
			continue
		}
		if len(q.DegradedClusters) > 0 {
			summary = formatDataQualityDegraded(q)
		} else if len(q.StaleClusters) > 0 {
			summary = formatDataQualityStale(q, now)
		} else if summary == "" {
			summary = strings.TrimSpace(q.Status)
		}
		if strings.TrimSpace(summary) == "" {
			parts = append(parts, surface)
			continue
		}
		parts = append(parts, surface+" "+summary)
	}
	return strings.Join(parts, "; ")
}

func formatDataQualityDegraded(q rpc.DataQualityHealth) string {
	if len(q.DegradedClusters) == 1 && q.DegradedClusters[0] == "gamma" && strings.Contains(q.Summary, "SPX excluded") {
		return "degraded (SPX excluded)"
	}
	if q.Summary != "" {
		return q.Summary
	}
	return "degraded: " + strings.Join(q.DegradedClusters, ", ")
}

func formatDataQualityStale(q rpc.DataQualityHealth, now time.Time) string {
	clusters := strings.Join(q.StaleClusters, ", ")
	if clusters == "" {
		return q.Summary
	}
	if rpc.ClassifySession(now) != rpc.SessionRTH {
		return "stale (off-hours: " + clusters + ")"
	}
	return "stale: " + clusters
}

func membersRefreshNeedsAttention(m rpc.MembersHealth) bool {
	return m.Source != "" && m.RefreshState != "" && m.RefreshState != "healthy"
}

// isHandshakeInFlight reports whether the daemon has reported neither a
// successful connection nor a connect error yet — i.e. the gateway
// handshake goroutine started but hasn't produced a verdict.
func isHandshakeInFlight(res rpc.HealthResult) bool {
	if res.OpenD != nil && res.OpenD.ProgramStatus != "" && res.OpenD.ProgramStatus != "Ready" {
		// OpenD answered and is waiting for its operator; polling cannot help.
		return false
	}
	if res.OpenD != nil && len(res.OpenD.AccountChoices) > 0 {
		// The login has several real accounts; only a pin settles that.
		return false
	}
	switch res.GatewayPhase {
	case rpc.GatewayPhaseConnecting, rpc.GatewayPhaseAPINotReady:
		return !res.Connected
	case rpc.GatewayPhasePortDown, rpc.GatewayPhasePortRejecting, rpc.GatewayPhaseBackendLinkDown, rpc.GatewayPhaseReady:
		return false
	}
	return !res.Connected && res.LastError == ""
}

// backgroundTaskPhrase renders a stable wire token (the one the
// daemon's backgroundTasks() emits) as a short verb phrase suitable
// for the status row. Unknown tokens fall through verbatim so a
// daemon shipping a new task name still appears in `canary status`
// even before the CLI has been updated.
func backgroundTaskPhrase(token string) string {
	switch token {
	case "breadth-spx":
		return "refreshing rolling SPX breadth"
	case "gamma-zero":
		return "computing dealer zero-gamma"
	case "regime-prewarm":
		return "warming regime cache"
	default:
		return token
	}
}

// healthFetcher is the closure waitForHandshake uses to re-poll the
// daemon. Indirected so tests can drive the wait deterministically
// without a live socket.
type healthFetcher func(ctx context.Context) (rpc.HealthResult, error)

// waitForStatusVerdict waits out the daemon's first IB Gateway handshake
// verdict. JSON output must stay clean, so its progress UI is discarded
// instead of being mixed into stdout.
func waitForStatusVerdict(ctx context.Context, progress io.Writer, jsonOut bool, initial rpc.HealthResult, fetch healthFetcher) rpc.HealthResult {
	if !isHandshakeInFlight(initial) {
		return initial
	}
	if jsonOut {
		progress = io.Discard
	}
	return waitForHandshake(ctx, progress, fetch, initial, handshakeWaitBudget, handshakePollInterval)
}

// waitForHandshake polls fetch until isHandshakeInFlight reports a verdict
// (connected, a settled gateway phase, an OpenD state polling cannot change,
// or LastError set), a fetch fails, ctx ends, or budget elapses.
func waitForHandshake(ctx context.Context, w io.Writer, fetch healthFetcher, initial rpc.HealthResult, budget, pollInterval time.Duration) rpc.HealthResult {
	if initial.OpenD != nil {
		fmt.Fprintf(w, "canary: waiting for OpenD (up to %s)", budget)
	} else {
		fmt.Fprintf(w, "canary: waiting for IB Gateway handshake (up to %s)", budget)
	}
	defer fmt.Fprintln(w)

	res := initial
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return res
		case <-time.After(pollInterval):
		}
		fmt.Fprint(w, ".")
		next, err := fetch(ctx)
		if err != nil {
			return res
		}
		res = next
		if !isHandshakeInFlight(res) {
			return res
		}
	}
	return res
}

// formatGatewayBadge renders the TLS state and the discovery origin
// compactly. Examples:
//
//	(tls=false, discovered)
//	(tls=true, pinned)
//	(tls=true, configured=false ⚠ fallback)
//
// The fallback marker only fires when configured ≠ negotiated, which can
// only happen when EnableTLSFallback is on (i.e. TLS auto). Pinned TLS
// (true or false) suppresses fallback entirely, so configured always
// equals negotiated.
func formatGatewayBadge(res rpc.HealthResult) string {
	tlsTok := fmt.Sprintf("tls=%v", res.GatewayTLS)
	if res.Connected && res.GatewayTLS != res.NegotiatedTLS {
		tlsTok = fmt.Sprintf("tls=%v, configured=%v ⚠ fallback", res.NegotiatedTLS, res.GatewayTLS)
	}
	origin := res.PortOrigin
	if origin == "" {
		// Pre-AUTO daemon or empty discovery info — render compactly.
		return fmt.Sprintf("(%s)", tlsTok)
	}
	return fmt.Sprintf("(%s, %s)", tlsTok, origin)
}

func joinPorts(ports []int) string {
	parts := make([]string, len(ports))
	for i, p := range ports {
		parts[i] = fmt.Sprintf("%d", p)
	}
	return strings.Join(parts, ", ")
}

// apiStatusConcern formats daemon posture without re-evaluating source health.
func apiStatusConcern(state, text string) statusConcern {
	switch state {
	case "READY":
		return statusConcern{Text: text, Level: statusConcernNone}
	case "OFFLINE":
		return statusConcern{Text: text, Level: statusConcernBad}
	case "STARTING":
		return statusConcern{Text: text, Level: statusConcernNotice}
	case "ATTENTION":
		return statusConcern{Text: text, Level: statusConcernWarn}
	default:
		return statusConcern{Text: "UNVERIFIED · daemon health verdict unavailable", Level: statusConcernWarn}
	}
}

func formatDiagnosticBool(value *bool) string {
	if value == nil {
		return "not reported"
	}
	if *value {
		return "on"
	}
	return "off"
}

func formatDiagnosticInt(value *int, absent string) string {
	if value == nil {
		return absent
	}
	return fmt.Sprint(*value)
}

func formatAPILogValue(s rpc.GatewayAPISettings) string {
	value := formatDiagnosticBool(s.CreateAPILog)
	if s.LoggingLevel != nil {
		value += " · level " + *s.LoggingLevel
	}
	if s.MarketDataInAPILog != nil && *s.MarketDataInAPILog {
		value += " · market data included"
	}
	return value
}

func formatPrecautionsValue(p rpc.GatewayAPIPrecautions) string {
	if len(p.Bypassed) == 0 {
		return "none bypassed"
	}
	return "bypassed: " + strings.Join(p.Bypassed, ", ")
}

func formatLockAndExitValue(l rpc.GatewayLockAndExit) string {
	value := l.Type
	if value == "" {
		value = "not reported"
	}
	if l.Time != "" {
		value += " at " + l.Time
		if l.Period != "" {
			value += " " + strings.ToUpper(l.Period)
		}
		value += " (Gateway clock)"
	}
	return value
}

// formatGatewaySetupLines renders the setup reading as one line when all is
// as expected and one line per note otherwise, so each difference stands on
// its own row.
func formatGatewaySetupLines(env *Env, setup rpc.GatewaySetupHealth) []string {
	read := ""
	if !setup.AsOf.IsZero() {
		read = " · read " + setup.AsOf.Local().Format("15:04")
	}
	switch setup.State {
	case rpc.GatewaySetupAsExpected:
		return []string{env.green("as expected") + read}
	case rpc.GatewaySetupAttention:
		lines := make([]string, 0, len(setup.Notes))
		for _, note := range setup.Notes {
			lines = append(lines, env.yellow(note))
		}
		if len(lines) == 0 {
			return []string{env.yellow("needs attention") + read}
		}
		lines[0] += read
		return lines
	}
	reason := setup.Reason
	if reason == "" {
		reason = "not read"
	}
	return []string{env.dim("not read yet · " + strings.ReplaceAll(reason, "_", " "))}
}

// literalStatusRow preserves copyable credentials without inserting whitespace.
func literalStatusRow(env *Env, out io.Writer, label, value string) {
	fmt.Fprintf(out, "%s %s\n", env.dim(padRightVisible(label, 14)), value)
}

// formatStrategyHealthValue is one register entry on `canary status`: its
// id and stage, then its served row (the order, the session, its state) or
// why no row stands.
func formatStrategyHealthValue(env *Env, st rpc.StrategyHealth) string {
	head := st.ID + " " + st.State
	if st.Sleeve != "" && st.Sleeve != st.ID {
		head = st.ID + " (sleeve " + st.Sleeve + ") " + st.State
	}
	if r := st.Row; r != nil {
		row := "row " + r.Action + " " + groupThousands(fmt.Sprint(r.Quantity))
		if r.Symbol != "" {
			row += " " + r.Symbol
		}
		if r.Session != "" {
			row += " for " + r.Session
		}
		state := r.State
		if r.Readiness != "" {
			state += ", " + strings.ReplaceAll(r.Readiness, "_", " ")
		}
		if r.State == rpc.TradeProposalStateBlocked {
			return head + " · " + env.yellow(row+" · "+state)
		}
		return head + " · " + row + " · " + state
	}
	if st.State == "hold" {
		return head + " · " + env.yellow(nonEmpty(st.Why, "no reason given"))
	}
	return head + " · no row: " + nonEmpty(st.Why, "none is due")
}
