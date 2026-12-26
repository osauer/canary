// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package productidentity

import "runtime/debug"

// BuildRevision names the commit this binary was built from, short form, with
// "+modified" for a dirty tree; "unknown" when the build carries no VCS stamp.
func BuildRevision() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	revision, modified := "", false
	for _, setting := range bi.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	if revision == "" {
		return "unknown"
	}
	revision = revision[:min(len(revision), 8)]
	if modified {
		revision += "+modified"
	}
	return revision
}
