// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"context"
	"io"
)

// A process parses one report at a time. Waiters can cancel without allocating
// a second full XML object graph; health/status never enter this gate.
var parseSlot = make(chan struct{}, 1)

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
