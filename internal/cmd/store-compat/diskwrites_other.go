// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !darwin

package main

import "errors"

// diskWritesCounted: only macOS keeps the counter the budget is measured in.
const diskWritesCounted = false

var errNoDiskCounter = errors.New("this system does not count a process's writes as macOS does")

func diskWrites(int) (written int64, exited bool, err error) { return 0, false, errNoDiskCounter }

func diskWritesAtExit(int) (int64, error) { return 0, errNoDiskCounter }
