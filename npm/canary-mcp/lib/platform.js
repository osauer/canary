// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

export const SUPPORTED_TARGETS = Object.freeze([
  'darwin-arm64',
  'darwin-amd64',
  'linux-arm64',
  'linux-amd64',
]);

const VERSION_PATTERN = /^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$/;
const DEFAULT_RELEASE_DOWNLOAD_BASE = 'https://github.com/osauer/canary/releases/download';

export function resolvePlatformTarget(platform = process.platform, arch = process.arch) {
  if (platform === 'win32') {
    throw new Error(
      'Canary is not supported natively on Windows because its daemon uses Unix-only primitives (AF_UNIX sockets, Setsid, flock). Run inside WSL2 (Linux) instead.',
    );
  }

  let mappedOs;
  switch (platform) {
    case 'darwin':
      mappedOs = 'darwin';
      break;
    case 'linux':
      mappedOs = 'linux';
      break;
    default:
      throw new Error(
        `Unsupported OS "${platform}": Canary supports darwin and linux (use WSL2 on Windows).`,
      );
  }

  let mappedArch;
  switch (arch) {
    case 'arm64':
      mappedArch = 'arm64';
      break;
    case 'x64':
      mappedArch = 'amd64';
      break;
    default:
      throw new Error(
        `Unsupported architecture "${arch}": Canary supports arm64 and amd64 (x64).`,
      );
  }

  const target = `${mappedOs}-${mappedArch}`;
  if (!SUPPORTED_TARGETS.includes(target)) {
    throw new Error(`Unsupported target "${target}".`);
  }

  return { os: mappedOs, arch: mappedArch, target };
}

export function normalizeReleaseVersion(version) {
  if (typeof version !== 'string' || !VERSION_PATTERN.test(version)) {
    throw new Error(`Invalid Canary release version: "${String(version)}"`);
  }
  return version;
}

export function archivePrefixForVersion(version, target) {
  const cleanVersion = normalizeReleaseVersion(version);
  if (!SUPPORTED_TARGETS.includes(target)) {
    throw new Error(`Unsupported release target: "${String(target)}"`);
  }
  return `canary-v${cleanVersion}-${target}`;
}

export function assetNameForVersion(version, target) {
  // Always select the canonical standard binary, never canary-trading.
  return `${archivePrefixForVersion(version, target)}.tar.gz`;
}

export function releaseUrlsForVersion(version, target, baseUrlOverride) {
  const cleanVersion = normalizeReleaseVersion(version);
  const tag = `v${cleanVersion}`;
  const assetName = assetNameForVersion(cleanVersion, target);
  const baseUrl = (baseUrlOverride || `${DEFAULT_RELEASE_DOWNLOAD_BASE}/${tag}`).replace(/\/+$/, '');

  return {
    tag,
    assetName,
    archivePrefix: archivePrefixForVersion(cleanVersion, target),
    baseUrl,
    tarballUrl: `${baseUrl}/${assetName}`,
    sumsUrl: `${baseUrl}/SHA256SUMS`,
    sigUrl: `${baseUrl}/SHA256SUMS.ed25519`,
  };
}
