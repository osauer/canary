// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

import { releaseUrlsForVersion, resolvePlatformTarget } from './platform.js';
import { extractCanaryBinaryFromTarGz } from './tar.js';
import {
  RELEASE_SIGNING_PUBLIC_KEY_PEM,
  parseChecksumForAsset,
  sha256Hex,
  verifyBufferSha256,
  verifyEd25519Signature,
} from './verify.js';

const pkgJson = JSON.parse(fs.readFileSync(new URL('../package.json', import.meta.url), 'utf8'));
export const PACKAGE_VERSION = pkgJson.version;

const MANIFEST_FILENAME = 'manifest.json';
const METADATA_FETCH_TIMEOUT_MS = 30_000;
const TARBALL_FETCH_TIMEOUT_MS = 120_000;

export function resolveCacheRoot(env = process.env, homedir = os.homedir()) {
  const xdg = typeof env?.XDG_CACHE_HOME === 'string' ? env.XDG_CACHE_HOME.trim() : '';
  const base = xdg || path.join(homedir, '.cache');
  return path.join(base, 'canary-npm');
}

export function buildSpawnArgs(cliArgs = []) {
  if (!Array.isArray(cliArgs)) {
    throw new TypeError('cliArgs must be an array');
  }
  if (cliArgs.length === 0) {
    return ['mcp'];
  }
  // Always constrain the wrapper to `canary mcp` so no MCP host args can reach
  // unrelated subcommands.
  if (cliArgs[0] === 'mcp') {
    return [...cliArgs];
  }
  return ['mcp', ...cliArgs];
}

function readRegularFileNoFollow(filePath) {
  const stat = fs.lstatSync(filePath);
  if (stat.isSymbolicLink() || !stat.isFile()) {
    throw new Error(`Expected regular non-symlink file at ${filePath}`);
  }
  return { stat, bytes: fs.readFileSync(filePath) };
}

export function verifyCachedInstallation(
  targetDir,
  {
    version,
    target,
    assetName,
    publicKeyPem = RELEASE_SIGNING_PUBLIC_KEY_PEM,
  },
) {
  try {
    const dirStat = fs.lstatSync(targetDir);
    if (dirStat.isSymbolicLink() || !dirStat.isDirectory()) {
      return { valid: false, reason: 'cache target directory is missing or invalid' };
    }

    const binPath = path.join(targetDir, 'canary');
    const sumsPath = path.join(targetDir, 'SHA256SUMS');
    const sigPath = path.join(targetDir, 'SHA256SUMS.ed25519');
    const manifestPath = path.join(targetDir, MANIFEST_FILENAME);

    const { bytes: sumsBytes } = readRegularFileNoFollow(sumsPath);
    const { bytes: sigBytes } = readRegularFileNoFollow(sigPath);
    verifyEd25519Signature(sumsBytes, sigBytes, publicKeyPem);

    const expectedTarballSha256 = parseChecksumForAsset(sumsBytes, assetName);

    const { bytes: manifestBytes } = readRegularFileNoFollow(manifestPath);
    const manifest = JSON.parse(manifestBytes.toString('utf8'));
    if (
      !manifest ||
      manifest.version !== version ||
      manifest.target !== target ||
      manifest.assetName !== assetName ||
      manifest.tarballSha256 !== expectedTarballSha256
    ) {
      return { valid: false, reason: 'cached manifest metadata mismatch' };
    }

    const { stat: binStat, bytes: binBytes } = readRegularFileNoFollow(binPath);
    if ((binStat.mode & 0o111) === 0) {
      return { valid: false, reason: 'cached binary is not executable' };
    }
    verifyBufferSha256(binBytes, manifest.binarySha256, binPath);

    return {
      valid: true,
      binaryPath: binPath,
      binarySha256: manifest.binarySha256,
      tarballSha256: expectedTarballSha256,
    };
  } catch (err) {
    return { valid: false, reason: err instanceof Error ? err.message : String(err) };
  }
}

const MAX_METADATA_BYTES = 1024 * 1024;
const MAX_TARBALL_BYTES = 128 * 1024 * 1024;

async function fetchBytes(fetchImpl, url, timeoutMs, label, maxBytes = MAX_TARBALL_BYTES) {
  const signal = typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function'
    ? AbortSignal.timeout(timeoutMs)
    : undefined;
  const response = await fetchImpl(url, { redirect: 'follow', signal });
  if (!response || !response.ok) {
    const status = response ? `${response.status} ${response.statusText || ''}`.trim() : 'no response';
    throw new Error(`Failed to fetch ${label} (${url}): HTTP ${status}`);
  }
  const declaredLen = response.headers && typeof response.headers.get === 'function'
    ? Number(response.headers.get('content-length'))
    : NaN;
  if (Number.isFinite(declaredLen) && declaredLen > maxBytes) {
    throw new Error(`Fetched ${label} (${url}) exceeds ${maxBytes} bytes`);
  }
  let bytes;
  if (response.body && typeof response.body.getReader === 'function') {
    const reader = response.body.getReader();
    const chunks = [];
    let total = 0;
    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        total += value.byteLength;
        if (total > maxBytes) {
          throw new Error(`Fetched ${label} (${url}) exceeds ${maxBytes} bytes`);
        }
        chunks.push(Buffer.from(value));
      }
    } finally {
      reader.releaseLock();
    }
    bytes = Buffer.concat(chunks, total);
  } else {
    const arrayBuffer = await response.arrayBuffer();
    if (arrayBuffer.byteLength > maxBytes) {
      throw new Error(`Fetched ${label} (${url}) exceeds ${maxBytes} bytes`);
    }
    bytes = Buffer.from(arrayBuffer);
  }
  if (bytes.length === 0) {
    throw new Error(`Fetched ${label} (${url}) is empty`);
  }
  return bytes;
}

function writeFileRestrictive(filePath, content, mode) {
  fs.writeFileSync(filePath, content, { mode, flag: 'wx' });
}

export async function ensureBinary(options = {}) {
  const {
    platform = process.platform,
    arch = process.arch,
    version = PACKAGE_VERSION,
    env = process.env,
    homedir = os.homedir(),
    releaseBaseUrl,
    publicKeyPem = RELEASE_SIGNING_PUBLIC_KEY_PEM,
    fetchImpl = globalThis.fetch,
    stderr = process.stderr,
  } = options;

  if (typeof fetchImpl !== 'function') {
    throw new Error('Node.js 20+ global fetch is required');
  }

  const { target } = resolvePlatformTarget(platform, arch);
  const urls = releaseUrlsForVersion(version, target, releaseBaseUrl);
  const cacheRoot = resolveCacheRoot(env, homedir);
  const versionDir = path.join(cacheRoot, urls.tag);
  const targetDir = path.join(versionDir, target);

  const cached = verifyCachedInstallation(targetDir, {
    version,
    target,
    assetName: urls.assetName,
    publicKeyPem,
  });
  if (cached.valid) {
    return {
      binaryPath: cached.binaryPath,
      cacheHit: true,
      assetName: urls.assetName,
      version,
      target,
      binarySha256: cached.binarySha256,
    };
  }

  stderr.write(`canary-mcp: downloading and verifying ${urls.assetName}...\n`);

  const [sumsBytes, sigBytes] = await Promise.all([
    fetchBytes(fetchImpl, urls.sumsUrl, METADATA_FETCH_TIMEOUT_MS, 'SHA256SUMS', MAX_METADATA_BYTES),
    fetchBytes(fetchImpl, urls.sigUrl, METADATA_FETCH_TIMEOUT_MS, 'SHA256SUMS.ed25519', MAX_METADATA_BYTES),
  ]);

  // Verify the Ed25519 signature BEFORE trusting or parsing SHA256SUMS.
  verifyEd25519Signature(sumsBytes, sigBytes, publicKeyPem);

  const expectedTarballSha256 = parseChecksumForAsset(sumsBytes, urls.assetName);
  const tarballBytes = await fetchBytes(fetchImpl, urls.tarballUrl, TARBALL_FETCH_TIMEOUT_MS, urls.assetName, MAX_TARBALL_BYTES);

  // Verify the tarball SHA-256 BEFORE decompressing or extracting anything.
  verifyBufferSha256(tarballBytes, expectedTarballSha256, urls.assetName);

  const binaryBytes = extractCanaryBinaryFromTarGz(tarballBytes, urls.archivePrefix);
  const binarySha256 = sha256Hex(binaryBytes);

  fs.mkdirSync(versionDir, { recursive: true, mode: 0o755 });
  const stageDir = fs.mkdtempSync(path.join(versionDir, `.${target}-stage-`));
  let promoted = false;

  try {
    writeFileRestrictive(path.join(stageDir, 'canary'), binaryBytes, 0o755);
    writeFileRestrictive(path.join(stageDir, 'SHA256SUMS'), sumsBytes, 0o644);
    writeFileRestrictive(path.join(stageDir, 'SHA256SUMS.ed25519'), sigBytes, 0o644);
    const manifest = {
      version,
      target,
      assetName: urls.assetName,
      tarballSha256: expectedTarballSha256,
      binarySha256,
    };
    writeFileRestrictive(path.join(stageDir, MANIFEST_FILENAME), `${JSON.stringify(manifest, null, 2)}\n`, 0o644);

    // lstat, not existsSync: a dangling symlink at the target does not
    // "exist", yet a rename onto it fails, so it must be moved aside too.
    if (fs.lstatSync(targetDir, { throwIfNoEntry: false })) {
      // Either a concurrent process won the race or an invalid/corrupted cache existed.
      const raced = verifyCachedInstallation(targetDir, {
        version,
        target,
        assetName: urls.assetName,
        publicKeyPem,
      });
      if (raced.valid) {
        return {
          binaryPath: raced.binaryPath,
          cacheHit: false,
          assetName: urls.assetName,
          version,
          target,
          binarySha256: raced.binarySha256,
        };
      }
      const trashDir = path.join(versionDir, `.${target}-stale-${process.pid}-${Date.now()}`);
      fs.renameSync(targetDir, trashDir);
      try {
        fs.renameSync(stageDir, targetDir);
        promoted = true;
      } finally {
        fs.rmSync(trashDir, { recursive: true, force: true });
      }
    } else {
      try {
        fs.renameSync(stageDir, targetDir);
        promoted = true;
      } catch (err) {
        const raced = verifyCachedInstallation(targetDir, {
          version,
          target,
          assetName: urls.assetName,
          publicKeyPem,
        });
        if (raced.valid) {
          return {
            binaryPath: raced.binaryPath,
            cacheHit: false,
            assetName: urls.assetName,
            version,
            target,
            binarySha256: raced.binarySha256,
          };
        }
        throw err;
      }
    }
  } finally {
    if (!promoted) {
      fs.rmSync(stageDir, { recursive: true, force: true });
    }
  }

  return {
    binaryPath: path.join(targetDir, 'canary'),
    cacheHit: false,
    assetName: urls.assetName,
    version,
    target,
    binarySha256,
  };
}

export async function runLauncher(options = {}) {
  const {
    args = process.argv.slice(2),
    env = process.env,
    spawnImpl = spawn,
    processObj = process,
    ...ensureOptions
  } = options;

  const { binaryPath } = await ensureBinary({ env, ...ensureOptions });
  const spawnArgs = buildSpawnArgs(args);

  return await new Promise((resolve, reject) => {
    const child = spawnImpl(binaryPath, spawnArgs, {
      stdio: 'inherit',
      env,
    });

    const forwardedSignals = ['SIGINT', 'SIGTERM', 'SIGHUP'];
    const handlers = new Map();
    const cleanupSignals = () => {
      for (const [sig, handler] of handlers) {
        processObj.removeListener(sig, handler);
      }
      handlers.clear();
    };

    for (const sig of forwardedSignals) {
      const handler = () => {
        if (!child.killed) {
          try {
            child.kill(sig);
          } catch {
            // Child already exited.
          }
        }
      };
      handlers.set(sig, handler);
      processObj.on(sig, handler);
    }

    child.once('error', (err) => {
      cleanupSignals();
      reject(err);
    });

    child.once('exit', (code, signal) => {
      cleanupSignals();
      if (code !== null && code !== undefined) {
        resolve(code);
        return;
      }
      const sigNum = signal && os.constants?.signals?.[signal] ? os.constants.signals[signal] : 1;
      resolve(128 + sigNum);
    });
  });
}
