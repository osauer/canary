// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Docs-html renders the public documentation site from its Markdown
// sources into a build directory. Markdown is the only prose authority;
// generated HTML is never tracked.
//
// Markdown sits beside the HTML it produces, so a source path is the published
// URL and there is nothing to keep in step. The manifest (pages, in main.go)
// adds only what the file system cannot say: which section a page belongs to,
// how it is described on the handbook index, and which retired URLs still
// redirect to it.
package main
