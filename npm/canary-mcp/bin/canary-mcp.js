#!/usr/bin/env node
// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

import { runLauncher } from '../lib/launcher.js';

try {
  const code = await runLauncher();
  process.exitCode = code;
} catch (err) {
  const message = err instanceof Error ? err.message : String(err);
  process.stderr.write(`canary-mcp: ${message}\n`);
  process.exitCode = 1;
}
