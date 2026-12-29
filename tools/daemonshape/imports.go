// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// rootName is how an edge names the root.
const rootName = "internal/daemon"

func isBrokerClient(path string) bool {
	return slices.ContainsFunc(brokerClients, func(c string) bool {
		return path == c || strings.HasPrefix(path, c+"/")
	})
}

// daemonImports is who imports what around the daemon's parts, as "a -> b": a
// part and another part, the root or a broker client, and a package outside
// the daemon and a part. A part has its bare name, any other package its path
// in the module.
func daemonImports(pkgs []*packages.Package) map[string]bool {
	name := func(path string) string {
		if n, part := strings.CutPrefix(path, rootPath+"/"); part {
			return n
		}
		return strings.TrimPrefix(path, module+"/")
	}
	out := map[string]bool{}
	for _, p := range pkgs {
		if p.PkgPath == rootPath {
			continue
		}
		part := strings.HasPrefix(p.PkgPath, rootPath+"/")
		for path := range p.Imports {
			if strings.HasPrefix(path, rootPath+"/") || part && (path == rootPath || isBrokerClient(path)) {
				out[name(p.PkgPath)+" -> "+name(path)] = true
			}
		}
	}
	return out
}

// importProblems judges the imports: a part and the root, a circle of parts,
// and a crossing of the broker boundary the boundary file does not name. A new
// import of a sibling part is none.
func importProblems(imports, boundary map[string]bool) []string {
	var p []string
	parts := map[string]string{}
	for _, e := range slices.Sorted(maps.Keys(imports)) {
		from, to, _ := strings.Cut(e, " -> ")
		outside := slices.ContainsFunc([]string{"internal/", "cmd/", "pkg/"}, func(dir string) bool { return strings.HasPrefix(from, dir) })
		client := isBrokerClient(module + "/" + to)
		switch {
		case to == rootName:
			p = append(p, fmt.Sprintf("import: %s: a part never imports the root; pass in what it needs", e))
		case (client || outside) && !boundary[e]:
			p = append(p, fmt.Sprintf("import: %s: only the packages named in %s cross this boundary", e, gatePath))
		case !client && !outside:
			parts[e] = "import"
		}
	}
	for _, e := range slices.Sorted(maps.Keys(boundary)) {
		if !imports[e] {
			p = append(p, fmt.Sprintf("import: %s: the code no longer has this import; take the line out of %s", e, gatePath))
		}
	}
	for _, c := range circles(parts) {
		p = append(p, "import: parts import one another in a circle: "+c)
	}
	return p
}

// readBoundary reads the hand-kept imports, one "a -> b" a line.
func readBoundary(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if from, to, ok := strings.Cut(line, " -> "); !ok || from == "" || to == "" || strings.Contains(to, " ") {
			return nil, fmt.Errorf("%s: %q is not an import, a -> b", path, line)
		}
		out[line] = true
	}
	return out, nil
}
