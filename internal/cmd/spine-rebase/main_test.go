// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The fixture's one case: a sale must not exceed what is held, and the patch
// takes that bound away.
const (
	fixtureCode = `package sale

// Size is what may be sold of a holding.
func Size(asked, held int) int {
	if asked < 0 {
		return 0
	}
	if asked > held {
		return held
	}
	return asked
}

// Lots counts whole lots.
func Lots(size int) int {
	return size / 100
}
`
	fixtureTest = `package sale

import "testing"

func TestSizeStopsAtTheHolding(t *testing.T) {
	if got := Size(5, 3); got != 3 {
		t.Fatalf("sold %d of 3", got)
	}
}
`
	fixturePatch = `diff --git a/sale/sale.go b/sale/sale.go
--- a/sale/sale.go
+++ b/sale/sale.go
@@ -5,9 +5,6 @@
 	if asked < 0 {
 		return 0
 	}
-	if asked > held {
-		return held
-	}
 	return asked
 }
 
`
	fixturePatchPath = "scripts/regression-spine/oversold.patch"
)

// spine is a repository that holds the script, this command and one case.
type spine struct {
	t   *testing.T
	dir string
}

func newSpine(t *testing.T) spine {
	t.Helper()
	for _, name := range []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM"} {
		t.Setenv(name, os.DevNull)
	}
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(name, "fixture")
	}
	s := spine{t: t, dir: t.TempDir()}
	for to, from := range map[string]string{
		"scripts/test-regression-spine.sh":  "../../../scripts/test-regression-spine.sh",
		"internal/cmd/spine-rebase/main.go": "main.go",
	} {
		content, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		s.write(to, string(content))
	}
	s.write("go.mod", "module fixture\n\ngo 1.26\n")
	s.write("sale/sale.go", fixtureCode)
	s.write("sale/sale_test.go", fixtureTest)
	s.git("init", "-q")
	s.commit()
	s.write(fixturePatchPath, fixturePatch)
	s.write("scripts/regression-spine.tsv", strings.Join([]string{
		"oversold", s.git("rev-parse", "HEAD"), fixturePatchPath, "./sale", "TestSizeStopsAtTheHolding", "TestSizeStopsAtTheHolding",
	}, "\t")+"\n")
	s.commit()
	return s
}

func (s spine) write(path, content string) {
	s.t.Helper()
	path = filepath.Join(s.dir, path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s spine) replace(path, old, changed string) {
	s.t.Helper()
	content, err := os.ReadFile(filepath.Join(s.dir, path))
	if err != nil {
		s.t.Fatal(err)
	}
	if !strings.Contains(string(content), old) {
		s.t.Fatalf("%s does not hold %q", path, old)
	}
	s.write(path, strings.Replace(string(content), old, changed, 1))
}

func (s spine) git(args ...string) string {
	s.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", s.dir}, args...)...).CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (s spine) commit() {
	s.t.Helper()
	s.git("add", "-A")
	s.git("commit", "-q", "-m", "fixture")
}

func (s spine) run(args ...string) (string, bool) {
	s.t.Helper()
	cmd := exec.Command("bash", append([]string{"scripts/test-regression-spine.sh"}, args...)...)
	cmd.Dir = s.dir
	out, err := cmd.CombinedOutput()
	s.t.Logf("%v:\n%s", args, out)
	return string(out), err == nil
}

// A case whose code only moved still holds: the contract passes and changes no
// file, the rewrite puts the new place down, and the proof then runs on it.
func TestAMovedDefectSiteIsFollowed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		move    func(spine)
		follows string // the patch's new file
		pkg     string // the test's new package
	}{
		{
			name:    "the package was renamed",
			move:    func(s spine) { s.git("mv", "sale", "reduction") },
			follows: "reduction/sale.go", pkg: "./reduction",
		},
		{
			name: "the lines around it changed",
			move: func(s spine) {
				s.replace("sale/sale.go", "package sale\n", "package sale\n\nconst lot = 100\n")
				s.replace("sale/sale.go", "asked < 0", "asked <= 0")
			},
			follows: "sale/sale.go", pkg: "./sale",
		},
		{
			name: "its function was cut into another file",
			move: func(s spine) {
				size := fixtureCode[strings.Index(fixtureCode, "// Size"):strings.Index(fixtureCode, "// Lots")]
				s.replace("sale/sale.go", size, "")
				s.write("sale/size.go", "package sale\n\n"+strings.TrimSuffix(size, "\n"))
			},
			follows: "sale/size.go", pkg: "./sale",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSpine(t)
			tc.move(s)
			s.git("add", "-A")
			before := s.git("status", "--porcelain")

			out, ok := s.run("--contract-only")
			if !ok || !strings.Contains(out, "oversold follows the moved code to "+tc.follows) || !strings.Contains(out, "contract: OK (1 cases)") {
				t.Fatalf("the contract did not follow the move: %s", out)
			}
			if after := s.git("status", "--porcelain"); after != before {
				t.Fatalf("the contract changed files:\n%s\nwant\n%s", after, before)
			}

			if out, ok := s.run("--rewrite"); !ok || !strings.Contains(out, "KILLED oversold") || !strings.Contains(out, "rewrote "+fixturePatchPath) {
				t.Fatalf("the rewrite did not write the new place down: %s", out)
			}
			s.commit()
			if row := s.git("show", "HEAD:scripts/regression-spine.tsv"); !strings.Contains(row, "\t"+tc.pkg+"\t") {
				t.Fatalf("the manifest names %q, want %s", row, tc.pkg)
			}
			if out, ok := s.run("--contract-only"); !ok || strings.Contains(out, "follows") {
				t.Fatalf("the rewritten case does not apply as it stands: %s", out)
			}
			if out, ok := s.run(); !ok || !strings.Contains(out, "OK (1/1 historical regressions killed)") {
				t.Fatalf("the proof does not run on the rewritten case: %s", out)
			}
		})
	}
}

// A case whose site was rewritten needs a person, and the refusal says for what.
func TestARewrittenDefectSiteNeedsAPerson(t *testing.T) {
	for _, tc := range []struct {
		name    string
		rewrite func(spine)
		says    string
	}{
		{
			name: "the check is made another way",
			rewrite: func(s spine) {
				s.replace("sale/sale.go", "\tif asked > held {\n\t\treturn held\n\t}\n\treturn asked\n", "\treturn min(asked, held)\n")
			},
			says: "the code it changes is gone or was rewritten: if asked > held {",
		},
		{
			name: "the code carries the defect already",
			rewrite: func(s spine) {
				s.replace("sale/sale.go", "\tif asked > held {\n\t\treturn held\n\t}\n", "")
			},
			says: "the code it changes is gone or was rewritten: if asked > held {",
		},
		{
			name: "the defect stands in two places",
			rewrite: func(s spine) {
				s.replace("sale/sale.go", "asked < 0", "asked <= 0")
				s.write("sale/copy.go", strings.NewReplacer("Size", "Size2", "Lots", "Lots2", "asked < 0", "asked == 0").Replace(fixtureCode))
				s.git("add", "-A")
				s.git("commit", "-q", "-m", "fixture")
				// The patch's own commit cannot help: it was written against other code.
				s.replace(fixturePatchPath, "asked < 0", "asked < -1")
			},
			says: "the code it changes stands in 2 places now",
		},
		{
			name: "a name the defect uses is gone",
			rewrite: func(s spine) {
				s.replace(fixturePatchPath, "-\tif asked > held {\n", "-\tif asked > held {\n+\tif asked > 2*held {\n")
				s.replace(fixturePatchPath, "-\t}\n \treturn", " \t}\n \treturn")
				s.replace(fixturePatchPath, "-\t\treturn held\n", " \t\treturn held\n")
				s.replace(fixturePatchPath, "2*held", "2*Lots(100*held)")
				s.replace(fixturePatchPath, "+5,6 @@", "+5,9 @@")
				s.commit()
				s.git("mv", "sale", "reduction")
				s.replace("reduction/sale.go", "// Lots counts whole lots.\nfunc Lots", "// WholeLots counts whole lots.\nfunc WholeLots")
			},
			says: "the defect no longer compiles where the code moved to",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSpine(t)
			tc.rewrite(s)
			s.git("add", "-A")
			out, ok := s.run("--contract-only")
			if ok || !strings.Contains(out, "the code in which oversold plants its defect was rewritten, so a person must decide") || !strings.Contains(out, tc.says) {
				t.Fatalf("got ok %v, want a refusal that says %q: %s", ok, tc.says, out)
			}
		})
	}
}

// Following a move must not hide a test that lost its bite: nothing is written
// for a defect the test no longer catches.
func TestAFollowedDefectMustStillBeCaught(t *testing.T) {
	s := newSpine(t)
	s.git("mv", "sale/sale.go", "sale/size.go")
	s.replace("sale/sale_test.go", "Size(5, 3); got != 3", "Size(2, 3); got != 2")
	s.commit()
	for _, mode := range [][]string{{"--rewrite"}, nil} {
		if out, ok := s.run(mode...); ok || !strings.Contains(out, "SURVIVED oversold") {
			t.Fatalf("%v passed a case its test does not catch: %s", mode, out)
		}
	}
	if status := s.git("status", "--porcelain"); status != "" {
		t.Fatalf("files were written: %s", status)
	}
}
