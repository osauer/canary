// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package agentguard

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

var collectionValueRE = regexp.MustCompile(`^[\[\]A-Za-z0-9.,_-]*$`)

// Decision is the result of evaluating a PreToolUse payload or command line.
type Decision struct {
	Allow       bool
	CommandLine string
	Reason      string
}

// CollectionSettingKeys returns the sorted runtime setting keys that an agent
// is permitted to modify (derived directly from rpc.SettingsKeys).
func CollectionSettingKeys() []string {
	var keys []string
	for _, spec := range rpc.SettingsKeys() {
		if spec.Class == rpc.SettingsClassCollection {
			keys = append(keys, spec.Key)
		}
	}
	slices.Sort(keys)
	return keys
}

// RunCLI runs `canary internal-hook pre-tool-use`, reading the tool payload
// from stdin and writing block reasons exclusively to stderr (0 = allow, 2 = block).
func RunCLI(args []string, stdin io.Reader, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "pre-tool-use" {
		fmt.Fprintln(stderr, "Canary CLI safety hook blocked command: unknown internal-hook subcommand.")
		return 2
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		fmt.Fprintf(stderr, "Canary CLI safety hook blocked command: could not read payload (%v).\n", err)
		return 2
	}
	dec := InspectPayload(raw, defaultTradingStatus)
	if dec.Allow {
		return 0
	}
	shown := dec.CommandLine
	if len(shown) > 240 {
		shown = shown[:240]
	}
	if shown == "" {
		shown = "unknown"
	}
	fmt.Fprintf(stderr, "Canary CLI safety hook blocked command: %s\n\n%s\n", shown, dec.Reason)
	return 2
}

// InspectPayload evaluates a raw Claude Code / Codex PreToolUse JSON payload.
func InspectPayload(raw []byte, statusFn func() ([]byte, error)) Decision {
	cmd, fallback, ok := extractPayloadCommand(raw)
	if !ok {
		if payloadMentionsCLI(fallback) {
			return Decision{
				Allow:       false,
				CommandLine: strings.ReplaceAll(fallback, "\n", " "),
				Reason:      "The hook could not read the command from this tool payload, and the payload names the Canary CLI. Run the command as a plain Bash command.",
			}
		}
		return Decision{Allow: true}
	}
	if strings.TrimSpace(cmd) == "" {
		return Decision{Allow: true}
	}
	return InspectCommand(cmd, statusFn)
}

// InspectCommand evaluates a shell command string under Canary's agent safety rules.
func InspectCommand(commandLine string, statusFn func() ([]byte, error)) Decision {
	if !canReachCLI(commandLine) {
		return Decision{Allow: true, CommandLine: commandLine}
	}
	if len(commandLine) > maxCommandBytes {
		return Decision{
			Allow:       false,
			CommandLine: commandLine,
			Reason:      "This command line is too long for the hook to inspect, and it names the Canary CLI. Run Canary commands as short, direct commands; write long text with a file tool.",
		}
	}

	sc := newScanner(commandLine)
	pos := 0
	sc.scanUntil(commandLine, &pos, 0, 0, false)
	if sc.blockErr != "" {
		return Decision{Allow: false, CommandLine: commandLine, Reason: sc.blockErr}
	}
	if sc.retired {
		return Decision{
			Allow:       false,
			CommandLine: commandLine,
			Reason:      "The retired ibkr executable is not callable. Use canary; old command spellings are rejected instead of treated as compatibility aliases.",
		}
	}
	if len(sc.invocations) == 0 && len(sc.bagTexts) == 0 {
		return Decision{Allow: true, CommandLine: commandLine}
	}
	if slices.ContainsFunc(sc.bagTexts, isBagWrite) {
		return Decision{
			Allow:       false,
			CommandLine: commandLine,
			Reason:      "Text that another program or a shell may run names the Canary CLI and a write command. Run Canary write commands directly, as a plain command.",
		}
	}

	composed := sc.scanOps || sc.scanCommands > 1
	writes := 0
	writeIdx := -1
	for j, inv := range sc.invocations {
		if isHelpInvocation(inv.args) {
			continue
		}
		nounAt := findNoun(inv.args)
		if isBrokerWrite(inv.args, nounAt, false) || isStateWrite(inv.args, nounAt, false) || isStagingWrite(inv.args, nounAt, false) {
			if composed || !inv.direct || anyOpaque(inv.args) {
				return Decision{
					Allow:       false,
					CommandLine: commandLine,
					Reason:      "Run broker-adjacent Canary CLI write commands directly, without shell composition, pipes, redirection, command substitution, variables, wrappers, or chained commands.",
				}
			}
			writes++
			writeIdx = j
		}
	}
	if writes == 0 {
		return Decision{Allow: true, CommandLine: commandLine}
	}

	args := sc.invocations[writeIdx].args
	nounAt := findNoun(args)

	if isRulesPolicyWrite(args, nounAt, false) {
		return Decision{
			Allow:       false,
			CommandLine: commandLine,
			Reason:      "Rulebook limits are the owner's policy: the user edits them with canary rules policy set from an interactive session; agents read them with canary rules policy.",
		}
	}
	if isSettingsWrite(args, nounAt, false) {
		if isCollectionSettingsWrite(args, nounAt) {
			return Decision{Allow: true, CommandLine: commandLine}
		}
		return Decision{
			Allow:       false,
			CommandLine: commandLine,
			Reason:      "Runtime settings are the owner's, set from an interactive session: the safety controls (trading.freeze, TWS order control), the protection control, the collection off switches and the preferences. An agent may set only the collection settings, one plain assignment each: canary settings set chains.recorder.symbols=SPX,QQQ",
		}
	}
	if isDaemonWrite(args, nounAt, false) {
		return Decision{
			Allow:       false,
			CommandLine: commandLine,
			Reason:      "Daemon destructive maintenance must be run by the user, not by an agent session.",
		}
	}
	if isStagingWrite(args, nounAt, false) && !isBrokerWrite(args, nounAt, false) {
		return Decision{Allow: true, CommandLine: commandLine}
	}

	allowCancel := isCancelWrite(args, nounAt, false)
	if statusFn == nil {
		statusFn = defaultTradingStatus
	}
	rawStatus, err := statusFn()
	if err == nil && isBrokerRouteReady(rawStatus, allowCancel) {
		return Decision{Allow: true, CommandLine: commandLine}
	}
	return Decision{
		Allow:       false,
		CommandLine: commandLine,
		Reason:      "Broker-adjacent Canary CLI writes are allowed only when trading.status is paper/write-ready on a paper-looking route or live/write-ready with live_override=ready. Disabled, blocked, frozen, unknown, and route-mismatched states remain blocked. Current: " + summarizeTradingStatus(rawStatus, err),
	}
}

func wordMatches(word string, alts ...string) bool {
	if strings.Contains(word, opaqueMark) {
		return true
	}
	return slices.Contains(alts, word)
}

func findNoun(args []string) int {
	for i, a := range args {
		if !strings.HasPrefix(a, "-") || strings.Contains(a, opaqueMark) {
			return i
		}
	}
	return -1
}

func nounIs(args []string, nounAt int, bag bool, alts ...string) bool {
	if bag {
		for _, a := range args {
			if wordMatches(a, alts...) {
				return true
			}
		}
		return false
	}
	return nounAt >= 0 && nounAt < len(args) && wordMatches(args[nounAt], alts...)
}

func laterWordIs(args []string, nounAt int, alts ...string) bool {
	for i := nounAt + 1; i < len(args); i++ {
		if wordMatches(args[i], alts...) {
			return true
		}
	}
	return false
}

func laterFlagIs(args []string, nounAt int, name string) bool {
	for i := nounAt + 1; i < len(args); i++ {
		a := args[i]
		if strings.Contains(a, opaqueMark) || a == "-"+name || a == "--"+name ||
			strings.HasPrefix(a, "-"+name+"=") || strings.HasPrefix(a, "--"+name+"=") {
			return true
		}
	}
	return false
}

func anyOpaque(args []string) bool {
	for _, a := range args {
		if strings.Contains(a, opaqueMark) {
			return true
		}
	}
	return false
}

func isHelpInvocation(args []string) bool {
	if len(args) == 0 {
		return true
	}
	switch args[0] {
	case "--help", "-h", "help", "--version", "version":
		return true
	case "daemon", "mcp", "app", "setup", "update", "restart", "stop", "policy":
		return false
	}
	if strings.Contains(args[0], opaqueMark) {
		return false
	}
	if len(args) == 2 && args[1] == "help" {
		return true
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		prev := args[i-1]
		if a == "--help" || a == "-h" || a == "-help" {
			if i == 1 || (!strings.HasPrefix(prev, "-") && !strings.Contains(prev, opaqueMark)) || strings.Contains(prev, "=") {
				return true
			}
		}
	}
	return false
}

func isBrokerWrite(args []string, nounAt int, bag bool) bool {
	if nounIs(args, nounAt, bag, "proposals") {
		if laterWordIs(args, nounAt, "preview", "submit", "submit-bundle", "ignore", "request-stop") {
			return true
		}
		if laterWordIs(args, nounAt, "reduce") && laterFlagIs(args, nounAt, "submit") {
			return true
		}
	}
	if nounIs(args, nounAt, bag, "opportunities") && laterWordIs(args, nounAt, "preview", "exercise", "ignore") {
		return true
	}
	if nounIs(args, nounAt, bag, "strategies") && laterWordIs(args, nounAt, "open", "close", "reduce", "add") {
		return true
	}
	if nounIs(args, nounAt, bag, "order") && laterWordIs(args, nounAt, "preview", "place", "modify", "cancel", "tws-cancel", "tws-modify") {
		return true
	}
	return nounIs(args, nounAt, bag, "submit", "place", "transmit", "modify", "cancel", "close")
}

func isCancelWrite(args []string, nounAt int, bag bool) bool {
	return (nounIs(args, nounAt, bag, "order") && laterWordIs(args, nounAt, "cancel", "tws-cancel")) ||
		nounIs(args, nounAt, bag, "cancel")
}

func isStagingWrite(args []string, nounAt int, bag bool) bool {
	return nounIs(args, nounAt, bag, "staging") && laterWordIs(args, nounAt, "on", "off", "clear", "order", "roll")
}

func isSettingsWrite(args []string, nounAt int, bag bool) bool {
	return laterWordIs(args, nounAt, "set") && nounIs(args, nounAt, bag, "settings")
}

func isRulesPolicyWrite(args []string, nounAt int, bag bool) bool {
	if !nounIs(args, nounAt, bag, "rules") {
		return false
	}
	for i := nounAt + 1; i < len(args); i++ {
		if wordMatches(args[i], "policy") {
			start := i + 1
			if bag {
				start = 0
			}
			for j := start; j < len(args); j++ {
				if wordMatches(args[j], "set", "reset") {
					return true
				}
			}
		}
	}
	return false
}

func isDaemonWrite(args []string, nounAt int, bag bool) bool {
	return nounIs(args, nounAt, bag, "daemon") && laterWordIs(args, nounAt, "purge", "reset", "wipe")
}

func isStateWrite(args []string, nounAt int, bag bool) bool {
	return isSettingsWrite(args, nounAt, bag) || isRulesPolicyWrite(args, nounAt, bag) || isDaemonWrite(args, nounAt, bag)
}

func isCollectionSettingsWrite(args []string, nounAt int) bool {
	if anyOpaque(args) {
		return false
	}
	allowedKeys := CollectionSettingKeys()
	assignments := 0
	for i := nounAt + 1; i < len(args); i++ {
		w := args[i]
		if w == "set" || w == "--json" || w == "-json" {
			continue
		}
		setting, value, ok := strings.Cut(w, "=")
		if !ok {
			return false
		}
		if !slices.Contains(allowedKeys, setting) {
			return false
		}
		if !collectionValueRE.MatchString(value) {
			return false
		}
		assignments++
	}
	return assignments > 0
}

func isBagWrite(text string) bool {
	var joined strings.Builder
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasSuffix(line, `\`) {
			joined.WriteString(line[:len(line)-1])
		} else {
			joined.WriteString(line)
			joined.WriteByte('\n')
		}
	}
	combined := joined.String() + text
	var cleaned strings.Builder
	cleaned.Grow(len(combined))
	for i := range len(combined) {
		b := combined[i]
		switch b {
		case '\\', '\'', '"', '`':
			continue
		}
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') ||
			b == '.' || b == '_' || b == '/' || b == '-' {
			cleaned.WriteByte(b)
		} else {
			cleaned.WriteByte(' ')
		}
	}
	found := false
	var args []string
	for tok := range strings.FieldsSeq(cleaned.String()) {
		if tok == "canary" || strings.HasSuffix(tok, "/canary") {
			found = true
			continue
		}
		switch tok {
		case "proposals", "preview", "submit", "submit-bundle", "ignore", "request-stop",
			"reduce", "opportunities", "exercise", "strategies", "open", "close", "add",
			"order", "place", "modify", "cancel", "tws-cancel", "tws-modify", "transmit",
			"staging", "on", "off", "clear", "roll", "settings", "set", "rules", "policy", "reset",
			"daemon", "purge", "wipe", "-submit", "--submit":
			args = append(args, tok)
		}
	}
	if !found {
		return false
	}
	return isBrokerWrite(args, -1, true) || isStateWrite(args, -1, true) || isStagingWrite(args, -1, true)
}

type tradingStatusDoc struct {
	Mode          string `json:"mode"`
	Account       string `json:"account"`
	Endpoint      string `json:"endpoint"`
	GatewayPort   int    `json:"gateway_port"`
	CanWrite      bool   `json:"can_write"`
	Blocked       bool   `json:"blocked"`
	LiveOverride  string `json:"live_override"`
	WriteBlockers []struct {
		Code string `json:"code"`
	} `json:"write_blockers"`
	Blockers []struct {
		Code string `json:"code"`
	} `json:"blockers"`
}

func defaultTradingStatus() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "canary", "trading", "status", "--json").Output()
}

func isBrokerRouteReady(raw []byte, allowCancel bool) bool {
	var st tradingStatusDoc
	if err := json.Unmarshal(raw, &st); err != nil {
		return false
	}
	liveOverride := st.LiveOverride
	if liveOverride == "" {
		liveOverride = "blocked"
	}
	paperRoute := st.GatewayPort == 4002 || st.GatewayPort == 7497 || strings.HasPrefix(strings.ToUpper(st.Account), "DU")
	paperReady := st.Mode == "paper" && !st.Blocked && paperRoute && liveOverride != "ready"
	liveReady := st.Mode == "live" && !st.Blocked && liveOverride == "ready"
	if !paperReady && !liveReady {
		return false
	}
	if st.CanWrite {
		return true
	}
	if !allowCancel || len(st.WriteBlockers) == 0 {
		return false
	}
	for _, b := range st.WriteBlockers {
		if b.Code != "trading_frozen" {
			return false
		}
	}
	return true
}

func summarizeTradingStatus(raw []byte, err error) string {
	if err != nil {
		return "trading.status unavailable"
	}
	var st tradingStatusDoc
	if jErr := json.Unmarshal(raw, &st); jErr != nil {
		return "trading.status unreadable"
	}
	mode := nonEmpty(st.Mode, "unknown")
	account := nonEmpty(st.Account, "unknown")
	endpoint := nonEmpty(st.Endpoint, "unknown")
	override := nonEmpty(st.LiveOverride, "unknown")
	blockers := st.WriteBlockers
	if len(blockers) == 0 {
		blockers = st.Blockers
	}
	codes := make([]string, 0, len(blockers))
	for _, b := range blockers {
		codes = append(codes, b.Code)
	}
	return fmt.Sprintf("mode=%s account=%s endpoint=%s can_write=%v blocked=%v live_override=%s blockers=%s",
		mode, account, endpoint, st.CanWrite, st.Blocked, override, strings.Join(codes, ","))
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
