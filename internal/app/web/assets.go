// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package web

import (
	"bytes"
	"embed"
	"path"
	"path/filepath"
	"sync"
)

// Files contains the read-only static PWA assets served by the app host. It is
// presentation content only and carries no runtime state or authority.
//
//go:embed index.html app.js alert-inbox.js alerts.js auth.js brief.js cash-sweep.js chrome.js data-health.js edge.js earnings-relevance.js exposure-relevance.js financing.js lifecycle.js market-events.js market-tape.js opportunities.js orders.js portfolio.js protection-coverage.js protection.js render-runtime.js rules-presentation.js settings.js shared.js shell.js state.js strategies.js stress.js underlyings.js update.js styles/*.css service-worker.js manifest.webmanifest icon-192.png icon-512.png favicon-16.png favicon-32.png favicon-64.png
var Files embed.FS

var stylesCSSBytes = sync.OnceValue(func() []byte {
	entries, err := Files.ReadDir("styles")
	if err != nil {
		panic(err)
	}
	var buf bytes.Buffer
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".css" {
			continue
		}
		raw, err := Files.ReadFile(path.Join("styles", entry.Name()))
		if err != nil {
			panic(err)
		}
		if buf.Len() > 0 && buf.Bytes()[buf.Len()-1] != '\n' {
			buf.WriteByte('\n')
		}
		buf.Write(raw)
	}
	if buf.Len() == 0 {
		panic("web: embedded styles/*.css is empty")
	}
	return buf.Bytes()
})

// StylesCSS returns the concatenated bytes of the embedded styles/*.css
// stylesheets in filename order so /styles.css stays a single HTTP asset.
func StylesCSS() []byte {
	return stylesCSSBytes()
}

// EmbeddedJavaScriptFileNames returns a newly allocated, filename-sorted list
// of root-level JavaScript assets in Files. The embedded set is shared by local
// static routes and the relay path allowlist. The function panics only if the
// compile-time embedded filesystem cannot read its root.
func EmbeddedJavaScriptFileNames() []string {
	entries, err := Files.ReadDir(".")
	if err != nil {
		panic(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".js" {
			names = append(names, entry.Name())
		}
	}
	return names
}
