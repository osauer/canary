// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Go-doc-restore finds the Go comments that commit 529ed684 cut
// short and proposes their text from before the cut, and proves that a
// change touches comments only.
//
//	go-doc-restore report [-cut REV] [dir ...]
//	go-doc-restore apply  [-cut REV] dir ...
//	go-doc-restore comment-only [-except path ...] BASE
//
// report lists every damaged comment: a comment whose text right after the
// cut is a strict line-wise remainder of its text before it. Each is marked
// "restore" when today's text is still that remainder, or "hand" when it
// changed since and needs a person. apply writes the "restore" proposals
// into the working tree. comment-only fails when a Go file differs from BASE
// in any token outside comments.
package main
