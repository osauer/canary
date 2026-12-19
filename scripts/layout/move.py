#!/usr/bin/env python3
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

"""Move the repository to the v4 layout.

    python3 scripts/layout/move.py moves     work package 3: the moves
    python3 scripts/layout/move.py module    work package 4: module path /v4

Run from the repository root on a clean tree. Each phase is mechanical and
re-runnable from local main: it moves files with git, rewrites every path,
import string and renamed package clause that names a moved file, writes the
old-to-new map to scripts/layout/moves.tsv, then applies the hand edits in
scripts/layout/patches/<phase>-*.patch in name order. Nothing else changes.
The script and its patches are deleted after the landing.
"""

import os
import re
import subprocess
import sys

OLD_MODULE = "github.com/osauer/canary/v3"
NEW_MODULE = "github.com/osauer/canary/v4"

# Files whose text records history and must keep the paths it names.
KEEP_TEXT = {
    "CHANGELOG.md",
    "scripts/release-ci-legacy-contracts.json",
    "scripts/layout/move.py",
    "scripts/layout/moves.tsv",
}
KEEP_PREFIXES = ("scripts/layout/patches/",)
# Fixture tests of the layout checks name old paths on purpose.
KEEP_TEXT |= {
    "scripts/check-layout_test.sh",
    "scripts/check-repo-paths_test.mjs",
    "scripts/check-agent-hooks_test.sh",
    "scripts/consumer-build_test.sh",
    "scripts/listing-image_test.sh",
}

# Go commands under scripts/ that move to internal/cmd/.
SCRIPT_COMMANDS = [
    "account-data",
    "app-log-audit",
    "check-mcp-server-card",
    "go-doc-audit",
    "go-doc-restore",
    "log-monitor",
    "refresh-fund-sectors",
    "refresh-spx-members",
    "release-ci-wait",
    "release-registry-server",
    "release-sign-ed25519",
    "store-compat",
]
DOCGEN_COMMANDS = ["broker-coverage", "cli-ref", "config-ref", "edge-flex", "mcp-tools"]

# Directory moves: (old, new). A file under old moves to the same place
# under new.
DIR_MOVES = [
    ("canarytest", "pkg/canarytest"),
    ("web/app", "internal/app/web"),
    ("internal/app/http", "internal/app/apphttp"),
    ("scripts/docgen/docs-html", "tools/docs-html"),
    ("cmd/opend-sim", "internal/cmd/opend-sim"),
    ("cmd/wire-assert", "internal/cmd/wire-assert"),
]
# References to these directories as a whole (go test ./scripts/docgen/...).
DIR_REFS = [("scripts/docgen", "internal/cmd/docgen"), ("hooks", "claude-plugin/hooks")]
DIR_MOVES += [(f"scripts/docgen/{c}", f"internal/cmd/docgen/{c}") for c in DOCGEN_COMMANDS]
DIR_MOVES += [(f"scripts/{c}", f"internal/cmd/{c}") for c in SCRIPT_COMMANDS]

# Single-file moves.
FILE_MOVES = [
    ("claims.txt", "scripts/copy-lint/claims.txt"),
    ("copy-lint.txt", "scripts/copy-lint/copy-lint.txt"),
    ("copy-lint.baseline", "scripts/copy-lint/copy-lint.baseline"),
    ("hooks/canary-pre-tool-use_test.sh", "scripts/canary-pre-tool-use_test.sh"),
    ("hooks/exec-policy-parity_test.sh", "scripts/exec-policy-parity_test.sh"),
    ("settings/canary.settings.json", "examples/canary.settings.json"),
]

# Mirrored copies: the root file goes, claude-plugin/ keeps the only copy,
# and every reference names that copy. The two must be identical.
MIRRORS = [
    (".claude-plugin/plugin.json", "claude-plugin/.claude-plugin/plugin.json"),
    ("hooks/hooks.json", "claude-plugin/hooks/hooks.json"),
    ("hooks/pre-tool-use.sh", "claude-plugin/hooks/pre-tool-use.sh"),
    ("hooks/canary-pre-tool-use.sh", "claude-plugin/hooks/canary-pre-tool-use.sh"),
    ("hooks/session-start.sh", "claude-plugin/hooks/session-start.sh"),
    ("scripts/canary-mcp.sh", "claude-plugin/scripts/canary-mcp.sh"),
    ("skills/canary/SKILL.md", "claude-plugin/skills/canary/SKILL.md"),
    ("skills/canary/LICENSE", "claude-plugin/skills/canary/LICENSE"),
]
MIRROR_DIRS = [("skills/canary", "claude-plugin/skills/canary")]

# Files that go without a replacement; the patches remove their callers.
REMOVE = ["scripts/plugin-bundle.sh"]

# Package clauses renamed with their directory: (new dir, old name, new name).
PACKAGE_RENAMES = [("internal/app/web", "appweb", "web")]


def git(*args, capture=True):
    result = subprocess.run(["git", *args], check=True, text=True, capture_output=capture)
    return result.stdout if capture else ""


def tracked():
    return [f for f in git("ls-files", "-z").split("\0") if f]


def is_text(path):
    try:
        with open(path, "rb") as f:
            chunk = f.read(8192)
    except OSError:
        return False
    return b"\0" not in chunk


# A path token starts after one of these characters, or at the start of a
# line; a token preceded by a path segment ("x/web/app") is another path.
BOUNDARY_BEFORE = set(" \t\n\"'`([{<=,:;|>*!")
# Segments that may precede a moved path in a reference that means it:
# relative prefixes, the module path, a repository-root variable, and the
# a/ b/ sides of a patch header.
PREFIX_SEGMENTS = {
    ".",
    "..",
    "$repo_root",
    "${repo_root}",
    "$root",
    "$ROOT",
    "$(CURDIR)",
    "$CLAUDE_PROJECT_DIR",
    "${CLAUDE_PROJECT_DIR}",
    "$(git rev-parse --show-toplevel)",
    "$(RELEASE_SOURCE_DIR)",
    "$RELEASE_SOURCE_DIR",
    "${RELEASE_SOURCE_DIR}",
    "$GITHUB_WORKSPACE",
    "${GITHUB_WORKSPACE}",
}
PATCH_PREFIXES = {"a", "b"}
# The character after a moved path: the path ends there or continues
# below it.
BOUNDARY_AFTER = re.compile(r"[^A-Za-z0-9_\-]|$")


def prefix_allowed(text, start, path):
    """Whether the text before a match at start lets it name a repo path."""
    if start == 0 or text[start - 1] in BOUNDARY_BEFORE:
        return True
    if text[start - 1] != "/":
        return False
    # Walk back over the segment before the slash.
    j = start - 1
    k = j
    while k > 0 and text[k - 1] not in BOUNDARY_BEFORE:
        k -= 1
    segment = text[k:j]
    if segment in PREFIX_SEGMENTS or segment.endswith(("/.", "/..")) or segment in ("./..", "../.."):
        return True
    if all(part in ("", ".", "..") for part in segment.split("/")):
        return True
    if segment.endswith((OLD_MODULE, NEW_MODULE, "pkg.go.dev")):
        return True
    if path.endswith(".patch") and segment in PATCH_PREFIXES:
        return True
    return False


def rewrite_paths(path, text, mapping):
    """Rewrite every reference to an old path in text, longest key first."""
    keys = sorted(mapping, key=len, reverse=True)
    pattern = re.compile("|".join(re.escape(k) for k in keys))
    out = []
    pos = 0
    scan = 0
    while True:
        m = pattern.search(text, scan)
        if not m:
            break
        start, end = m.span()
        # A rejected match is retried one character on, so a shorter key
        # inside it (canarytest inside .../v3/canarytest) still gets its
        # chance.
        scan = start + 1
        old = m.group(0)
        after = text[end:end + 1]
        if after and not BOUNDARY_AFTER.match(after):
            continue
        if after == "/" and old in FILE_KEYS:
            continue
        if not prefix_allowed(text, start, path):
            continue
        # A one-segment directory (hooks, canarytest) is also a word or an
        # identifier: it names the directory only before a slash or after a
        # path prefix such as ./.
        if "/" not in old and after != "/" and (start == 0 or text[start - 1] != "/" or after == "."):
            continue
        out.append(text[pos:start])
        out.append(mapping[old])
        pos = end
        scan = end
    out.append(text[pos:])
    return "".join(out)


FILE_KEYS = set()


def moves_phase():
    files = tracked()
    plan = []  # (old, new, kind)
    for old_dir, new_dir in DIR_MOVES:
        for f in files:
            if f.startswith(old_dir + "/"):
                plan.append((f, new_dir + f[len(old_dir):], "move"))
    for f in files:
        if "/" not in f and f.endswith(".go"):
            plan.append((f, "pkg/canary/" + f, "move"))
    for old, new in FILE_MOVES:
        plan.append((old, new, "move"))
    for old, new in MIRRORS:
        with open(old, "rb") as a, open(new, "rb") as b:
            if a.read() != b.read():
                sys.exit(f"move.py: {old} differs from {new}; reconcile the mirror first")
        plan.append((old, new, "mirror"))
    for old in REMOVE:
        plan.append((old, "", "remove"))
    seen = set()
    for old, _, _ in plan:
        if old in seen:
            sys.exit(f"move.py: {old} is moved twice")
        seen.add(old)
        if old not in files:
            sys.exit(f"move.py: {old} is not tracked")

    for old, new, kind in plan:
        if kind == "move":
            os.makedirs(os.path.dirname(new) or ".", exist_ok=True)
            git("mv", old, new)
        else:
            git("rm", "-q", old)

    # References: every moved or mirrored file, then every moved directory.
    mapping = {}
    for old, new, kind in plan:
        if kind in ("move", "mirror"):
            mapping[old] = new
            FILE_KEYS.add(old)
    for old_dir, new_dir in DIR_MOVES + MIRROR_DIRS + DIR_REFS:
        mapping[old_dir] = new_dir
    mapping[OLD_MODULE + "/canarytest"] = OLD_MODULE + "/pkg/canarytest"
    rewrite_tree(mapping)
    rewrite_root_import()
    for new_dir, old_name, new_name in PACKAGE_RENAMES:
        rename_package(new_dir, old_name, new_name)

    with open("scripts/layout/moves.tsv", "w") as out:
        out.write("# old path\tnew path\tkind (move, mirror: the root copy went and the\n")
        out.write("# claude-plugin/ copy is the only one, remove)\n")
        for old, new, kind in sorted(plan):
            out.write(f"{old}\t{new or '-'}\t{kind}\n")
    git("add", "scripts/layout/moves.tsv")


def rewrite_tree(mapping):
    for f in tracked():
        if f in KEEP_TEXT or f.startswith(KEEP_PREFIXES) or not os.path.isfile(f) or not is_text(f):
            continue
        with open(f, encoding="utf-8", errors="surrogateescape") as fh:
            text = fh.read()
        new = rewrite_paths(f, text, mapping)
        if new != text:
            with open(f, "w", encoding="utf-8", errors="surrogateescape") as fh:
                fh.write(new)


def rewrite_root_import():
    """The root package moves to pkg/canary: its import path changes."""
    for f in tracked():
        if not f.endswith(".go") or not os.path.isfile(f):
            continue
        with open(f) as fh:
            text = fh.read()
        # Only import specs: a string constant naming the module path (a
        # module-root comparison, an analyser's module) keeps it.
        new = re.sub(
            rf'^(\s*(?:import\s+)?(?:[A-Za-z_][A-Za-z0-9_]*\s+|\.\s+|_\s+)?)"{re.escape(OLD_MODULE)}"(\s*(?://.*)?)$',
            rf'\1"{OLD_MODULE}/pkg/canary"\2',
            text,
            flags=re.M,
        )
        if new != text:
            with open(f, "w") as fh:
                fh.write(new)


def rename_package(new_dir, old_name, new_name):
    """Rename a package clause and its unaliased uses in importers."""
    import_path = f"{OLD_MODULE}/{new_dir}"
    for f in tracked():
        if not f.endswith(".go") or not os.path.isfile(f):
            continue
        with open(f) as fh:
            text = fh.read()
        new = text
        if os.path.dirname(f) == new_dir:
            new = re.sub(rf"^package {old_name}\b", f"package {new_name}", new, flags=re.M)
            new = re.sub(rf"^package {old_name}_test\b", f"package {new_name}_test", new, flags=re.M)
            new = re.sub(rf"^// Package {old_name}\b", f"// Package {new_name}", new, flags=re.M)
        elif f'"{import_path}"' in new:
            # An explicit alias equal to the old name goes with it.
            new = new.replace(f'{old_name} "{import_path}"', f'"{import_path}"')
            new = re.sub(rf"\b{old_name}\.", f"{new_name}.", new)
        if new != text:
            with open(f, "w") as fh:
                fh.write(new)


def module_phase():
    for f in tracked():
        if f in KEEP_TEXT or f.startswith(KEEP_PREFIXES) or not os.path.isfile(f) or not is_text(f):
            continue
        if f == "go.sum" or f.endswith("/go.sum"):
            continue
        with open(f, encoding="utf-8", errors="surrogateescape") as fh:
            text = fh.read()
        new = re.sub(re.escape(OLD_MODULE) + r"(?![0-9])", NEW_MODULE, text)
        if new != text:
            with open(f, "w", encoding="utf-8", errors="surrogateescape") as fh:
                fh.write(new)
    refresh_futu_manifest()


def refresh_futu_manifest():
    """The OpenD generated code imports this module by path, so the module
    phase changes it; its manifest binds each generated file by SHA-256.
    Recompute those lines, as `make futu-proto-regen` would (regeneration
    writes the same imports, from the module path it reads)."""
    import hashlib
    manifest = "pkg/futu/internal/pb/MANIFEST"
    lines = []
    with open(manifest) as fh:
        for line in fh:
            parts = line.split()
            if len(parts) == 3 and parts[0] == "go":
                with open(os.path.join(os.path.dirname(manifest), parts[2]), "rb") as gen:
                    line = f"go {hashlib.sha256(gen.read()).hexdigest()} {parts[2]}\n"
            lines.append(line)
    with open(manifest, "w") as fh:
        fh.writelines(lines)


def apply_patches(phase):
    directory = "scripts/layout/patches"
    if not os.path.isdir(directory):
        return
    for name in sorted(os.listdir(directory)):
        if name.startswith(phase + "-") and name.endswith(".patch"):
            git("apply", "--index", os.path.join(directory, name), capture=False)


def gofmt():
    changed = [f for f in git("diff", "--cached", "--name-only", "--diff-filter=AMR").split() if f.endswith(".go")]
    changed += [f for f in git("diff", "--name-only").split() if f.endswith(".go")]
    changed = sorted({f for f in changed if os.path.isfile(f)})
    if changed:
        subprocess.run(["gofmt", "-w", *changed], check=True)


def main():
    if len(sys.argv) != 2 or sys.argv[1] not in ("moves", "module"):
        sys.exit("usage: python3 scripts/layout/move.py moves|module")
    if git("status", "--porcelain"):
        sys.exit("move.py: the tree is not clean")
    phase = sys.argv[1]
    if phase == "moves":
        moves_phase()
    else:
        module_phase()
    gofmt()
    git("add", "-A")
    apply_patches(phase)
    print(f"move.py: {phase} done; review `git diff --cached --stat`")


if __name__ == "__main__":
    main()
