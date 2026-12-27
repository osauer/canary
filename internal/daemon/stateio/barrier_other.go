// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !darwin

package stateio

import "os"

// orderBeforeRename syncs f: only macOS separates ordering a file's bytes from
// emptying the drive's cache.
func orderBeforeRename(f *os.File) error { return f.Sync() }
