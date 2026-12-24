// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/productidentity"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Codes the CLI itself gives a failure. Every other code is the daemon's own
// (rpc.Error).
const (
	// CodeUsage marks a command line that could not be read; the exit status
	// is 2.
	CodeUsage = "usage"
	// CodeDaemonUnavailable marks a daemon that could not be reached or
	// started.
	CodeDaemonUnavailable = "daemon_unavailable"
)

// jsonErrorEnvelope is the one object a failed command writes to standard
// error when --json was asked for. The CLI reference documents it.
type jsonErrorEnvelope struct {
	// Error is the message a person would read, without the program's name.
	Error string `json:"error"`
	// Code is stable and typed; absent when the failure has none.
	Code string `json:"code,omitempty"`
	// Reason says why within Code, such as preview_token_expired.
	Reason string `json:"reason,omitempty"`
	// Blockers are the daemon's gates that refused.
	Blockers []rpc.TradingBlocker `json:"blockers,omitempty"`
	// Hint says what to run next.
	Hint string `json:"hint,omitempty"`
}

// addDaemonError copies the typed fields of the daemon's refusal beside the
// message. A field added to rpc.Error is passed on here and nowhere else.
func (e *jsonErrorEnvelope) addDaemonError(err *rpc.Error) {
	e.Code, e.Reason, e.Blockers = err.Code, err.Reason, err.Blockers
}

// jsonWarning is a line on standard error that does not mean failure.
type jsonWarning struct {
	Warning string `json:"warning"`
}

// forArgs returns env, set to report failures as JSON when args ask for
// --json. Run does this for its commands; an entry point that builds its own
// Env does it itself.
func (env *Env) forArgs(cmd string, args []string) *Env {
	if env == nil || !hasJSONFlag(hoistFlagsForCommand(cmd, args)) {
		return env
	}
	cloned := *env
	cloned.jsonErrors = true
	return &cloned
}

func (env *Env) writeJSONLine(v any) {
	_ = json.NewEncoder(env.Stderr).Encode(v)
}

// fail writes a friendly error line, or one JSON object when --json was asked
// for, and returns code 1. The JSON code comes from the daemon's typed error
// among args. If the message carries a gateway-unavailable error, a hint
// points the user at `canary status`. The hint covers both common cases, a
// missing or stopped gateway and a freshly spawned daemon whose handshake has
// not completed, without being prescriptive.
func fail(env *Env, format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	gateway := "start IB Gateway"
	if strings.Contains(msg, "OpenD") {
		gateway = "start OpenD and log in"
	}
	if env.jsonErrors {
		envelope := jsonErrorEnvelope{Error: msg}
		for _, arg := range args {
			if err, ok := arg.(error); ok {
				if refused, ok := errors.AsType[*rpc.Error](err); ok {
					envelope.addDaemonError(refused)
				}
			}
		}
		if isGatewayUnavailable(msg) {
			envelope.Hint = fmt.Sprintf("run `%s status` to see whether the daemon is still connecting or the gateway is down (%s; details are in %s)", productidentity.Executable, gateway, dial.DisplayPath(dial.DefaultLogPath()))
		}
		env.writeJSONLine(envelope)
		return 1
	}
	fmt.Fprintf(env.Stderr, "%s: %s\n", productidentity.Executable, msg)
	if isGatewayUnavailable(msg) {
		fmt.Fprintf(env.Stderr, "  hint: run `%s status` to see whether the daemon is still\n", productidentity.Executable)
		fmt.Fprintln(env.Stderr, "        connecting (retry in a few seconds) or the gateway is")
		fmt.Fprintf(env.Stderr, "        down (%s; details are in %s).\n", gateway, dial.DisplayPath(dial.DefaultLogPath()))
	}
	return 1
}

// isGatewayUnavailable reports whether a message carries the daemon's
// gateway-unavailable error. It decides the hint alone, never the code.
func isGatewayUnavailable(msg string) bool {
	return strings.Contains(msg, rpc.CodeGatewayUnavailable)
}

// failUsage reports a command line that could not be read and returns 2, the
// usage-error exit shared with parseExit. command is "" for the program
// itself; usage prints the help that follows the line for a person.
func failUsage(env *Env, command string, usage func(), format string, args ...any) int {
	msg := fmt.Sprintf(format, args...)
	name := strings.TrimSpace(productidentity.Executable + " " + command)
	if env.jsonErrors {
		if command != "" {
			msg = command + ": " + msg
		}
		env.writeJSONLine(jsonErrorEnvelope{Error: msg, Code: CodeUsage, Hint: "run `" + name + " --help`"})
		return 2
	}
	fmt.Fprintf(env.Stderr, "%s: %s\n", name, msg)
	if usage != nil {
		fmt.Fprintln(env.Stderr)
		usage()
	}
	return 2
}

// failUnexpectedArgs rejects a stray positional argument with the command's
// usage on top of the error line, suggesting the "--" spelling when the
// argument names a defined flag: `canary restart app` should teach `--app`,
// not dead-end.
func failUnexpectedArgs(env *Env, fs *commandFlagSet) int {
	arg, suggestion := fs.Arg(0), ""
	if name := strings.TrimLeft(arg, "-"); name != "" && fs.Lookup(name) != nil {
		suggestion = fmt.Sprintf(" (did you mean --%s?)", name)
	}
	return failUsage(env, fs.command(), fs.Usage, "unexpected argument %q%s", arg, suggestion)
}

// warn writes a line about something other than the command's failure.
func (env *Env) warn(msg string) {
	if env.jsonErrors {
		env.writeJSONLine(jsonWarning{Warning: msg})
		return
	}
	fmt.Fprintf(env.Stderr, "%s: warning: %s\n", productidentity.Executable, msg)
}

// runProse runs a command that reports its failures as prose, as restart and
// stop do at every stage. With --json the prose is held until the command
// ends: a failure becomes one error, a success one warning for each line.
func (env *Env) runProse(run func(stderr io.Writer) int) int {
	if !env.jsonErrors {
		return run(env.Stderr)
	}
	var held proseBuffer
	exit := run(&held)
	var lines []string
	for line := range strings.Lines(held.String()) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, strings.TrimPrefix(line, productidentity.Executable+" "))
		}
	}
	if exit == 0 {
		for _, line := range lines {
			env.warn(line)
		}
		return 0
	}
	envelope := jsonErrorEnvelope{Error: strings.Join(lines, "\n")}
	if exit == 2 {
		envelope.Code = CodeUsage
	}
	env.writeJSONLine(envelope)
	return exit
}

// proseBuffer takes writes from stages that report progress concurrently.
type proseBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *proseBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *proseBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// ReportFailure writes a failure that cmd/canary found before it could run
// cmd with args, in the form that invocation asked for, and returns the exit
// status: 2 for CodeUsage, else 1.
func ReportFailure(stderr io.Writer, cmd string, args []string, code string, err error) int {
	exit := 1
	if code == CodeUsage {
		exit = 2
	}
	env := (&Env{Stderr: stderr}).forArgs(cmd, args)
	if env.jsonErrors {
		env.writeJSONLine(jsonErrorEnvelope{Error: err.Error(), Code: code})
		return exit
	}
	fmt.Fprintf(stderr, "%s: %v\n", productidentity.Executable, err)
	return exit
}

// ReportWarning writes a warning beside the result of cmd with args, in the
// form that invocation asked for.
func ReportWarning(stderr io.Writer, cmd string, args []string, msg string) {
	(&Env{Stderr: stderr}).forArgs(cmd, args).warn(msg)
}
