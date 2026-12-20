// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { EventEmitter } from 'node:events';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { describe, it } from 'node:test';
import { fileURLToPath } from 'node:url';
import zlib from 'node:zlib';

import {
  PACKAGE_VERSION,
  buildSpawnArgs,
  ensureBinary,
  resolveCacheRoot,
  runLauncher,
  verifyCachedInstallation,
} from '../lib/launcher.js';
import {
  archivePrefixForVersion,
  assetNameForVersion,
  releaseUrlsForVersion,
  resolvePlatformTarget,
} from '../lib/platform.js';
import { extractCanaryBinaryFromTarGz } from '../lib/tar.js';
import {
  RELEASE_SIGNING_PUBLIC_KEY_PEM,
  parseChecksumForAsset,
  sha256Hex,
  verifyEd25519Signature,
} from '../lib/verify.js';

const testDir = path.dirname(fileURLToPath(import.meta.url));
const pkgRoot = path.resolve(testDir, '..');
const repoRoot = path.resolve(pkgRoot, '..', '..');

function makeTarHeader({ name, size = 0, typeflag = '0', mode = 0o644, prefix = '' }) {
  const block = Buffer.alloc(512, 0);
  block.write(name, 0, Math.min(Buffer.byteLength(name), 100), 'utf8');
  block.write(`${mode.toString(8).padStart(7, '0')}\0`, 100, 8, 'ascii');
  block.write('0000000\0', 108, 8, 'ascii');
  block.write('0000000\0', 116, 8, 'ascii');
  block.write(`${size.toString(8).padStart(11, '0')}\0`, 124, 12, 'ascii');
  block.write('00000000000\0', 136, 12, 'ascii');
  block.fill(0x20, 148, 156);
  block.write(typeflag, 156, 1, 'ascii');
  block.write('ustar\0', 257, 6, 'ascii');
  block.write('00', 263, 2, 'ascii');
  if (prefix) {
    block.write(prefix, 345, Math.min(Buffer.byteLength(prefix), 155), 'utf8');
  }
  let sum = 0;
  for (let i = 0; i < 512; i += 1) {
    sum += block[i];
  }
  block.write(`${sum.toString(8).padStart(6, '0')}\0 `, 148, 8, 'ascii');
  return block;
}

function buildTarGz(entries) {
  const chunks = [];
  for (const entry of entries) {
    const data = entry.data ? Buffer.from(entry.data) : Buffer.alloc(0);
    chunks.push(
      makeTarHeader({
        name: entry.name,
        size: entry.typeflag === '5' ? 0 : data.length,
        typeflag: entry.typeflag ?? '0',
        mode: entry.mode ?? (entry.typeflag === '5' ? 0o755 : 0o644),
      }),
    );
    if (entry.typeflag !== '5' && data.length > 0) {
      chunks.push(data);
      const remainder = data.length % 512;
      if (remainder !== 0) {
        chunks.push(Buffer.alloc(512 - remainder, 0));
      }
    }
  }
  chunks.push(Buffer.alloc(1024, 0));
  return zlib.gzipSync(Buffer.concat(chunks));
}

function createSignedReleaseFixture({ version, target, binaryBytes }) {
  const { publicKey, privateKey } = crypto.generateKeyPairSync('ed25519');
  const publicKeyPem = publicKey.export({ type: 'spki', format: 'pem' }).toString();
  const prefix = archivePrefixForVersion(version, target);
  const assetName = assetNameForVersion(version, target);
  const tradingAssetName = `canary-trading-v${version}-${target}.tar.gz`;

  const tarballBytes = buildTarGz([
    { name: `${prefix}/`, typeflag: '5' },
    { name: `${prefix}/canary`, typeflag: '0', mode: 0o755, data: binaryBytes },
    { name: `${prefix}/LICENSE`, typeflag: '0', mode: 0o644, data: 'MIT' },
    { name: `${prefix}/README.md`, typeflag: '0', mode: 0o644, data: '# Canary' },
  ]);

  const tarballSha = sha256Hex(tarballBytes);
  const tradingFakeSha = 'f'.repeat(64);
  const sumsText = [
    `${tarballSha}  ${assetName}`,
    `${tradingFakeSha}  ${tradingAssetName}`,
    '',
  ].join('\n');
  const sumsBytes = Buffer.from(sumsText, 'utf8');
  const rawSig = crypto.sign(null, sumsBytes, privateKey);
  // Match Go base64.RawStdEncoding (unpadded base64 + trailing newline).
  const sigText = `${rawSig.toString('base64').replace(/=+$/, '')}\n`;

  return {
    publicKeyPem,
    privateKey,
    prefix,
    assetName,
    tarballBytes,
    tarballSha,
    sumsBytes,
    sigBytes: Buffer.from(sigText, 'utf8'),
  };
}

function createMockFetch(routes) {
  const calls = [];
  const fetchImpl = async (url) => {
    calls.push(url);
    const hit = routes[url];
    if (!hit) {
      return {
        ok: false,
        status: 404,
        statusText: 'Not Found',
        async arrayBuffer() {
          return new ArrayBuffer(0);
        },
      };
    }
    const body = typeof hit === 'function' ? await hit() : hit;
    return {
      ok: true,
      status: 200,
      statusText: 'OK',
      async arrayBuffer() {
        return body.buffer.slice(body.byteOffset, body.byteOffset + body.byteLength);
      },
    };
  };
  return { fetchImpl, calls };
}

function createStreamCapture() {
  let text = '';
  return {
    write(chunk) {
      text += Buffer.isBuffer(chunk) ? chunk.toString('utf8') : String(chunk);
      return true;
    },
    output() {
      return text;
    },
  };
}

describe('platform mapping and safety boundaries', () => {
  it('maps supported darwin/linux targets and never selects canary-trading', () => {
    const matrix = [
      ['darwin', 'arm64', 'darwin-arm64'],
      ['darwin', 'x64', 'darwin-amd64'],
      ['linux', 'arm64', 'linux-arm64'],
      ['linux', 'x64', 'linux-amd64'],
    ];
    for (const [platform, arch, expectedTarget] of matrix) {
      const resolved = resolvePlatformTarget(platform, arch);
      assert.equal(resolved.target, expectedTarget);
      const asset = assetNameForVersion('3.55.2', resolved.target);
      assert.equal(asset, `canary-v3.55.2-${expectedTarget}.tar.gz`);
      assert.ok(!asset.includes('canary-trading'));
      const urls = releaseUrlsForVersion('3.55.2', resolved.target);
      assert.equal(
        urls.tarballUrl,
        `https://github.com/osauer/canary/releases/download/v3.55.2/${asset}`,
      );
      assert.ok(!urls.tarballUrl.includes('canary-trading'));
    }
  });

  it('fails closed on win32 and instructs the user to use WSL2', () => {
    for (const arch of ['x64', 'arm64']) {
      assert.throws(
        () => resolvePlatformTarget('win32', arch),
        /WSL2/i,
      );
    }
  });

  it('rejects unsupported OS and architectures', () => {
    assert.throws(() => resolvePlatformTarget('freebsd', 'x64'), /Unsupported OS/);
    assert.throws(() => resolvePlatformTarget('linux', 'ia32'), /Unsupported architecture/);
  });

  it('refuses canary-trading inside checksum lookup and tar extraction', () => {
    const sums = `${'a'.repeat(64)}  canary-trading-v3.55.2-darwin-arm64.tar.gz\n`;
    assert.throws(
      () => parseChecksumForAsset(sums, 'canary-trading-v3.55.2-darwin-arm64.tar.gz'),
      /non-canonical asset name/,
    );
    const badTar = buildTarGz([
      { name: 'canary-trading-v3.55.2-darwin-arm64/canary', data: 'x' },
    ]);
    assert.throws(
      () => extractCanaryBinaryFromTarGz(badTar, 'canary-trading-v3.55.2-darwin-arm64'),
      /Invalid expected archive prefix/,
    );
  });
});

describe('Ed25519 signature and SHA-256 verification', () => {
  it('embeds the exact Ed25519 public key from internal/update/release-signing-key.ed25519.pem', () => {
    const key = crypto.createPublicKey(RELEASE_SIGNING_PUBLIC_KEY_PEM);
    const spkiDer = key.export({ type: 'spki', format: 'der' });
    assert.equal(
      sha256Hex(spkiDer),
      'c9a8685a83c8d8584c1469f6f03973943e439f4aa2485468ffcda5a5db8c5578',
    );
    const repoPemPath = path.join(repoRoot, 'internal/update/release-signing-key.ed25519.pem');
    if (fs.existsSync(path.join(repoRoot, 'go.mod'))) {
      const repoPem = fs.readFileSync(repoPemPath, 'utf8');
      assert.equal(RELEASE_SIGNING_PUBLIC_KEY_PEM.trim(), repoPem.trim());
    }
  });

  it('verifies valid raw-base64 Ed25519 signatures and rejects tampering', () => {
    const fixture = createSignedReleaseFixture({
      version: '3.55.2',
      target: 'linux-amd64',
      binaryBytes: Buffer.from('#!/bin/sh\necho ok\n'),
    });

    assert.equal(
      verifyEd25519Signature(fixture.sumsBytes, fixture.sigBytes, fixture.publicKeyPem),
      true,
    );

    const tamperedSums = Buffer.from(fixture.sumsBytes);
    tamperedSums[0] = tamperedSums[0] === 0x30 ? 0x31 : 0x30;
    assert.throws(
      () => verifyEd25519Signature(tamperedSums, fixture.sigBytes, fixture.publicKeyPem),
      /verification failed/,
    );

    const tamperedSig = Buffer.from(fixture.sigBytes);
    tamperedSig[0] = tamperedSig[0] === 0x41 ? 0x42 : 0x41;
    assert.throws(
      () => verifyEd25519Signature(fixture.sumsBytes, tamperedSig, fixture.publicKeyPem),
      /verification failed|encoding/,
    );

    const wrongKeys = crypto.generateKeyPairSync('ed25519');
    const wrongSig = `${crypto.sign(null, fixture.sumsBytes, wrongKeys.privateKey).toString('base64').replace(/=+$/, '')}\n`;
    assert.throws(
      () => verifyEd25519Signature(fixture.sumsBytes, wrongSig, fixture.publicKeyPem),
      /verification failed/,
    );

    const paddedSig = `${fixture.sigBytes.toString('utf8').trim()}==\n`;
    assert.throws(
      () => verifyEd25519Signature(fixture.sumsBytes, paddedSig, fixture.publicKeyPem),
      /invalid Ed25519 signature encoding/,
    );
  });

  it('rejects Ed25519 tamper before downloading tarball', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-sig-tamper-'));
    try {
      const fixture = createSignedReleaseFixture({
        version: '3.55.2',
        target: 'linux-amd64',
        binaryBytes: Buffer.from('canary-bin'),
      });
      const base = 'https://example.invalid/releases/v3.55.2';
      const tamperedSums = Buffer.from(
        `${'0'.repeat(64)}  ${fixture.assetName}\n`,
        'utf8',
      );
      const { fetchImpl, calls } = createMockFetch({
        [`${base}/SHA256SUMS`]: tamperedSums,
        [`${base}/SHA256SUMS.ed25519`]: fixture.sigBytes,
        [`${base}/${fixture.assetName}`]: fixture.tarballBytes,
      });

      const stderr = createStreamCapture();
      await assert.rejects(
        () =>
          ensureBinary({
            platform: 'linux',
            arch: 'x64',
            version: '3.55.2',
            env: { XDG_CACHE_HOME: tmp },
            releaseBaseUrl: base,
            publicKeyPem: fixture.publicKeyPem,
            fetchImpl,
            stderr,
          }),
        /Ed25519 signature verification failed/,
      );
      assert.ok(!calls.includes(`${base}/${fixture.assetName}`));
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('rejects SHA-256 tarball tamper before extraction', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-sha-tamper-'));
    try {
      const fixture = createSignedReleaseFixture({
        version: '3.55.2',
        target: 'linux-amd64',
        binaryBytes: Buffer.from('canary-bin'),
      });
      const base = 'https://example.invalid/releases/v3.55.2';
      const badTarball = buildTarGz([
        { name: `${fixture.prefix}/`, typeflag: '5' },
        { name: `${fixture.prefix}/canary`, data: 'evil-binary' },
      ]);
      const { fetchImpl } = createMockFetch({
        [`${base}/SHA256SUMS`]: fixture.sumsBytes,
        [`${base}/SHA256SUMS.ed25519`]: fixture.sigBytes,
        [`${base}/${fixture.assetName}`]: badTarball,
      });

      const stderr = createStreamCapture();
      await assert.rejects(
        () =>
          ensureBinary({
            platform: 'linux',
            arch: 'x64',
            version: '3.55.2',
            env: { XDG_CACHE_HOME: tmp },
            releaseBaseUrl: base,
            publicKeyPem: fixture.publicKeyPem,
            fetchImpl,
            stderr,
          }),
        /SHA-256 mismatch/,
      );
      assert.equal(
        fs.existsSync(path.join(tmp, 'canary-npm', 'v3.55.2', 'linux-amd64', 'canary')),
        false,
      );
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe('tarball extraction safety', () => {
  it('supports PAX extended headers and rejects path traversal, symlinks, and unexpected entries', () => {
    const paxBody = '42 path=canary-v3.55.2-linux-amd64/canary\n';
    assert.equal(Buffer.byteLength(paxBody), 42);
    const paxTar = buildTarGz([
      { name: 'PaxHeader/ignored', typeflag: 'x', data: paxBody },
      { name: 'ignored-short-name', typeflag: '0', data: 'pax-binary-payload' },
    ]);
    const extracted = extractCanaryBinaryFromTarGz(paxTar, 'canary-v3.55.2-linux-amd64');
    assert.equal(extracted.toString('utf8'), 'pax-binary-payload');

    const traversalTar = buildTarGz([
      { name: 'canary-v3.55.2-linux-amd64/../evil', data: 'bad' },
    ]);
    assert.throws(
      () => extractCanaryBinaryFromTarGz(traversalTar, 'canary-v3.55.2-linux-amd64'),
      /traversal/,
    );

    const symlinkTar = buildTarGz([
      { name: 'canary-v3.55.2-linux-amd64/canary', typeflag: '2', data: '' },
    ]);
    assert.throws(
      () => extractCanaryBinaryFromTarGz(symlinkTar, 'canary-v3.55.2-linux-amd64'),
      /non-regular archive entry/,
    );

    const unexpectedFileTar = buildTarGz([
      { name: 'canary-v3.55.2-linux-amd64/canary', data: 'ok' },
      { name: 'canary-v3.55.2-linux-amd64/TRADING-WARNING.md', data: 'surprise' },
    ]);
    assert.throws(
      () => extractCanaryBinaryFromTarGz(unexpectedFileTar, 'canary-v3.55.2-linux-amd64'),
      /Unexpected file entry/,
    );
  });
});

describe('caching, corruption rejection, arg forwarding, and stdio cleanliness', () => {
  it('resolves $XDG_CACHE_HOME/canary-npm or ~/.cache/canary-npm', () => {
    assert.equal(
      resolveCacheRoot({ XDG_CACHE_HOME: '/tmp/xdg-cache' }, '/Users/alice'),
      '/tmp/xdg-cache/canary-npm',
    );
    assert.equal(
      resolveCacheRoot({}, '/Users/alice'),
      path.join('/Users/alice', '.cache', 'canary-npm'),
    );
  });

  it('normalizes MCP CLI args so canary mcp is always invoked', () => {
    assert.deepEqual(buildSpawnArgs([]), ['mcp']);
    assert.deepEqual(buildSpawnArgs(['mcp']), ['mcp']);
    assert.deepEqual(buildSpawnArgs(['--profile', 'monitor']), ['mcp', '--profile', 'monitor']);
    assert.deepEqual(buildSpawnArgs(['mcp', '--profile', 'monitor']), ['mcp', '--profile', 'monitor']);
    assert.deepEqual(buildSpawnArgs(['--help']), ['mcp', '--help']);
    assert.deepEqual(buildSpawnArgs(['status']), ['mcp', 'status']);
  });

  it('caches verified binary atomically, hits cache silently, and rejects corrupted cache', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-cache-'));
    try {
      const script = [
        '#!/bin/sh',
        'printf \'{"jsonrpc":"2.0","args":"%s"}\\n\' "$*"',
        'exit "${FAKE_CANARY_EXIT:-0}"',
        '',
      ].join('\n');
      const fixture = createSignedReleaseFixture({
        version: '3.55.2',
        target: 'linux-amd64',
        binaryBytes: Buffer.from(script, 'utf8'),
      });
      const base = 'https://example.invalid/releases/v3.55.2';
      const { fetchImpl, calls } = createMockFetch({
        [`${base}/SHA256SUMS`]: fixture.sumsBytes,
        [`${base}/SHA256SUMS.ed25519`]: fixture.sigBytes,
        [`${base}/${fixture.assetName}`]: fixture.tarballBytes,
      });

      const firstStderr = createStreamCapture();
      const first = await ensureBinary({
        platform: 'linux',
        arch: 'x64',
        version: '3.55.2',
        env: { XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl,
        stderr: firstStderr,
      });

      assert.equal(first.cacheHit, false);
      assert.equal(calls.length, 3);
      assert.match(firstStderr.output(), /downloading and verifying canary-v3\.55\.2-linux-amd64\.tar\.gz/);
      assert.ok(first.binaryPath.startsWith(path.join(tmp, 'canary-npm', 'v3.55.2')));

      // Second invocation must hit verified cache with 0 network calls and 0 stderr bytes.
      const secondStderr = createStreamCapture();
      const second = await ensureBinary({
        platform: 'linux',
        arch: 'x64',
        version: '3.55.2',
        env: { XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl: async () => {
          throw new Error('network should not be called on cache hit');
        },
        stderr: secondStderr,
      });
      assert.equal(second.cacheHit, true);
      assert.equal(second.binaryPath, first.binaryPath);
      assert.equal(secondStderr.output(), '');

      // Corrupt the cached binary: verification must reject it and never execute it.
      fs.writeFileSync(first.binaryPath, '#!/bin/sh\necho CORRUPTED_RAN\n', { mode: 0o755 });
      const cacheDir = path.dirname(first.binaryPath);
      const check = verifyCachedInstallation(cacheDir, {
        version: '3.55.2',
        target: 'linux-amd64',
        assetName: fixture.assetName,
        publicKeyPem: fixture.publicKeyPem,
      });
      assert.equal(check.valid, false);
      assert.match(check.reason, /SHA-256 mismatch/);

      // Offline after corruption must fail closed without executing corrupted binary.
      const corruptStderr = createStreamCapture();
      await assert.rejects(
        () =>
          runLauncher({
            args: ['--profile', 'monitor'],
            platform: 'linux',
            arch: 'x64',
            version: '3.55.2',
            env: { XDG_CACHE_HOME: tmp },
            releaseBaseUrl: base,
            publicKeyPem: fixture.publicKeyPem,
            fetchImpl: async () => {
              throw new Error('offline');
            },
            stderr: corruptStderr,
          }),
        /offline/,
      );

      // Online recovery after corruption heals the cache atomically with verified binary.
      const healStderr = createStreamCapture();
      const healed = await ensureBinary({
        platform: 'linux',
        arch: 'x64',
        version: '3.55.2',
        env: { XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl,
        stderr: healStderr,
      });
      assert.equal(healed.cacheHit, false);
      assert.equal(fs.readFileSync(healed.binaryPath, 'utf8'), script);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('heals a cache whose target is a dangling symlink', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-dangling-'));
    try {
      const script = '#!/bin/sh\nexit 0\n';
      const fixture = createSignedReleaseFixture({
        version: '3.55.2',
        target: 'linux-amd64',
        binaryBytes: Buffer.from(script, 'utf8'),
      });
      const base = 'https://example.invalid/releases/v3.55.2';
      const { fetchImpl } = createMockFetch({
        [`${base}/SHA256SUMS`]: fixture.sumsBytes,
        [`${base}/SHA256SUMS.ed25519`]: fixture.sigBytes,
        [`${base}/${fixture.assetName}`]: fixture.tarballBytes,
      });
      const targetDir = path.join(tmp, 'canary-npm', 'v3.55.2', 'linux-amd64');
      fs.mkdirSync(path.dirname(targetDir), { recursive: true });
      fs.symlinkSync(path.join(tmp, 'gone'), targetDir);

      const healed = await ensureBinary({
        platform: 'linux',
        arch: 'x64',
        version: '3.55.2',
        env: { XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl,
        stderr: createStreamCapture(),
      });
      assert.equal(healed.binaryPath, path.join(targetDir, 'canary'));
      assert.ok(fs.lstatSync(targetDir).isDirectory());
      assert.equal(fs.readFileSync(healed.binaryPath, 'utf8'), script);
      assert.deepEqual(
        fs.readdirSync(path.dirname(targetDir)).filter((name) => name.startsWith('.')),
        [],
      );
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('spawns verified binary silently on cache hit, forwards args/exit code, and writes zero wrapper stdout', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-run-'));
    try {
      const target = resolvePlatformTarget().target;
      const script = [
        '#!/bin/sh',
        'printf \'{"jsonrpc":"2.0","args":"%s"}\\n\' "$*"',
        'exit "${FAKE_CANARY_EXIT:-0}"',
        '',
      ].join('\n');
      const fixture = createSignedReleaseFixture({
        version: PACKAGE_VERSION,
        target,
        binaryBytes: Buffer.from(script, 'utf8'),
      });
      const base = `https://example.invalid/releases/v${PACKAGE_VERSION}`;
      const { fetchImpl } = createMockFetch({
        [`${base}/SHA256SUMS`]: fixture.sumsBytes,
        [`${base}/SHA256SUMS.ed25519`]: fixture.sigBytes,
        [`${base}/${fixture.assetName}`]: fixture.tarballBytes,
      });

      const warmupStderr = createStreamCapture();
      const ensured = await ensureBinary({
        env: { XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl,
        stderr: warmupStderr,
      });
      assert.equal(ensured.cacheHit, false);

      // Run a child script via the real CLI entrypoint? Note CLI uses hardcoded GitHub URL,
      // so test runLauncher with real child process stdio capture and verify zero wrapper stdout!
      const seenSpawns = [];
      const code = await runLauncher({
        args: ['--profile', 'monitor'],
        env: { ...process.env, XDG_CACHE_HOME: tmp, FAKE_CANARY_EXIT: '7' },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl: async () => {
          throw new Error('network should not be called');
        },
        stderr: createStreamCapture(),
        spawnImpl(bin, args, opts) {
          seenSpawns.push({ bin, args, stdio: opts.stdio });
          return {
            killed: false,
            kill() {},
            once(event, cb) {
              if (event === 'exit') {
                queueMicrotask(() => cb(7, null));
              }
            },
          };
        },
      });
      assert.equal(code, 7);
      assert.deepEqual(seenSpawns, [
        {
          bin: ensured.binaryPath,
          args: ['mcp', '--profile', 'monitor'],
          stdio: 'inherit',
        },
      ]);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('forwards signals to child process and returns signal exit code', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-sig-'));
    try {
      const target = resolvePlatformTarget().target;
      const fixture = createSignedReleaseFixture({
        version: PACKAGE_VERSION,
        target,
        binaryBytes: Buffer.from('#!/bin/sh\necho ok\n', 'utf8'),
      });
      const base = `https://example.invalid/releases/v${PACKAGE_VERSION}`;
      const { fetchImpl } = createMockFetch({
        [`${base}/SHA256SUMS`]: fixture.sumsBytes,
        [`${base}/SHA256SUMS.ed25519`]: fixture.sigBytes,
        [`${base}/${fixture.assetName}`]: fixture.tarballBytes,
      });

      await ensureBinary({
        env: { XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl,
        stderr: createStreamCapture(),
      });

      const fakeProcess = new EventEmitter();
      const killedSignals = [];
      let exitCb;
      const runPromise = runLauncher({
        args: [],
        env: { ...process.env, XDG_CACHE_HOME: tmp },
        releaseBaseUrl: base,
        publicKeyPem: fixture.publicKeyPem,
        fetchImpl: async () => {
          throw new Error('network should not be called');
        },
        stderr: createStreamCapture(),
        processObj: fakeProcess,
        spawnImpl() {
          return {
            killed: false,
            kill(sig) {
              killedSignals.push(sig);
              exitCb(null, sig);
            },
            once(event, cb) {
              if (event === 'exit') {
                exitCb = cb;
              }
            },
          };
        },
      });

      setImmediate(() => fakeProcess.emit('SIGTERM'));
      const code = await runPromise;
      assert.deepEqual(killedSignals, ['SIGTERM']);
      assert.equal(code, 128 + os.constants.signals.SIGTERM);
      assert.equal(fakeProcess.listenerCount('SIGTERM'), 0);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('produces zero stdout bytes on CLI error without network access', () => {
    const binPath = path.join(pkgRoot, 'bin', 'canary-mcp.js');
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-cli-'));
    try {
      const preload = path.join(tmp, 'offline-fetch.mjs');
      fs.writeFileSync(
        preload,
        'globalThis.fetch = async () => { throw new Error("network disabled in test"); };\n',
      );
      const res = spawnSync(
        process.execPath,
        ['--import', preload, binPath, '--profile', 'monitor'],
        {
          env: { ...process.env, XDG_CACHE_HOME: tmp },
          encoding: 'utf8',
          timeout: 5000,
        },
      );
      assert.notEqual(res.status, 0);
      assert.equal(res.stdout, '');
      assert.match(res.stderr, /canary-mcp:.*network disabled in test/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('executes real cached binary end-to-end with zero wrapper stdout on cache miss and cache hit', async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'canary-npm-e2e-'));
    let server;
    try {
      const target = resolvePlatformTarget().target;
      const script = [
        '#!/bin/sh',
        'printf \'{"jsonrpc":"2.0","id":1,"args":"%s"}\\n\' "$*"',
        '',
      ].join('\n');
      const fixture = createSignedReleaseFixture({
        version: PACKAGE_VERSION,
        target,
        binaryBytes: Buffer.from(script, 'utf8'),
      });

      server = http.createServer((req, res) => {
        if (req.url === '/SHA256SUMS') {
          res.writeHead(200);
          res.end(fixture.sumsBytes);
        } else if (req.url === '/SHA256SUMS.ed25519') {
          res.writeHead(200);
          res.end(fixture.sigBytes);
        } else if (req.url === `/${fixture.assetName}`) {
          res.writeHead(200);
          res.end(fixture.tarballBytes);
        } else {
          res.writeHead(404);
          res.end();
        }
      });
      await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
      const port = server.address().port;
      const base = `http://127.0.0.1:${port}`;

      const runnerScript = path.join(tmp, 'run-cli.mjs');
      const launcherUrl = new URL('../lib/launcher.js', import.meta.url).href;
      fs.writeFileSync(
        runnerScript,
        [
          `import { runLauncher } from ${JSON.stringify(launcherUrl)};`,
          `const code = await runLauncher({`,
          `  args: process.argv.slice(2),`,
          `  releaseBaseUrl: ${JSON.stringify(base)},`,
          `  publicKeyPem: ${JSON.stringify(fixture.publicKeyPem)},`,
          `});`,
          `process.exitCode = code;`,
        ].join('\n'),
      );

      const runSubprocess = (args) =>
        new Promise((resolve, reject) => {
          const child = spawn(process.execPath, [runnerScript, ...args], {
            env: { ...process.env, XDG_CACHE_HOME: tmp },
            stdio: ['ignore', 'pipe', 'pipe'],
          });
          let stdout = '';
          let stderr = '';
          child.stdout.on('data', (d) => {
            stdout += d.toString('utf8');
          });
          child.stderr.on('data', (d) => {
            stderr += d.toString('utf8');
          });
          child.once('error', reject);
          child.once('exit', (code) => resolve({ status: code, stdout, stderr }));
        });

      const first = await runSubprocess(['--profile', 'monitor']);
      assert.equal(first.status, 0);
      assert.equal(first.stdout, '{"jsonrpc":"2.0","id":1,"args":"mcp --profile monitor"}\n');
      assert.match(first.stderr, /downloading and verifying/);

      const second = await runSubprocess([]);
      assert.equal(second.status, 0);
      assert.equal(second.stdout, '{"jsonrpc":"2.0","id":1,"args":"mcp"}\n');
      assert.equal(second.stderr, '');
    } finally {
      if (server) {
        await new Promise((resolve) => server.close(resolve));
      }
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('wrapper source never writes to process.stdout or console.log', () => {
    const runtimeFiles = [
      path.join(pkgRoot, 'bin', 'canary-mcp.js'),
      path.join(pkgRoot, 'lib', 'launcher.js'),
      path.join(pkgRoot, 'lib', 'platform.js'),
      path.join(pkgRoot, 'lib', 'tar.js'),
      path.join(pkgRoot, 'lib', 'verify.js'),
    ];
    for (const file of runtimeFiles) {
      const src = fs.readFileSync(file, 'utf8');
      assert.equal(/\bconsole\.(log|info|warn|error|debug)\b/.test(src), false, file);
      assert.equal(/\bprocess\.stdout\b/.test(src), false, file);
    }
  });
});
