// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"
)

// maxExtensionManifest bounds the read of another product's manifest.
const maxExtensionManifest = 1 << 20

// claudeExtensionWarning says when the Canary extension (canary.mcpb) is
// installed beside the config entry setup writes, because Claude Desktop then
// starts both. Claude Desktop unpacks each extension into its own folder under
// "Claude Extensions", next to its config file. The result is empty when there
// is nothing to say. It only reads: removing an extension is the user's to do,
// in Claude Desktop.
func claudeExtensionWarning(configPath, binPath string) string {
	root := filepath.Join(filepath.Dir(configPath), "Claude Extensions")
	folders, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		return "Setup could not check whether the Canary extension is also installed. If it is listed\n" +
			"in Claude Desktop's settings under Extensions, remove it there: two copies would run."
	}
	for _, folder := range folders {
		dir := filepath.Join(root, folder.Name())
		// The extension's own binary ran setup, so the new entry needs it.
		if strings.HasPrefix(binPath, dir+string(filepath.Separator)) {
			continue
		}
		version, ok := canaryExtensionVersion(filepath.Join(dir, "manifest.json"))
		if !ok {
			continue
		}
		installed := "installed"
		if semver.IsValid("v" + version) {
			installed = fmt.Sprintf("installed (version %s)", version)
		}
		return "Claude Desktop also has the Canary extension " + installed + ".\n" +
			"While both are on, Claude runs two copies of Canary, and the extension's copy does\n" +
			"not update itself. Remove the extension in Claude Desktop's settings, under Extensions.\n" +
			"Setup has not changed it."
	}
	return ""
}

// canaryExtensionVersion reads an extension's manifest and reports whether it
// is the bundle scripts/build-mcpb.sh builds: Canary's repository and Canary's
// launcher, under the current name or the earlier ibkr one. The name alone
// proves nothing, since any extension may call itself canary.
func canaryExtensionVersion(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxExtensionManifest))
	if err != nil {
		return "", false
	}
	var manifest struct {
		Version    string `json:"version"`
		Repository struct {
			URL string `json:"url"`
		} `json:"repository"`
		Server struct {
			EntryPoint string `json:"entry_point"`
		} `json:"server"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return "", false
	}
	switch manifest.Repository.URL + " " + manifest.Server.EntryPoint {
	case "https://github.com/osauer/canary server/canary", "https://github.com/osauer/ibkr server/ibkr":
		return manifest.Version, true
	}
	return "", false
}
