// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import test from "node:test";

import { check } from "./check-repo-paths.mjs";

// fixture builds a Git checkout whose README names one path of each kind.
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), "canary-repo-paths-test-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const write = (file, body) => {
    mkdirSync(dirname(join(root, file)), { recursive: true });
    writeFileSync(join(root, file), body);
  };
  write("go.mod", "module example.test/m/v4\n\ngo 1.22\n");
  write("pkg/client/client.go", "package client\n");
  write("cmd/tool/main.go", "package main\n");
  write("cmd/app/main.go", "package main\n");
  write("internal/update/key.asc", "key\n");
  write("internal/flex/flex.go", "package flex\n");
  write("docs/docs/start/install.md", "# Install\n");
  write("docs/docs/operate/orders.md", "# Orders\n");
  write("docs/site/index.html", "<p>site</p>\n");
  write("install.sh", 'REPO="osauer/canary"\nKEY_URL="https://raw.githubusercontent.com/${REPO}/${VERSION}/internal/update/key.asc"\n');
  write("npm/pkg/lib/verify.js", "// The key matches internal/update/key.asc; MCP calls tools/list.\n");
  write("docs/card.json", '{"methods": ["tools/list"], "source": "cmd/tool/main.go"}\n');
  write("tools/list.txt", "not the MCP method\n");
  write("docs/docs/zh-hant/start/install.md", "[orders](../operate/orders.md) [site](../../site/index.html)\n");
  write(
    "README.md",
    [
      "[install](docs/docs/start/install.md#steps)",
      "See `internal/update/key.asc:12` and `go run ./cmd/tool --help`.",
      "The type `internal/flex.Manifest` and the lines `pkg/client/client.go:3,9`.",
      "Import `example.test/m/v4/pkg/client`, install `example.test/m/v4/cmd/tool@latest`.",
      "https://github.com/osauer/canary/blob/main/pkg/client/client.go",
      "https://raw.githubusercontent.com/osauer/canary/${tag}/internal/update/key.asc",
      "A frozen tree: https://github.com/osauer/canary/blob/v3.1.0/gone/at/head.go",
      "Placeholders: `internal/<package>/doc.go`, `docs/docs/operate/*.md`, `./pkg/...`.",
      "Not repository paths: `dist/pages`, `a/b`, [site](https://example.com/x).",
      "",
    ].join("\n"),
  );
  execFileSync("git", ["-C", root, "init", "-q"]);
  execFileSync("git", ["-C", root, "add", "."]);
  return root;
}

function mv(root, from, to) {
  mkdirSync(dirname(join(root, to)), { recursive: true });
  execFileSync("git", ["-C", root, "mv", from, to]);
}

test("every named path resolves in a conforming tree", (t) => {
  const root = fixture(t);
  const { problems, count } = check(root);
  assert.deepEqual(problems, []);
  assert.ok(count >= 10, `only ${count} references found`);
});

test("a moved file fails every reference to it", (t) => {
  const root = fixture(t);
  mv(root, "internal/update/key.asc", "internal/release/key.asc");
  const { problems } = check(root);
  const named = problems.map((p) => p.replace(/ -> .*/, "")).sort();
  assert.deepEqual(named, [
    "README.md: code internal/update/key.asc:12",
    "README.md: raw https://raw.githubusercontent.com/osauer/canary/${tag}/internal/update/key.asc",
    "install.sh: raw https://raw.githubusercontent.com/${REPO}/${VERSION}/internal/update/key.asc",
    "npm/pkg/lib/verify.js: code internal/update/key.asc",
  ]);
});

test("a moved package fails its import path, command path and links", (t) => {
  const root = fixture(t);
  mv(root, "cmd/tool", "internal/cmd/tool");
  mv(root, "pkg/client", "pkg/api");
  const { problems } = check(root);
  const named = problems.map((p) => p.replace(/ -> .*/, "")).sort();
  assert.deepEqual(named, [
    "README.md: code ./cmd/tool",
    "README.md: code pkg/client/client.go:3,9",
    "README.md: github https://github.com/osauer/canary/blob/main/pkg/client/client.go",
    "README.md: import example.test/m/v4/cmd/tool",
    "README.md: import example.test/m/v4/pkg/client",
    "docs/card.json: code cmd/tool/main.go",
  ]);
});

test("a path under a retired root directory stays checked after it is gone", (t) => {
  const root = fixture(t);
  writeFileSync(join(root, "AGENTS.md"), "The app lives in `web/app/app.js`; the hook in `hooks/guard.sh`.\n");
  mkdirSync(join(root, "web/app"), { recursive: true });
  writeFileSync(join(root, "web/app/app.js"), "app\n");
  mkdirSync(join(root, "hooks"), { recursive: true });
  writeFileSync(join(root, "hooks/guard.sh"), "guard\n");
  execFileSync("git", ["-C", root, "add", "."]);
  assert.deepEqual(check(root).problems, []);
  mv(root, "web/app/app.js", "internal/app/web/app.js");
  mv(root, "hooks/guard.sh", "claude-plugin/hooks/guard.sh");
  const named = check(root).problems.map((p) => p.replace(/ -> .*/, "")).sort();
  assert.deepEqual(named, ["AGENTS.md: code hooks/guard.sh", "AGENTS.md: code web/app/app.js"]);
});

test("a translation's link resolves to the English page the site serves", (t) => {
  const root = fixture(t);
  mv(root, "docs/docs/operate/orders.md", "docs/docs/operate/order-entry.md");
  const { problems } = check(root);
  assert.equal(problems.length, 1, problems.join("\n"));
  assert.match(problems[0], /^docs\/docs\/zh-hant\/start\/install\.md: link \.\.\/operate\/orders\.md/);
});

test("after a major bump every import path at the old major fails", (t) => {
  const root = fixture(t);
  writeFileSync(join(root, "go.mod"), "module example.test/m/v5\n\ngo 1.22\n");
  const { problems } = check(root);
  assert.equal(problems.length, 2, problems.join("\n"));
  for (const problem of problems) {
    assert.match(problem, /README\.md: major example\.test\/m\/v4 -> module major v4, but go\.mod declares v5/);
  }
});

test("the generated v3 to v4 import map is skipped, and only it", (t) => {
  const root = fixture(t);
  writeFileSync(join(root, "docs/docs/start/install.md"), "# Install\n\n<!-- importer-map:begin (generated) -->\n`web/app/gone.js` and `example.test/m/v3/old`\n<!-- importer-map:end -->\n\nAfter the block: `internal/update/missing.asc`.\n");
  const named = check(root).problems.map((p) => p.replace(/ -> .*/, ""));
  assert.deepEqual(named, ["docs/docs/start/install.md: code internal/update/missing.asc"]);
});

test("a nested Markdown page, a Go comment and the Codex rules are checked too", (t) => {
  const root = fixture(t);
  const write = (file, body) => {
    mkdirSync(dirname(join(root, file)), { recursive: true });
    writeFileSync(join(root, file), body);
  };
  write("internal-docs/design/kept.md", "# Kept\n");
  write("internal/flex/AGENTS.md", "Follow the [root rules](../README.md).\n");
  write("internal/flex/doc.go", "// Package flex follows internal-docs/design/kept.md and internal-docs/design/gone.md.\npackage flex\n");
  write(".codex/rules/canary.rules", '# justification cites docs/docs/operate/gone.md\nprefix_rule(pattern = ["x"])\n');
  write("internal/flex/flex_test.go", "// A fixture names internal-docs/design/fixture-only.md on purpose.\npackage flex\n");
  execFileSync("git", ["-C", root, "add", "."]);
  const { problems } = check(root);
  assert.deepEqual(problems.sort(), [
    ".codex/rules/canary.rules: code docs/docs/operate/gone.md -> docs/docs/operate/gone.md is not in the tree",
    "internal/flex/AGENTS.md: link ../README.md -> internal/README.md is not in the tree",
    "internal/flex/doc.go: code internal-docs/design/gone.md -> internal-docs/design/gone.md is not in the tree",
  ].sort());
});
