// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/mcp"
)

func TestMCPHelpExitsWithOpenInput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old }()
	for _, arg := range []string{"--help", "-h"} {
		if profile, code := parseMCPArgs([]string{arg}, os.Stdout, os.Stderr); code != 0 || profile != "" {
			t.Fatalf("help would start profile=%q code=%d", profile, code)
		}
		if code := runMCP([]string{arg}); code != 0 {
			t.Fatalf("help exit %d", code)
		}
	}
}

// The help names every profile the flag accepts.
func TestMCPHelpNamesEveryProfile(t *testing.T) {
	var out bytes.Buffer
	printMCPUsage(&out)
	if want := "--profile full|desk|monitor"; !strings.Contains(out.String(), want) {
		t.Errorf("usage lacks %q", want)
	}
	for _, profile := range []mcp.Profile{mcp.ProfileFull, mcp.ProfileDesk, mcp.ProfileMonitor} {
		if !strings.Contains(out.String(), "The "+string(profile)+" profile") {
			t.Errorf("help does not describe the %s profile", profile)
		}
	}
}
