// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package policyfiles

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// legacyPolicyDir is where the four policy files lived through v3.34.1,
// whatever XDG_CONFIG_HOME said. v3.35.0 moved their default under the XDG
// config root when that variable is set (config.PolicyDir), so that two
// daemons can keep separate policies, and read the old directory no more: a
// daemon with a non-default XDG_CONFIG_HOME that was updated across v3.35.0
// found no files, wrote Canary's defaults and ran on them, with the owner's
// limits left unread in the old directory.
const legacyPolicyDir = "~/.config/ibkr/policies"

// Ensure actions of the adoption step.
const (
	// ActionAdopted: the file from the old directory was copied to
	// where this daemon reads its policies.
	ActionAdopted = "adopted"
	// ActionLeftToDaemon: the ensure step ran without the daemon's
	// record (the installer's canary policy ensure) and found a file in
	// the old directory, so it wrote no default: the daemon decides at start.
	ActionLeftToDaemon = "left_to_daemon"
)

// LegacyPath returns the old-directory twin of a policy file that sits
// at its default place under a different XDG config root, or "" when there
// is none: the directories are the same, the path was set explicitly
// elsewhere (policy_file), or no regular file is there.
func LegacyPath(path string) string {
	if path == "" {
		return ""
	}
	oldDir := filepath.Clean(stateio.ExpandUserPath(legacyPolicyDir))
	newDir := filepath.Clean(stateio.ExpandUserPath(config.PolicyDir()))
	if oldDir == newDir || filepath.Dir(filepath.Clean(path)) != newDir {
		return ""
	}
	if a, err := filepath.EvalSymlinks(oldDir); err == nil {
		if b, err := filepath.EvalSymlinks(newDir); err == nil && a == b {
			return ""
		}
	}
	legacy := filepath.Join(oldDir, filepath.Base(path))
	if info, err := os.Stat(legacy); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return legacy
}

// policyActiveLines is a policy file without its comments and blank lines.
// Canary's defaults differ between releases only in comments, which name the
// release that wrote them, so two files with the same active lines hold the
// same settings whichever release wrote them.
func policyActiveLines(data []byte) string {
	var b strings.Builder
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(stripTOMLComment(line))
		if line == "" {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// stripTOMLComment cuts a line at the first '#' outside a quoted string.
func stripTOMLComment(line string) string {
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case quote == '"' && c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#':
			return line[:i]
		}
	}
	return line
}

// Outcomes of settling one policy file against its twin in the old directory.
const (
	policyDirAdopted         = "adopted"          // nothing was at the new place
	policyDirReplacedDefault = "replaced_default" // Canary's untouched defaults were
	policyDirSame            = "same"             // the two files were identical
	policyDirKeptBoth        = "kept_both"        // both carried settings of the owner's
)

// DirSettlement records that a policy file was settled against its
// twin in the old directory, once. From then on the old file is never read
// again for it: without the record the first later change to an adopted
// file, by the owner or by a start-up migration, would make the two differ
// and every later start would report a conflict with a file that is merely
// stale. It also keeps a file the owner deleted on purpose from coming back.
type DirSettlement struct {
	Legacy       string    `json:"legacy"`
	LegacySHA256 string    `json:"legacy_sha256"`
	Outcome      string    `json:"outcome"`
	At           time.Time `json:"at"`
}

const policyDirKeptBothNote = "this file is in use; a different one from before v3.35.0 is at %s and is not read. Both carry settings of yours, so Canary replaces neither: copy what you want to keep into this file"

// StandingNote is what policy show says about a file kept beside a different
// one in the old directory for as long as that old file is there, else "".
func (s DirSettlement) StandingNote() string {
	if s.Outcome != policyDirKeptBoth {
		return ""
	}
	if _, err := os.Stat(s.Legacy); err != nil {
		return ""
	}
	return fmt.Sprintf(policyDirKeptBothNote, s.Legacy)
}

// AdoptLegacyFiles settles each policy file that has a twin in the old
// directory and is not in settled yet, and returns what it did with the
// outcome to record. The caller has established that the old files are this
// daemon's (legacyPolicyDirIsOurs). The old file is copied to where this
// daemon reads its policies when nothing is there, or when what is there
// still holds Canary's defaults untouched, which is what the affected
// releases wrote; that default is kept as a backup. A file the owner has
// edited at the new place is never replaced: both stay, and the note says
// which one is in use. The old directory is only read.
func AdoptLegacyFiles(set FileSet, release string, now time.Time, settled map[string]DirSettlement) ([]FileAction, map[string]DirSettlement) {
	if now.IsZero() {
		now = time.Now()
	}
	var out []FileAction
	outcomes := map[string]DirSettlement{}
	for _, k := range []struct {
		name, path string
		template   func(string) []byte
	}{
		{FileRulebook, set.Rulebook, RulebookTemplate},
		{FileProtection, set.Protection, ProtectionTemplate},
		{FileOpportunity, set.Opportunity, OpportunityTemplate},
		{FileConstitution, set.Constitution, func(release string) []byte {
			return ConstitutionTemplateFrom(release, set.OrderGateSource, set.OrderGateSourceRead)
		}},
	} {
		if _, done := settled[k.path]; done {
			continue
		}
		legacy := LegacyPath(k.path)
		if legacy == "" {
			continue
		}
		old, err := os.ReadFile(legacy)
		if err != nil {
			continue
		}
		act := FileAction{Policy: k.name, Path: k.path, Action: ActionAdopted}
		outcome := policyDirAdopted
		current, err := os.ReadFile(k.path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			act.Notes = append(act.Notes, "copied from "+legacy+", where this daemon's policy files lived before v3.35.0")
			if err := WritePrivateExclusive(k.path, old); err != nil {
				act.Action, act.Error = ActionFailed, "adopt "+legacy+": "+err.Error()
			}
		case err != nil:
			continue
		case bytes.Equal(current, old):
			act.Action, outcome = ActionUnchanged, policyDirSame
		case policyActiveLines(current) == policyActiveLines(k.template(release)):
			outcome = policyDirReplacedDefault
			act.Notes = append(act.Notes, "copied from "+legacy+", where this daemon's policy files lived before v3.35.0; the file it replaced held Canary's defaults untouched")
			backup := fmt.Sprintf("%s.bak-%s-%s", k.path, sanitizeReleaseLabel(release), now.UTC().Format("20060102T150405Z"))
			if err := WritePrivateExclusive(backup, current); err != nil {
				act.Action, act.Error = ActionFailed, "backup: "+err.Error()
			} else if err := WritePrivate(k.path, old); err != nil {
				act.Action, act.Error = ActionFailed, "adopt "+legacy+": "+err.Error()
			} else {
				act.Backup = backup
			}
		default:
			act.Action, outcome = ActionUnchanged, policyDirKeptBoth
			act.Notes = append(act.Notes, fmt.Sprintf(policyDirKeptBothNote, legacy))
		}
		out = append(out, act)
		if act.Action != ActionFailed {
			outcomes[k.path] = DirSettlement{Legacy: legacy, LegacySHA256: policyFileDigest(old), Outcome: outcome, At: now.UTC()}
		}
	}
	return out, outcomes
}
