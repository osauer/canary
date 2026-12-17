// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import zlib from 'node:zlib';

const TAR_BLOCK_SIZE = 512;
const MAX_UNCOMPRESSED_TAR_BYTES = 128 * 1024 * 1024;

function isZeroBlock(block) {
  for (let i = 0; i < block.length; i += 1) {
    if (block[i] !== 0) {
      return false;
    }
  }
  return true;
}

function readCString(buf) {
  const nul = buf.indexOf(0);
  const slice = nul === -1 ? buf : buf.subarray(0, nul);
  return slice.toString('utf8');
}

function parseOctal(buf) {
  const str = readCString(buf).trim();
  if (!str) {
    return 0;
  }
  if (!/^[0-7]+$/.test(str)) {
    throw new Error(`Invalid octal field in tar header: "${str}"`);
  }
  return Number.parseInt(str, 8);
}

function parseTarSize(buf) {
  if ((buf[0] & 0x80) !== 0) {
    // GNU/PAX base-256 big-endian unsigned integer (high bit set).
    let size = BigInt(buf[0] & 0x7f);
    for (let i = 1; i < buf.length; i += 1) {
      size = (size << 8n) | BigInt(buf[i]);
    }
    if (size > BigInt(Number.MAX_SAFE_INTEGER)) {
      throw new Error('Tar entry size exceeds safe integer limit');
    }
    return Number(size);
  }
  return parseOctal(buf);
}

function verifyHeaderChecksum(block) {
  const expected = parseOctal(block.subarray(148, 156));
  let unsignedSum = 0;
  let signedSum = 0;
  for (let i = 0; i < TAR_BLOCK_SIZE; i += 1) {
    const byte = i >= 148 && i < 156 ? 0x20 : block[i];
    unsignedSum += byte;
    signedSum += byte > 127 ? byte - 256 : byte;
  }
  if (expected !== unsignedSum && expected !== signedSum) {
    throw new Error('Invalid tar header checksum');
  }
}

function parsePaxRecords(data) {
  const records = {};
  let pos = 0;
  while (pos < data.length) {
    const spaceIdx = data.indexOf(0x20, pos);
    if (spaceIdx === -1) {
      throw new Error('Malformed PAX extended header record (missing length delimiter)');
    }
    const lenText = data.subarray(pos, spaceIdx).toString('ascii');
    if (!/^[0-9]+$/.test(lenText)) {
      throw new Error(`Malformed PAX extended header length: "${lenText}"`);
    }
    const recordLen = Number.parseInt(lenText, 10);
    if (recordLen < 5 || pos + recordLen > data.length) {
      throw new Error('Truncated or invalid PAX extended header record');
    }
    const record = data.subarray(spaceIdx + 1, pos + recordLen - 1).toString('utf8');
    const eqIdx = record.indexOf('=');
    if (eqIdx === -1) {
      throw new Error('Malformed PAX extended header entry (missing "=")');
    }
    const key = record.slice(0, eqIdx);
    const value = record.slice(eqIdx + 1);
    records[key] = value;
    pos += recordLen;
  }
  return records;
}

function validateRelativeArchivePath(rawPath, isDir) {
  if (!rawPath || rawPath.includes('\0') || rawPath.includes('\\') || rawPath.startsWith('/')) {
    throw new Error(`Unsafe archive entry path: "${rawPath}"`);
  }
  const trimmed = isDir ? rawPath.replace(/\/+$/, '') : rawPath;
  if (!trimmed) {
    throw new Error(`Unsafe empty archive entry path: "${rawPath}"`);
  }
  const segments = trimmed.split('/');
  for (const segment of segments) {
    if (!segment || segment === '.' || segment === '..') {
      throw new Error(`Unsafe archive path traversal in "${rawPath}"`);
    }
  }
  return trimmed;
}

export function extractCanaryBinaryFromTarGz(tarGzBuffer, expectedDirPrefix) {
  if (
    typeof expectedDirPrefix !== 'string' ||
    !expectedDirPrefix.startsWith('canary-v') ||
    expectedDirPrefix.startsWith('canary-trading-') ||
    expectedDirPrefix.includes('/') ||
    expectedDirPrefix.includes('\\') ||
    expectedDirPrefix.includes('..')
  ) {
    throw new Error(`Invalid expected archive prefix: "${String(expectedDirPrefix)}"`);
  }

  const tarBytes = zlib.gunzipSync(tarGzBuffer, { maxOutputLength: MAX_UNCOMPRESSED_TAR_BYTES });
  if (tarBytes.length === 0 || tarBytes.length % TAR_BLOCK_SIZE !== 0) {
    throw new Error('Invalid tar archive length');
  }

  const allowedFiles = new Set([
    `${expectedDirPrefix}/canary`,
    `${expectedDirPrefix}/LICENSE`,
    `${expectedDirPrefix}/README.md`,
  ]);
  const targetEntryPath = `${expectedDirPrefix}/canary`;

  let offset = 0;
  let globalPax = {};
  let nextPax = {};
  let nextLongName = null;
  let canaryBinary = null;
  let seenZeroBlock = false;

  while (offset + TAR_BLOCK_SIZE <= tarBytes.length) {
    const header = tarBytes.subarray(offset, offset + TAR_BLOCK_SIZE);
    offset += TAR_BLOCK_SIZE;

    if (isZeroBlock(header)) {
      if (seenZeroBlock) {
        break;
      }
      seenZeroBlock = true;
      continue;
    }
    seenZeroBlock = false;

    verifyHeaderChecksum(header);

    const name = readCString(header.subarray(0, 100));
    const prefix = readCString(header.subarray(345, 500));
    const typeflag = String.fromCharCode(header[156]);
    const headerSize = parseTarSize(header.subarray(124, 136));

    const effectiveSize = nextPax.size !== undefined
      ? Number.parseInt(nextPax.size, 10)
      : globalPax.size !== undefined
        ? Number.parseInt(globalPax.size, 10)
        : headerSize;
    if (!Number.isSafeInteger(effectiveSize) || effectiveSize < 0) {
      throw new Error(`Invalid tar entry size: ${String(effectiveSize)}`);
    }

    const paddedSize = Math.ceil(effectiveSize / TAR_BLOCK_SIZE) * TAR_BLOCK_SIZE;
    if (offset + paddedSize > tarBytes.length) {
      throw new Error('Truncated tar archive entry');
    }
    const data = tarBytes.subarray(offset, offset + effectiveSize);
    offset += paddedSize;

    if (typeflag === 'x') {
      nextPax = { ...nextPax, ...parsePaxRecords(data) };
      continue;
    }
    if (typeflag === 'g') {
      globalPax = { ...globalPax, ...parsePaxRecords(data) };
      continue;
    }
    if (typeflag === 'L') {
      nextLongName = data.toString('utf8').replace(/\0+$/, '');
      continue;
    }

    const rawPath = nextPax.path ?? nextLongName ?? globalPax.path ?? (prefix ? `${prefix}/${name}` : name);
    nextPax = {};
    nextLongName = null;

    if (typeflag === '5') {
      const dirPath = validateRelativeArchivePath(rawPath, true);
      if (dirPath !== expectedDirPrefix) {
        throw new Error(`Unexpected directory entry in archive: "${rawPath}"`);
      }
      continue;
    }

    if (typeflag !== '0' && typeflag !== '\0') {
      throw new Error(`Refusing non-regular archive entry type "${typeflag}" for "${rawPath}"`);
    }

    const entryPath = validateRelativeArchivePath(rawPath, false);
    if (!allowedFiles.has(entryPath)) {
      throw new Error(`Unexpected file entry in archive: "${entryPath}"`);
    }

    if (entryPath === targetEntryPath) {
      if (canaryBinary !== null) {
        throw new Error(`Duplicate canary binary entry in archive: "${entryPath}"`);
      }
      canaryBinary = Buffer.from(data);
    }
  }

  if (canaryBinary === null || canaryBinary.length === 0) {
    throw new Error(`Archive is missing non-empty executable "${targetEntryPath}"`);
  }
  return canaryBinary;
}
