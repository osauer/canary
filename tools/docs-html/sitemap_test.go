// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every published page of the manifest is in the sitemap, and no retired URL
// is: a page left out is never indexed, and a redirect stub listed there sends
// a crawler through a redirect.
func TestSitemapListsEveryPublishedPageAndNoRetiredURL(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "site", "sitemap.xml"))
	if err != nil {
		t.Fatal(err)
	}
	var sitemap struct {
		URLs []struct {
			Loc string `xml:"loc"`
		} `xml:"url"`
	}
	if err := xml.Unmarshal(raw, &sitemap); err != nil {
		t.Fatal(err)
	}
	// The repository's site/ directory is the static site root.
	url := func(path string) string { return "https://osauer.dev/canary/" + strings.TrimPrefix(path, "site/") }
	listed := make(map[string]bool, len(sitemap.URLs))
	for _, u := range sitemap.URLs {
		listed[u.Loc] = true
	}
	for _, page := range pages {
		if page.planned() {
			if listed[url(page.output())] {
				t.Errorf("sitemap lists %s, a page not written yet", page.output())
			}
			continue
		}
		if !listed[url(page.output())] {
			t.Errorf("sitemap leaves out the published page %s", page.output())
		}
		for _, legacy := range page.Legacy {
			if listed[url(legacy)] {
				t.Errorf("sitemap lists the retired URL %s", legacy)
			}
		}
	}
}
