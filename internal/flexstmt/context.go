// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"context"
	"io"
)

// MaxParallelParses is how many reports a process parses at a time. It bounds
// how many full XML object graphs are in memory; further callers wait without
// allocating one, and can cancel. Health and status never enter this gate.
const MaxParallelParses = 4

var parseSlot = make(chan struct{}, MaxParallelParses)

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
