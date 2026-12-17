// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import crypto from 'node:crypto';

// Pinned PKIX Ed25519 public key matching internal/update/release-signing-key.ed25519.pem.
export const RELEASE_SIGNING_PUBLIC_KEY_PEM = [
  '-----BEGIN PUBLIC KEY-----',
  'MCowBQYDK2VwAyEALorPFjBAyuBEOY3NahqVw0uChHbCAU9ZzCiTD2Koa5w=',
  '-----END PUBLIC KEY-----',
  '',
].join('\n');

const RAW_BASE64_SIGNATURE_RE = /^[A-Za-z0-9+/]{86}$/;
const HEX_SHA256_RE = /^[0-9a-f]{64}$/i;

export function sha256Hex(data) {
  return crypto.createHash('sha256').update(data).digest('hex');
}

export function verifyEd25519Signature(sumsBytes, sigBytesOrText, publicKeyPem = RELEASE_SIGNING_PUBLIC_KEY_PEM) {
  const sumBuf = Buffer.isBuffer(sumsBytes) ? sumsBytes : Buffer.from(sumsBytes);
  if (sumBuf.length === 0) {
    throw new Error('SHA256SUMS is empty');
  }

  const sigText = (Buffer.isBuffer(sigBytesOrText) ? sigBytesOrText.toString('utf8') : String(sigBytesOrText)).trim();
  if (!RAW_BASE64_SIGNATURE_RE.test(sigText)) {
    throw new Error('SHA256SUMS.ed25519 has invalid Ed25519 signature encoding');
  }

  const sigBuf = Buffer.from(sigText, 'base64');
  if (sigBuf.length !== 64) {
    throw new Error(`SHA256SUMS.ed25519 decoded to ${sigBuf.length} bytes, expected 64`);
  }

  const publicKey = crypto.createPublicKey(publicKeyPem);
  if (!crypto.verify(null, sumBuf, publicKey, sigBuf)) {
    throw new Error('Ed25519 signature verification failed for SHA256SUMS');
  }
  return true;
}

export function parseChecksumForAsset(sumsBytesOrText, assetName) {
  if (typeof assetName !== 'string' || !assetName.startsWith('canary-v') || assetName.startsWith('canary-trading-')) {
    throw new Error(`Refusing non-canonical asset name: "${String(assetName)}"`);
  }

  const text = Buffer.isBuffer(sumsBytesOrText) ? sumsBytesOrText.toString('utf8') : String(sumsBytesOrText);
  const lines = text.split(/\r?\n/);
  const matches = [];

  for (const rawLine of lines) {
    const line = rawLine.trim();
    if (!line) {
      continue;
    }
    const match = /^([0-9a-fA-F]{64})\s+([^\s]+)$/.exec(line);
    if (!match) {
      throw new Error(`Malformed line in SHA256SUMS: "${line}"`);
    }
    const [, digest, file] = match;
    if (file === assetName) {
      matches.push(digest.toLowerCase());
    }
  }

  if (matches.length === 0) {
    throw new Error(`SHA256SUMS does not contain an entry for ${assetName}`);
  }
  if (matches.length > 1) {
    throw new Error(`SHA256SUMS contains duplicate entries for ${assetName}`);
  }
  return matches[0];
}

export function verifyBufferSha256(bytes, expectedHex, label = 'artifact') {
  if (typeof expectedHex !== 'string' || !HEX_SHA256_RE.test(expectedHex)) {
    throw new Error(`Invalid expected SHA-256 digest for ${label}`);
  }
  const expected = expectedHex.toLowerCase();
  const actual = sha256Hex(bytes);
  const aBuf = Buffer.from(actual, 'ascii');
  const bBuf = Buffer.from(expected, 'ascii');
  if (!crypto.timingSafeEqual(aBuf, bBuf)) {
    throw new Error(`SHA-256 mismatch for ${label}: expected ${expected}, got ${actual}`);
  }
  return actual;
}
