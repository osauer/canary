// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	siteProjectBase = "/canary"
	siteOriginURL   = "https://osauer.dev"
)

var (
	reAttrURL     = regexp.MustCompile(`(?i)\b(?:href|src)=["']([^"']+)["']`)
	reLocURL      = regexp.MustCompile(`(?i)<loc>\s*([^<]+?)\s*</loc>`)
	reAbsoluteURL = regexp.MustCompile(`https://osauer\.dev/canary/[^\s"'<>)&]+`)
	reRetiredBase = regexp.MustCompile(`(?i)https://osauer\.dev/ibkr(?:/|["'<\s])|\b(?:href|src)=["']/ibkr(?:/|["'])`)
	reSchemeSkip  = regexp.MustCompile(`(?i)^(?:mailto|tel|javascript):`)
)

// checkPagesLinks verifies that every local osauer.dev/canary link across the
// built Pages artifact resolves to a real file and that no retired /ibkr base
// appears in any published text asset.
func checkPagesLinks(outputRoot string) error {
	var problems []string
	err := filepath.WalkDir(outputRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".html", ".xml", ".json", ".txt":
		default:
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(outputRoot, path)
		rel = filepath.ToSlash(rel)
		data := string(raw)
		if reRetiredBase.MatchString(data) {
			problems = append(problems, fmt.Sprintf("%s: contains retired /ibkr public base", rel))
		}
		for _, target := range extractPageURLs(data) {
			local := resolveLocalPagePath(target)
			if local == "" {
				continue
			}
			file := targetPageFile(local)
			if _, statErr := os.Stat(filepath.Join(outputRoot, filepath.FromSlash(file))); statErr != nil {
				problems = append(problems, fmt.Sprintf("%s: %s -> missing %s", rel, target, file))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("pages link check failed with %d problem(s):\n  - %s", len(problems), strings.Join(problems, "\n  - "))
	}
	return nil
}

func extractPageURLs(data string) []string {
	var out []string
	for _, m := range reAttrURL.FindAllStringSubmatch(data, -1) {
		out = append(out, m[1])
	}
	for _, m := range reLocURL.FindAllStringSubmatch(data, -1) {
		out = append(out, m[1])
	}
	for _, m := range reAbsoluteURL.FindAllString(data, -1) {
		out = append(out, strings.TrimRight(m, ".,;:"))
	}
	return out
}

func resolveLocalPagePath(raw string) string {
	if raw == "" || strings.HasPrefix(raw, "#") || reSchemeSkip.MatchString(raw) {
		return ""
	}
	var parsed *url.URL
	var err error
	if raw == siteProjectBase || strings.HasPrefix(raw, siteProjectBase+"/") {
		parsed, err = url.Parse(siteOriginURL + raw)
	} else {
		parsed, err = url.Parse(raw)
		if err == nil && parsed.Scheme == "" {
			return ""
		}
	}
	if err != nil {
		return ""
	}
	if parsed.Scheme+"://"+parsed.Host != siteOriginURL {
		return ""
	}
	if parsed.Path != siteProjectBase && !strings.HasPrefix(parsed.Path, siteProjectBase+"/") {
		return ""
	}
	sub := strings.TrimPrefix(parsed.Path, siteProjectBase)
	if sub == "" {
		return "/"
	}
	return sub
}

func targetPageFile(pathname string) string {
	if pathname == "" || pathname == "/" {
		return "index.html"
	}
	clean := strings.TrimLeft(pathname, "/")
	if strings.HasSuffix(pathname, "/") {
		return clean + "index.html"
	}
	return clean
}
