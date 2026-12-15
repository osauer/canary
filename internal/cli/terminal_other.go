// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build !darwin && !linux

package cli

func isTerminalFD(int) bool { return false }
