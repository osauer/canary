#!/usr/bin/env bash
# Copyright (c) 2026 Oliver Sauer
# SPDX-License-Identifier: MIT

set -euo pipefail

repo_root=$(cd "$(dirname "$0")/.." && pwd)
script="$repo_root/scripts/publish-npm-mcp.sh"
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/canary-publish-npm-mcp-test.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

pkg_copy="$tmpdir/canary-mcp"
cp -R "$repo_root/packaging/npm/canary-mcp" "$pkg_copy"
node -e '
const fs = require("fs");
const p = process.argv[1];
const pkg = JSON.parse(fs.readFileSync(p, "utf8"));
pkg.version = "3.55.1";
fs.writeFileSync(p, JSON.stringify(pkg, null, 2) + "\n");
' "$pkg_copy/package.json"

# Generate an isolated Ed25519 keypair and signed SHA256SUMS fixture.
node - "$tmpdir" <<'NODE'
const crypto = require('crypto');
const fs = require('fs');
const path = require('path');

const dir = process.argv[2];
const { publicKey, privateKey } = crypto.generateKeyPairSync('ed25519');
fs.writeFileSync(
  path.join(dir, 'pub.pem'),
  publicKey.export({ type: 'spki', format: 'pem' }),
);

const sums = [
  `${'1'.repeat(64)}  canary-v3.55.1-darwin-arm64.tar.gz`,
  `${'2'.repeat(64)}  canary-v3.55.1-darwin-amd64.tar.gz`,
  `${'3'.repeat(64)}  canary-v3.55.1-linux-amd64.tar.gz`,
  `${'4'.repeat(64)}  canary-v3.55.1-linux-arm64.tar.gz`,
  `${'a'.repeat(64)}  canary-trading-v3.55.1-darwin-arm64.tar.gz`,
  '',
].join('\n');
const sumsBuf = Buffer.from(sums, 'utf8');
fs.writeFileSync(path.join(dir, 'SHA256SUMS'), sumsBuf);
const sig = `${crypto.sign(null, sumsBuf, privateKey).toString('base64').replace(/=+$/, '')}\n`;
fs.writeFileSync(path.join(dir, 'SHA256SUMS.ed25519'), sig);
NODE

# Start a local HTTP mock registry server: 404 initially, 200 after publish.
# The package document carries the dist-tags: absent (404) until latest_file
# names a version, or the HTTP status to fail with ("500").
port_file="$tmpdir/registry.port"
state_file="$tmpdir/registry.published"
latest_file="$tmpdir/registry.latest"
node - "$port_file" "$state_file" "$latest_file" <<'NODE' &
const fs = require('fs');
const http = require('http');

const [portFile, stateFile, latestFile] = process.argv.slice(2);
const server = http.createServer((req, res) => {
  if (req.url === '/@osauer%2Fcanary-mcp' && fs.existsSync(latestFile)) {
    const latest = fs.readFileSync(latestFile, 'utf8').trim();
    if (/^[0-9]{3}$/.test(latest)) {
      res.writeHead(Number(latest));
      res.end();
      return;
    }
    res.writeHead(200, { 'content-type': 'application/vnd.npm.install-v1+json' });
    res.end(JSON.stringify({ name: '@osauer/canary-mcp', 'dist-tags': { latest } }));
    return;
  }
  if (req.url === '/@osauer%2Fcanary-mcp/3.55.1' && fs.existsSync(stateFile)) {
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end('{"name":"@osauer/canary-mcp","version":"3.55.1"}');
    return;
  }
  res.writeHead(404);
  res.end();
});
server.listen(0, '127.0.0.1', () => {
  fs.writeFileSync(portFile, String(server.address().port));
});
// The EXIT trap stops this server. The timer is only a backstop for a test
// that was killed hard, so it must outlast the slowest run: at 15 s it ended
// the server mid-test on a loaded hosted runner (three red runs).
setTimeout(() => process.exit(0), 600000).unref();
NODE
server_pid=$!
trap 'kill "$server_pid" 2>/dev/null || true; rm -rf "$tmpdir"' EXIT HUP INT TERM

for _ in $(seq 1 50); do
  [ -s "$port_file" ] && break
  sleep 0.05
done
port=$(cat "$port_file")
registry="http://127.0.0.1:$port"

# 1. Dry-run succeeds against signed SHA256SUMS and rejects version mismatch.
"$script" --dry-run \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.1 >/dev/null

if "$script" --dry-run \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.2 >/dev/null 2>&1; then
  echo "FAIL: version mismatch was accepted" >&2
  exit 1
fi

# 2. Tampered SHA256SUMS fails closed.
sed 's/canary-v3.55.1-linux-arm64.tar.gz/canary-v3.55.1-linux-arm65.tar.gz/' "$tmpdir/SHA256SUMS" >"$tmpdir/SHA256SUMS.tampered"
if "$script" --dry-run \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS.tampered" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.1 >/dev/null 2>&1; then
  echo "FAIL: tampered SHA256SUMS was accepted" >&2
  exit 1
fi

# 3. Prerelease rejected by default, skipped cleanly with --skip-if-published.
if "$script" --dry-run --package-dir "$pkg_copy" v3.55.1-rc.1 >/dev/null 2>&1; then
  echo "FAIL: prerelease accepted without --skip-if-published" >&2
  exit 1
fi
"$script" --skip-if-published --package-dir "$pkg_copy" v3.55.1-rc.1 >/dev/null

# 4. Stub npm verifies publish invocation and idempotency when already published.
stub_bin="$tmpdir/bin"
mkdir -p "$stub_bin"
cat >"$stub_bin/npm" <<EOF
#!/bin/sh
set -eu
echo "\$*" >>"$tmpdir/npm.calls"
case "\${1:-}" in
  --version) echo "\${STUB_NPM_VERSION:-11.6.0}"; exit 0 ;;
  whoami) echo "testuser"; exit 0 ;;
  publish) : >"$state_file"; exit 0 ;;
  pack) exit 0 ;;
  *) exit 1 ;;
esac
EOF
chmod 0755 "$stub_bin/npm"

PATH="$stub_bin:$PATH" "$script" \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.1 >/dev/null

# A first publish (no package on the registry yet) takes latest.
grep -Fq 'publish --access public --tag latest --registry' "$tmpdir/npm.calls"

# Re-running after version exists on registry is idempotent (no second publish).
: >"$tmpdir/npm.calls"
PATH="$stub_bin:$PATH" "$script" \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.1 >/dev/null
[ ! -s "$tmpdir/npm.calls" ]

# 5. --oidc rejects npm < 11.5.1, skips whoami, and passes --provenance --access public.
rm -f "$state_file"
: >"$tmpdir/npm.calls"
if STUB_NPM_VERSION=10.9.0 PATH="$stub_bin:$PATH" "$script" --oidc \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.1 >/dev/null 2>&1; then
  echo "FAIL: --oidc accepted npm < 11.5.1" >&2
  exit 1
fi

: >"$tmpdir/npm.calls"
STUB_NPM_VERSION=11.5.1 PATH="$stub_bin:$PATH" "$script" --oidc \
  --package-dir "$pkg_copy" \
  --registry-url "$registry" \
  --sums-file "$tmpdir/SHA256SUMS" \
  --sig-file "$tmpdir/SHA256SUMS.ed25519" \
  --public-key "$tmpdir/pub.pem" \
  v3.55.1 >/dev/null
grep -Fq 'publish --provenance --access public --tag latest --registry' "$tmpdir/npm.calls"
if grep -Fq 'whoami' "$tmpdir/npm.calls"; then
  echo "FAIL: --oidc unexpectedly called npm whoami" >&2
  exit 1
fi

# 6. The dist-tag follows the registry's latest on both publish paths: a
# version below it publishes under latest-v<major> and leaves latest alone; a
# newer one takes latest; an unreadable registry publishes nothing.
publish_with() {
  rm -f "$state_file"
  : >"$tmpdir/npm.calls"
  PATH="$stub_bin:$PATH" "$script" "$@" \
    --package-dir "$pkg_copy" \
    --registry-url "$registry" \
    --sums-file "$tmpdir/SHA256SUMS" \
    --sig-file "$tmpdir/SHA256SUMS.ed25519" \
    --public-key "$tmpdir/pub.pem" \
    v3.55.1
}
expect_publish() {
  want=$1
  shift
  publish_with "$@" >/dev/null
  if ! grep -Fq -- "$want" "$tmpdir/npm.calls"; then
    echo "FAIL: expected '$want' for $* with registry latest $(cat "$latest_file"); npm saw: $(cat "$tmpdir/npm.calls")" >&2
    exit 1
  fi
}
expect_no_publish() {
  if publish_with "$@" >/dev/null 2>&1; then
    echo "FAIL: published $* with registry latest $(cat "$latest_file")" >&2
    exit 1
  fi
  if grep -Fq 'publish' "$tmpdir/npm.calls"; then
    echo "FAIL: npm publish ran with registry latest $(cat "$latest_file")" >&2
    exit 1
  fi
}

echo 4.0.0 >"$latest_file"
expect_publish 'publish --access public --tag latest-v3 --registry'
expect_publish 'publish --provenance --access public --tag latest-v3 --registry' --oidc
echo 3.55.0 >"$latest_file"
expect_publish 'publish --access public --tag latest --registry'
expect_publish 'publish --provenance --access public --tag latest --registry' --oidc
echo 3.9.9 >"$latest_file"
expect_publish 'publish --access public --tag latest --registry'
echo 3.55.2 >"$latest_file"
expect_publish 'publish --provenance --access public --tag latest-v3 --registry' --oidc
for unreadable in 500 401 not-a-version; do
  echo "$unreadable" >"$latest_file"
  expect_no_publish
  expect_no_publish --oidc
done

echo "publish-npm-mcp_test: OK"
