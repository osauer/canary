// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"fmt"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

// runProfile asks the running daemon for one profile of itself and names the
// file it wrote. The daemon samples only while a profile is asked for.
func runProfile(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "profile")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	seconds := fs.Int("seconds", 0, fmt.Sprintf("how long to sample the processor, 1 to %d (default %d)", rpc.ProfileMaxSeconds, rpc.ProfileDefaultSeconds))
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 1 || fs.Arg(0) != rpc.ProfileCPU && fs.Arg(0) != rpc.ProfileHeap {
		return failUsage(env, "profile", nil, "say which profile: cpu (where processor time goes) or heap (what holds memory)")
	}
	kind := fs.Arg(0)
	switch {
	case kind == rpc.ProfileHeap && *seconds != 0:
		return failUsage(env, "profile", nil, "--seconds applies to cpu only; a heap profile is taken at once")
	case *seconds < 0 || *seconds > rpc.ProfileMaxSeconds:
		return failUsage(env, "profile", nil, "--seconds must be 1 to %d", rpc.ProfileMaxSeconds)
	}
	var res rpc.ProfileResult
	if err := rpc.Call(ctx, env.Conn, api.ProfileTake, rpc.ProfileParams{Kind: kind, Seconds: *seconds}, &res); err != nil {
		return fail(env, "profile: %v", err)
	}
	if *jsonOut {
		return printJSON(env, res)
	}
	renderProfile(env, res)
	return 0
}

func renderProfile(env *Env, res rpc.ProfileResult) {
	what := "Memory held now"
	if res.Kind == rpc.ProfileCPU {
		what = fmt.Sprintf("Processor time, sampled for %d seconds", res.Seconds)
	}
	fmt.Fprintln(env.Stdout)
	displayRow(env, env.Stdout, "Profile", what+" · "+chainsBytes(res.Bytes))
	// The path and the command stand on lines of their own, unwrapped, so
	// they can be copied whole.
	fmt.Fprintf(env.Stdout, "%s\n  %s\n", env.dim("File"), sanitizeRunText(dial.DisplayPath(res.Path)))
	fmt.Fprintf(env.Stdout, "%s\n  go tool pprof -top %s\n", env.dim("Read it with"), sanitizeRunText(dial.DisplayPath(res.Path)))
	fmt.Fprintln(env.Stdout)
}
