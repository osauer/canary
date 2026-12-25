// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// Selection says which retained reports count: those of the active query, or
// every file.
type Selection struct {
	ActiveQueryFingerprint string
	IncludeAll             bool
}

// QueryFingerprint is the opaque name a query ID has in file names and the
// store, empty without an ID.
func QueryFingerprint(queryID string) string {
	queryID = strings.TrimSpace(queryID)
	if queryID == "" {
		return ""
	}
	digest := sha256.Sum256([]byte("canary.flex-query.v1\x00" + queryID))
	return "query_" + hex.EncodeToString(digest[:16])
}

// ValidQueryFingerprint reports whether value is a name QueryFingerprint makes.
func ValidQueryFingerprint(value string) bool {
	if len(value) != len("query_")+32 || !strings.HasPrefix(value, "query_") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "query_"))
	return err == nil
}

// ScopeFor is the store scope that holds the selection's view.
func ScopeFor(selection Selection) string {
	if ValidQueryFingerprint(selection.ActiveQueryFingerprint) {
		return BaseScope + ":" + selection.ActiveQueryFingerprint
	}
	return BaseScope
}

// fileQueryFingerprint returns tagged=false for pre-generation
// filenames. A filename that claims the tagged namespace but is malformed is
// rejected instead of being silently treated as legacy evidence.
func fileQueryFingerprint(name string) (fingerprint string, tagged bool, err error) {
	if !strings.HasPrefix(name, "flex-query_") {
		return "", false, nil
	}
	rest := strings.TrimPrefix(name, "flex-")
	before, _, ok := strings.Cut(rest, "-")
	if !ok {
		return "", true, fmt.Errorf("malformed generated Flex evidence filename")
	}
	fingerprint = before
	if !ValidQueryFingerprint(fingerprint) {
		return "", true, fmt.Errorf("malformed generated Flex evidence fingerprint")
	}
	return fingerprint, true, nil
}

// Includes reports whether the file named name belongs to the selection.
func (selection Selection) Includes(name string) (bool, error) {
	fingerprint, tagged, err := fileQueryFingerprint(name)
	if err != nil {
		return false, err
	}
	if selection.IncludeAll {
		return true, nil
	}
	if tagged {
		return fingerprint == selection.ActiveQueryFingerprint, nil
	}
	if selection.ActiveQueryFingerprint == "" {
		return true, nil
	}
	return false, nil
}
