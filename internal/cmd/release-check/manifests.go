// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var hookFallbackSemverRE = regexp.MustCompile(`(?m)^plugin_semver="([0-9][0-9.]*)"`)

func readJSONObject(path string) (map[string]any, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc == nil {
		return nil, fmt.Errorf("%s must contain a JSON object", path)
	}
	return doc, nil
}

func jsonStringField(doc map[string]any, field string) string {
	v, _ := doc[field].(string)
	return v
}

func checkPluginVersion(path, version string) error {
	if !releaseVersionRE.MatchString(version) {
		return fmt.Errorf("version must look like vX.Y.Z (got %s)", version)
	}
	expected := strings.TrimPrefix(version, "v")
	doc, err := readJSONObject(path)
	if err != nil {
		return err
	}
	got := jsonStringField(doc, "version")
	if got != expected {
		return fmt.Errorf("%s version is %q, want exact %q", path, got, expected)
	}
	return nil
}

func checkRegistryVersion(root string) error {
	srvDoc, err := readJSONObject(filepath.Join(root, "server.json"))
	if err != nil {
		return err
	}
	plgDoc, err := readJSONObject(filepath.Join(root, "claude-plugin", ".claude-plugin", "plugin.json"))
	if err != nil {
		return err
	}
	reg := jsonStringField(srvDoc, "version")
	plg := jsonStringField(plgDoc, "version")
	if reg == "" || plg == "" || reg != plg {
		return fmt.Errorf("server.json version (%s) != claude-plugin/.claude-plugin/plugin.json version (%s); keep them in lockstep", reg, plg)
	}
	desc := jsonStringField(srvDoc, "description")
	if desc == "" {
		return errors.New("server.json has no description; the MCP Registry requires one")
	}
	if n := utf8.RuneCountInString(desc); n > 100 {
		return fmt.Errorf("server.json description is %d characters; the MCP Registry caps it at 100\n  %s", n, desc)
	}
	return nil
}

func majorMinor(v string) (string, bool) {
	parts := strings.Split(v, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "." + parts[1], true
}

func checkHookVersion(root string) error {
	hookPath := filepath.Join(root, "claude-plugin", "hooks", "session-start.sh")
	raw, err := os.ReadFile(hookPath)
	if err != nil {
		return err
	}
	matches := hookFallbackSemverRE.FindAllStringSubmatch(string(raw), -1)
	if len(matches) != 1 {
		return fmt.Errorf("expected exactly one fallback plugin_semver=\"X.Y.Z\" assignment in %s, found %d", hookPath, len(matches))
	}
	fallback := matches[0][1]
	plgDoc, err := readJSONObject(filepath.Join(root, "claude-plugin", ".claude-plugin", "plugin.json"))
	if err != nil {
		return err
	}
	plugin := jsonStringField(plgDoc, "version")
	fbMM, ok1 := majorMinor(fallback)
	plgMM, ok2 := majorMinor(plugin)
	if !ok1 || !ok2 {
		return fmt.Errorf("could not parse major.minor (fallback=%s, plugin.json=%s)", fallback, plugin)
	}
	if fbMM != plgMM {
		return fmt.Errorf("claude-plugin/hooks/session-start.sh fallback plugin_semver (%s, major.minor %s) and claude-plugin/.claude-plugin/plugin.json (%s, major.minor %s) disagree on major.minor; bump the constant to match plugin.json", fallback, fbMM, plugin, plgMM)
	}
	return nil
}

func checkNPMVersion(root string) error {
	npmDoc, err := readJSONObject(filepath.Join(root, "packaging", "npm", "canary-mcp", "package.json"))
	if err != nil {
		return err
	}
	plgDoc, err := readJSONObject(filepath.Join(root, "claude-plugin", ".claude-plugin", "plugin.json"))
	if err != nil {
		return err
	}
	npmVer := jsonStringField(npmDoc, "version")
	plgVer := jsonStringField(plgDoc, "version")
	if npmVer == "" || plgVer == "" || npmVer != plgVer {
		return fmt.Errorf("packaging/npm/canary-mcp/package.json version (%s) != claude-plugin/.claude-plugin/plugin.json version (%s); keep them in lockstep", npmVer, plgVer)
	}
	return nil
}

func cmdPluginVersion(args []string) (int, error) {
	if len(args) != 2 {
		return 2, errors.New("usage: release-check plugin-version <path> vX.Y.Z")
	}
	if err := checkPluginVersion(args[0], args[1]); err != nil {
		return 1, err
	}
	return 0, nil
}

func cmdRegistryVersion(args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check registry-version")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := checkRegistryVersion(root); err != nil {
		return 1, err
	}
	return 0, nil
}

func cmdHookVersion(args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check hook-version")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := checkHookVersion(root); err != nil {
		return 1, err
	}
	return 0, nil
}

func cmdNPMVersion(args []string) (int, error) {
	if len(args) != 0 {
		return 2, errors.New("usage: release-check npm-version")
	}
	root, err := repoTopLevel()
	if err != nil {
		return 1, err
	}
	if err := checkNPMVersion(root); err != nil {
		return 1, err
	}
	return 0, nil
}
