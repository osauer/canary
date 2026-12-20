// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Every repository path and module import path that the published and agent
// documentation names resolves in the tree, so a file that moves cannot
// leave a dead reference behind. scripts/check-pages-links.mjs covers the site's own URLs;
// this covers paths into the repository.
//
// What counts as a named path, in the files under SOURCES:
//   - a relative Markdown link target, resolved from the linking file;
//   - a github.com/osauer/canary blob, tree or raw URL, and a
//     raw.githubusercontent.com URL for this repository (or a shell variable
//     holding it), at main, HEAD or a shell variable (a release tag names a
//     frozen tree and is not checked);
//   - the module path from go.mod followed by a package path, and any other
//     major version of that module path, which fails outright;
//   - in a Markdown code span, and anywhere in a script or manifest, a word
//     whose first segment is a tracked (or retired) root directory, such as
//     `internal/update/github.go:80` or `./cmd/canary`.
//
//   node scripts/check-repo-paths.mjs          check the repository
//   node scripts/check-repo-paths.mjs <root>   check another checkout

import { execFileSync } from "node:child_process";
import { readFileSync, existsSync } from "node:fs";
import path from "node:path";

export const SOURCES = ["README.md", "AGENTS.md", "install.sh", "docs", "npm", "claude-plugin", ".agents", ".codex", ".github", "internal-docs"];

// Beyond SOURCES, every tracked Markdown page is checked wherever it sits
// (internal/app/web/AGENTS.md lost its links in the v4 move unnoticed), and
// every Go file for the Markdown pages its comments and strings cite.

// Files that name paths on purpose before they exist, with the reason.
export const EXEMPT = new Map([
  ["CHANGELOG.md", "release history names each path as it was when that release shipped"],
]);

// References that name a path outside today's tree on purpose, with the
// reason. Keyed by the naming file and the resolved target.
export const EXEMPT_REFS = [
  ["internal-docs/design/localisation.md", "docs/docs/zh-hans", "the generated Simplified tree, which must never be tracked"],
  ["internal-docs/design/localisation.md", "internal/i18n", "a proposed package; product translation is not built"],
  ["docs/docs/reference/releases.md", "module major v3, but go.mod declares v4", "the release history names the /v3 module of v3.38.0 to v3.57"],
  ["pkg/canary/doc.go", "module major v3, but go.mod declares v4", "the package doc names the v3 module path a program moves from"],
  ["docs/llms-full.txt", "module major v3, but go.mod declares v4", "the v3.38 release note and the module history name the /v3 path"],
];

// Root directories retired by the v4 layout. A code span that names a path
// under one stays checked after the directory is gone, so a reference the
// move missed fails instead of dropping out of the check.
export const RETIRED_ROOTS = ["canarytest", "hooks", "settings", "skills", "web"];

const BARE = /\.(sh|mjs|js|ts|json|toml|ya?ml|rules)$/i;

const TEXT = /\.(md|markdown|html|txt|json|sh|mjs|js|ts|yml|yaml|toml|rules|go)$/i;
const PLACEHOLDER = /[*<>{}$[\]|]|\.\.\.\//;

export function tracked(root) {
  const out = execFileSync("git", ["-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard"], { encoding: "utf8", maxBuffer: 64 << 20 });
  const files = new Set();
  const dirs = new Set();
  for (const file of out.split("\0")) {
    if (!file || !existsSync(path.join(root, file))) {
      continue;
    }
    files.add(file);
    let dir = path.posix.dirname(file);
    while (dir !== ".") {
      dirs.add(dir);
      dir = path.posix.dirname(dir);
    }
  }
  return { files, dirs };
}

export function modulePath(root) {
  const mod = readFileSync(path.join(root, "go.mod"), "utf8").match(/^module\s+(\S+)/m);
  return mod ? mod[1] : "";
}

function clean(raw) {
  let p = raw.trim();
  p = p.replace(/[#?].*$/, "");
  p = p.replace(/[.,;:)'"]+$/, "");
  p = p.replace(/:\d+(?:[-,]\d+)*$/, "");
  // A Go identifier after a package path: internal/flexstmt.CanonicalQueryManifest.
  p = p.replace(/^(.*\/[^/.]+)\.[A-Z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)*$/, "$1");
  p = p.replace(/\/\.\.\.$/, "");
  p = p.replace(/^\.\//, "");
  p = p.replace(/\/+$/, "");
  try {
    p = decodeURIComponent(p);
  } catch {
    // Leave a malformed escape as written; it will fail to resolve.
  }
  return p;
}

// references lists the repository paths a file names, as
// { kind, raw, target } with target relative to the repository root.
export function references(file, text, ctx) {
  const out = [];
  const add = (kind, raw, target) => out.push({ kind, raw, target });
  const isMarkdown = /\.(md|markdown)$/i.test(file);

  if (isMarkdown) {
    const links = [
      ...text.matchAll(/\]\(\s*<?([^)\s>]+)>?(?:\s+"[^"]*")?\s*\)/g),
      ...text.matchAll(/^\s{0,3}\[[^\]]+\]:\s*<?(\S+?)>?(?:\s|$)/gm),
    ];
    for (const match of links) {
      const raw = match[1];
      if (/^[a-z][a-z0-9+.-]*:/i.test(raw) || raw.startsWith("#") || raw.startsWith("/") || PLACEHOLDER.test(raw)) {
        continue;
      }
      const target = clean(raw);
      if (!target) {
        continue;
      }
      const ref = { kind: "link", raw, target: path.posix.normalize(path.posix.join(path.posix.dirname(file), target)) };
      const translated = file.match(TRANSLATED);
      if (translated) {
        // The builder writes a translation beside the English page's links,
        // so a link that leaves the language tree resolves from there.
        ref.alt = path.posix.normalize(path.posix.join(path.posix.dirname(`docs/docs/${translated[2]}`), target));
      }
      out.push(ref);
    }
  }

  for (const match of text.matchAll(/https:\/\/github\.com\/osauer\/canary\/(?:blob|tree|raw)\/([^/\s]+)\/([^\s)"'`<>\]]+)/g)) {
    if (isLiveRef(match[1])) {
      add("github", match[0], clean(match[2]));
    }
  }
  for (const match of text.matchAll(/https:\/\/raw\.githubusercontent\.com\/(?:osauer\/canary|\$\{?[A-Za-z_][A-Za-z0-9_]*\}?)\/([^/\s]+)\/([^\s)"'`<>\]]+)/g)) {
    if (isLiveRef(match[1])) {
      add("raw", match[0], clean(match[2]));
    }
  }

  const major = ctx.module.match(/^(.*)\/v(\d+)$/);
  if (major) {
    // An import path at another major of this module: after a major bump
    // every such string is rewritten or named as history in EXEMPT_REFS.
    const base = major[1].replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    for (const match of text.matchAll(new RegExp(`${base}/v(\\d+)\\b`, "g"))) {
      if (match[1] !== major[2]) {
        add("major", match[0], `module major v${match[1]}, but go.mod declares v${major[2]}`);
      }
    }
  }

  if (ctx.module) {
    const escaped = ctx.module.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    for (const match of text.matchAll(new RegExp(`${escaped}/([A-Za-z0-9_./-]+)`, "g"))) {
      const target = clean(match[1].replace(/@.*$/, ""));
      if (target && !PLACEHOLDER.test(match[1])) {
        add("import", `${ctx.module}/${match[1]}`, target);
      }
    }
  }

  if (BARE.test(file)) {
    // Scripts, manifests and code comments name files without Markdown. A
    // bare word must end in a file name with an extension: tools/list is an
    // MCP method, not a directory.
    for (const match of text.matchAll(/(?<![\w./${}-])([A-Za-z0-9_.-]+\/[A-Za-z0-9_./-]*[A-Za-z0-9_])/g)) {
      const target = clean(match[1]);
      if (ctx.rootDirs.has(target.split("/")[0]) && /\.[A-Za-z0-9]+$/.test(path.posix.basename(target))) {
        add("code", match[1], path.posix.normalize(target));
      }
    }
  }

  if (/\.go$/i.test(file)) {
    // Go comments and strings cite design pages and handbook pages; a page
    // that moves or goes must take its citations with it.
    for (const match of text.matchAll(/(?<![\w./-])((?:internal-docs|docs\/docs)\/[A-Za-z0-9_./-]*\.md)\b/g)) {
      add("code", match[1], path.posix.normalize(clean(match[1])));
    }
  }

  if (isMarkdown) {
    for (const match of text.matchAll(/(`+)([^`]+?)\1/g)) {
      for (const word of match[2].split(/\s+/)) {
        if (PLACEHOLDER.test(word) || /^[a-z]+:\/\//i.test(word) || word.includes("=")) {
          continue;
        }
        const target = clean(word);
        const first = target.split("/")[0];
        if (!target.includes("/") || !ctx.rootDirs.has(first)) {
          continue;
        }
        add("code", word, path.posix.normalize(target));
      }
    }
  }
  return out;
}

function isLiveRef(ref) {
  return ref === "main" || ref === "HEAD" || /^\$\{?[A-Za-z_][A-Za-z0-9_]*\}?$/.test(ref);
}

// A translated page that links a page with no translation is sent to the
// English page by the site builder (tools/docs-html), so such a
// link resolves when the English page exists.
const TRANSLATED = /^docs\/docs\/([a-z]{2}(?:-[a-z]+)?)\/(.+)$/;

export function resolves(ref, tree) {
  if (ref.kind === "major") {
    return false;
  }
  if (ref.alt && (tree.files.has(ref.alt) || tree.dirs.has(ref.alt))) {
    return true;
  }
  if (ref.kind === "link") {
    const translated = ref.target.match(TRANSLATED);
    if (translated && !tree.files.has(ref.target) && tree.dirs.has(`docs/docs/${translated[1]}`)) {
      const english = `docs/docs/${translated[2]}`;
      return tree.files.has(english) || tree.dirs.has(english);
    }
  }
  if (ref.kind === "import") {
    for (const file of tree.files) {
      if (path.posix.dirname(file) === ref.target && file.endsWith(".go")) {
        return true;
      }
    }
    return false;
  }
  return tree.files.has(ref.target) || tree.dirs.has(ref.target);
}

export function check(root) {
  const tree = tracked(root);
  const rootDirs = new Set([...tree.dirs].filter((dir) => !dir.includes("/")).concat(RETIRED_ROOTS));
  const ctx = { module: modulePath(root), rootDirs };
  const problems = [];
  let count = 0;
  for (const file of [...tree.files].sort()) {
    const inSource =
      SOURCES.some((source) => file === source || file.startsWith(`${source}/`)) ||
      /\.(md|markdown)$/i.test(file) ||
      (/\.go$/i.test(file) && !/_test\.go$/.test(file) && !/(^|\/)testdata\//.test(file));
    if (!inSource || !TEXT.test(file) || EXEMPT.has(file)) {
      continue;
    }
    // The v3 to v4 import map names the old paths on purpose; it is held
    // to the move map by scripts/importer-map.py --check instead.
    const text = readFileSync(path.join(root, file), "utf8").replace(/<!-- importer-map:begin[\s\S]*?<!-- importer-map:end -->/g, "");
    for (const ref of references(file, text, ctx)) {
      count++;
      if (EXEMPT_REFS.some(([from, target]) => from === file && target === ref.target)) {
        continue;
      }
      if (!resolves(ref, tree)) {
        problems.push(`${file}: ${ref.kind} ${ref.raw} -> ${ref.target} is not in the tree`);
      }
    }
  }
  return { problems, count };
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const root = path.resolve(process.argv[2] ?? execFileSync("git", ["rev-parse", "--show-toplevel"], { encoding: "utf8" }).trim());
  const { problems, count } = check(root);
  if (problems.length > 0) {
    console.error(`repo path check failed: ${problems.length} of ${count} named paths do not resolve:`);
    for (const problem of problems) {
      console.error(`  - ${problem}`);
    }
    process.exit(1);
  }
  console.log(`repo path check: all ${count} named repository paths resolve`);
}
