// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

var elfHeader = []byte{0x7F, 0x45, 0x4C, 0x46, 0x02, 0x01, 0x01, 0x00,
	'p', 'a', 'd', 'd', 'i', 'n', 'g'}

func buildTarball(t *testing.T, payload []byte) []byte {
	return buildTarballEntry(t, "canary", payload)
}

func buildTarballEntry(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{
		Name:     name,
		Mode:     0o755,
		Size:     int64(len(payload)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatalf("write tar payload: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func hashHex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestResolveInstallDirRejectsRetiredEnvironment(t *testing.T) {
	t.Setenv("IBKR_INSTALL_DIR", "")
	t.Setenv("CANARY_INSTALL_DIR", t.TempDir())
	if _, err := ResolveInstallDir(); err == nil || !strings.Contains(err.Error(), "CANARY_INSTALL_DIR") {
		t.Fatalf("ResolveInstallDir error = %v, want retired-variable guidance", err)
	}
}

func TestLatestReleaseForInstalledMajor(t *testing.T) {
	releases := []Release{{TagName: "v4.0.0", Draft: true}, {TagName: "v3.1.0", Prerelease: true}, {TagName: "v3.0.1"}, {TagName: "v3.0.0"}, {TagName: "v2.8.6", Draft: true}, {TagName: "v2.8.5"}, {TagName: "v2.8.4"}, {TagName: "not-semver"}}
	for installed, want := range map[string]string{"v2.8.4": "v2.8.5", "2.7.0": "v2.8.5", "v3.0.0": "v3.0.1", "dev": "v3.0.1", "": "v3.0.1"} {
		t.Run(installed, func(t *testing.T) {
			got, err := latestReleaseForInstalledMajor(releases, installed)
			if err != nil || got.TagName != want {
				t.Fatalf("release = %v, err = %v; want %s", got, err, want)
			}
		})
	}
	if _, err := latestReleaseForInstalledMajor(releases, "v4.0.0"); err == nil || !strings.Contains(err.Error(), "v4") {
		t.Fatalf("missing maintained v4 line error = %v", err)
	}
}

// An update stays on the installed major, so the release it returns is the
// only place a caller can learn that a later major line has a stable release.
func TestLatestReleaseNamesNewerMajor(t *testing.T) {
	list := func() []Release {
		return []Release{{TagName: "v5.0.0", Prerelease: true}, {TagName: "v4.2.0", Draft: true}, {TagName: "v4.0.0"}, {TagName: "v4.1.0"}, {TagName: "v3.0.1"}, {TagName: "v2.8.5"}}
	}
	for installed, want := range map[string]string{"v3.0.0": "v4.1.0", "v2.8.4": "v4.1.0", "v4.0.0": "", "dev": ""} {
		t.Run(installed, func(t *testing.T) {
			got, err := latestReleaseForInstalledMajor(list(), installed)
			if err != nil || got.NewerMajor != want {
				t.Fatalf("release = %+v, err = %v; want NewerMajor %q", got, err, want)
			}
		})
	}
	got, err := latestReleaseForInstalledMajor([]Release{{TagName: "v10.0.0"}, {TagName: "v9.3.0"}, {TagName: "v3.0.1"}}, "v3.0.0")
	if err != nil || got.NewerMajor != "v10.0.0" {
		t.Fatalf("release = %+v, err = %v; want NewerMajor v10.0.0 (majors compare as numbers)", got, err)
	}
}

func TestFetchLatestReleasePagination(t *testing.T) {
	var pageCalls int
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pageCalls++
		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("Link", `<`+srv.URL+`/releases?per_page=100&page=2>; rel="next", <`+srv.URL+`/releases?per_page=100&page=2>; rel="last"`)
			_, _ = w.Write([]byte(`[{"tag_name":"v4.0.2"},{"tag_name":"v4.0.1"}]`))
		case "2":
			_, _ = w.Write([]byte(`[{"tag_name":"v2.8.5"},{"tag_name":"v2.8.4"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Installed v2.8.4 is only on page 2; updater must follow Link rel="next"
	// and still report NewerMajor v4.0.2 from page 1.
	pageCalls = 0
	got, err := fetchLatestReleaseFromURL(context.Background(), srv.Client(), srv.URL+"/releases?per_page=100", "v2.8.4")
	if err != nil {
		t.Fatalf("v2.8.4 across pages failed: %v", err)
	}
	if got.TagName != "v2.8.5" || got.NewerMajor != "v4.0.2" {
		t.Fatalf("got %+v, want TagName=v2.8.5 NewerMajor=v4.0.2", got)
	}
	if pageCalls != 2 {
		t.Fatalf("expected 2 page fetches for v2.8.4, got %d", pageCalls)
	}

	// Installed v4.0.1 is already on page 1; updater should stop after page 1.
	pageCalls = 0
	got, err = fetchLatestReleaseFromURL(context.Background(), srv.Client(), srv.URL+"/releases?per_page=100", "v4.0.1")
	if err != nil || got.TagName != "v4.0.2" || got.NewerMajor != "" {
		t.Fatalf("v4.0.1 got %+v err=%v", got, err)
	}
	if pageCalls != 1 {
		t.Fatalf("expected early stop at 1 page for v4.0.1, got %d", pageCalls)
	}

	// Cross-host Link header must be ignored (never redirect off origin).
	crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://evil.example/releases?page=2>; rel="next"`)
		_, _ = w.Write([]byte(`[{"tag_name":"v4.0.2"}]`))
	}))
	defer crossSrv.Close()
	if _, err := fetchLatestReleaseFromURL(context.Background(), crossSrv.Client(), crossSrv.URL+"/releases", "v2.8.4"); err == nil {
		t.Fatal("expected NoReleaseOnMajorError when Link points off-origin")
	}
}

// GitHub lists only the newest releases. Once a later major line has filled
// that list, an older line finds no release of its own; the error must still
// name the newer line, or its users are never told.
func TestLatestReleaseOffListMajorNamesNewerMajor(t *testing.T) {
	_, err := latestReleaseForInstalledMajor([]Release{{TagName: "v3.56.1"}, {TagName: "v3.56.0"}, {TagName: "v4.0.0", Prerelease: true}}, "v2.8.4")
	lineErr, ok := errors.AsType[*NoReleaseOnMajorError](err)
	if !ok || lineErr.Major != "v2" || lineErr.NewerMajor != "v3.56.1" {
		t.Fatalf("err = %#v, want NoReleaseOnMajorError{v2, v3.56.1}", err)
	}
	_, err = latestReleaseForInstalledMajor([]Release{{TagName: "v3.56.1"}}, "v4.0.0")
	lineErr, ok = errors.AsType[*NoReleaseOnMajorError](err)
	if !ok || lineErr.Major != "v4" || lineErr.NewerMajor != "" {
		t.Fatalf("err = %#v, want NoReleaseOnMajorError{v4, \"\"}", err)
	}
}

func TestEvaluateAvailabilityFailsClosedForDevelopmentBuildsAndDowngrades(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		installed string
		latest    string
		state     AvailabilityState
		available bool
	}{
		{name: "new stable", installed: "v3.0.1", latest: "v3.0.2", state: AvailabilityAvailable, available: true},
		{name: "equal", installed: "v3.0.2", latest: "v3.0.2", state: AvailabilityCurrent},
		{name: "newer installed", installed: "v3.1.0", latest: "v3.0.2", state: AvailabilityNewerInstalled},
		{name: "git describe ahead", installed: "v3.0.1-39-g7b62a7d4", latest: "v3.0.1", state: AvailabilityDevelopmentBuild},
		{name: "git describe dirty", installed: "v3.0.1-39-g7b62a7d4-dirty", latest: "v3.0.2", state: AvailabilityDevelopmentBuild},
		{name: "tag dirty", installed: "v3.0.1-dirty", latest: "v3.0.2", state: AvailabilityDevelopmentBuild},
		{name: "build metadata dirty", installed: "v2.8.5-0.20260813190449-dcc9af72fc6b+dirty", latest: "v2.8.5", state: AvailabilityDevelopmentBuild},
		{name: "dev", installed: "dev", latest: "v3.0.2", state: AvailabilityDevelopmentBuild},
		{name: "commit only", installed: "7b62a7d4", latest: "v3.0.2", state: AvailabilityInvalidVersion},
		{name: "different major", installed: "v2.8.5", latest: "v3.0.2", state: AvailabilityDifferentMajor},
		{name: "release candidate", installed: "v3.0.2-rc.1", latest: "v3.0.2", state: AvailabilityAvailable, available: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := EvaluateAvailability(tc.installed, tc.latest)
			if got.State != tc.state || got.Available != tc.available {
				t.Fatalf("EvaluateAvailability(%q, %q) = %+v, want state=%q available=%t", tc.installed, tc.latest, got, tc.state, tc.available)
			}
		})
	}
}

func TestInstallCanonicalRejectsNonRegularPublicPaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path string
		make func(t *testing.T, path string)
	}{
		{
			name: "canonical symlink",
			path: "canary",
			make: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Symlink("target", path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "pre-upgrade symlink",
			path: "ibkr",
			make: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Symlink("target", path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "pre-upgrade directory",
			path: "ibkr",
			make: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.make(t, filepath.Join(dir, tc.path))
			src := filepath.Join(t.TempDir(), "candidate")
			writeFile(t, src, []byte("new-canary"))
			if err := InstallCanonical(src, dir); err == nil || !strings.Contains(err.Error(), "regular file") {
				t.Fatalf("InstallCanonical error = %v, want non-regular-path rejection", err)
			}
		})
	}
}

func TestRunInstall_EndToEnd(t *testing.T) {
	_, privateKey := useTestEd25519Key(t)
	tarball := buildTarball(t, elfHeader)
	assetName := "canary-v9.9.9-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	sums := hashHex(tarball) + "  " + assetName + "\n"
	compact := base64.RawStdEncoding.EncodeToString(ed25519.Sign(privateKey, []byte(sums))) + "\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS.ed25519"):
			_, _ = io.WriteString(w, compact)
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			_, _ = w.Write([]byte(sums))
		case strings.HasSuffix(r.URL.Path, assetName):
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	installDir := t.TempDir()
	t.Setenv("CANARY_INSTALL_DIR", installDir)
	t.Setenv("XDG_CACHE_HOME", cacheDir)

	rel := &Release{
		TagName: "v9.9.9",
		Assets: []Asset{
			{Name: "SHA256SUMS", URL: srv.URL + "/SHA256SUMS"},
			{Name: "SHA256SUMS.ed25519", URL: srv.URL + "/SHA256SUMS.ed25519"},
			{Name: assetName, URL: srv.URL + "/" + assetName},
		},
	}
	plan, err := PlanFor(rel)
	if err != nil {
		t.Fatalf("PlanFor: %v", err)
	}
	if !strings.HasPrefix(plan.InstallDir, installDir) {
		t.Fatalf("InstallDir = %q, want prefix %q", plan.InstallDir, installDir)
	}
	if filepath.Base(plan.DestPath) != "canary" {
		t.Fatalf("install path = %q, want canonical canary path", plan.DestPath)
	}
	if plan.ArchiveRoot != strings.TrimSuffix(assetName, ".tar.gz") {
		t.Fatalf("ArchiveRoot = %q, want %q", plan.ArchiveRoot, strings.TrimSuffix(assetName, ".tar.gz"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := RunInstall(ctx, plan); err != nil {
		t.Fatalf("RunInstall: %v", err)
	}

	got, err := os.ReadFile(plan.DestPath)
	if err != nil {
		t.Fatalf("read DestPath: %v", err)
	}
	if !bytes.Equal(got, elfHeader) {
		t.Fatalf("DestPath contents differ from synthetic binary")
	}
	if _, err := os.Lstat(filepath.Join(plan.InstallDir, "ibkr")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-upgrade executable path was published (err=%v)", err)
	}
}

var _ = syscall.SIGINT

func useTestEd25519Key(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		t.Fatal(err)
	}
	original := embeddedEd25519PublicKeyPEM
	embeddedEd25519PublicKeyPEM = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	t.Cleanup(func() { embeddedEd25519PublicKeyPEM = original })
	return publicKey, privateKey
}

func TestVerifyEd25519SignatureRoundtripAndTamper(t *testing.T) {
	_, privateKey := useTestEd25519Key(t)
	message := []byte("abc123  canary-v3.2.0-darwin-arm64.tar.gz\n")
	signature := base64.RawStdEncoding.EncodeToString(ed25519.Sign(privateKey, message))
	if err := VerifyEd25519Signature(bytes.NewReader(message), strings.NewReader(signature+"\n")); err != nil {
		t.Fatalf("VerifyEd25519Signature: %v", err)
	}
	if err := VerifyEd25519Signature(bytes.NewReader(append(message, '!')), strings.NewReader(signature)); !errors.Is(err, ErrEd25519SignatureInvalid) {
		t.Fatalf("tampered signature error = %v", err)
	}
}

func TestRunInstallUsesEd25519WithoutRequestingPGP(t *testing.T) {
	_, privateKey := useTestEd25519Key(t)
	tarb := buildTarball(t, elfHeader)
	assetName := "canary-v9.9.9-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	sums := hashHex(tarb) + "  " + assetName + "\n"
	compact := base64.RawStdEncoding.EncodeToString(ed25519.Sign(privateKey, []byte(sums))) + "\n"
	requestedPGP := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS.ed25519"):
			_, _ = io.WriteString(w, compact)
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS.asc"):
			requestedPGP = true
			http.Error(w, "must not fall back", http.StatusInternalServerError)
		case strings.HasSuffix(r.URL.Path, "/SHA256SUMS"):
			_, _ = io.WriteString(w, sums)
		case strings.HasSuffix(r.URL.Path, assetName):
			_, _ = w.Write(tarb)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("CANARY_INSTALL_DIR", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	plan, err := PlanFor(&Release{TagName: "v9.9.9", Assets: []Asset{
		{Name: "SHA256SUMS", URL: srv.URL + "/SHA256SUMS"},
		{Name: "SHA256SUMS.asc", URL: srv.URL + "/SHA256SUMS.asc"},
		{Name: "SHA256SUMS.ed25519", URL: srv.URL + "/SHA256SUMS.ed25519"},
		{Name: assetName, URL: srv.URL + "/" + assetName},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := RunInstall(context.Background(), plan); err != nil {
		t.Fatalf("RunInstall: %v", err)
	}
	if requestedPGP {
		t.Fatal("RunInstall requested the OpenPGP fallback despite a compact signature")
	}
	if _, err := os.Stat(plan.ExtractDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ExtractDir %s survived RunInstall cleanup: err=%v", plan.ExtractDir, err)
	}
}

func TestPlanForRequiresEd25519Signature(t *testing.T) {
	assetName := "canary-v9.9.9-" + runtime.GOOS + "-" + runtime.GOARCH + ".tar.gz"
	_, err := PlanFor(&Release{TagName: "v9.9.9", Assets: []Asset{
		{Name: "SHA256SUMS", URL: "https://example.invalid/SHA256SUMS"},
		{Name: "SHA256SUMS.asc", URL: "https://example.invalid/SHA256SUMS.asc"},
		{Name: assetName, URL: "https://example.invalid/" + assetName},
	}})
	if !errors.Is(err, ErrEd25519SignatureMissing) {
		t.Fatalf("PlanFor error = %v, want ErrEd25519SignatureMissing", err)
	}
}

var _ = io.Discard

func TestDefaultUpdateDestinationCannotSplitInstallation(t *testing.T) {
	home := t.TempDir()
	canonical := filepath.Join(home, ".local", "bin", "canary")
	if _, err := defaultInstallDirForExecutable(home, canonical); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(home, "custom apps", "bin", "canary")
	if _, err := defaultInstallDirForExecutable(home, custom); err == nil || !strings.Contains(err.Error(), "CANARY_INSTALL_DIR") {
		t.Fatalf("custom path err=%v", err)
	}
	t.Setenv("CANARY_INSTALL_DIR", filepath.Dir(custom))
	if got, err := ResolveInstallDir(); err != nil || got != filepath.Dir(custom) {
		t.Fatalf("override=%s %v", got, err)
	}
}

// A stable updater takes only stable releases: a release flagged as a
// prerelease and a prerelease tag published without the flag are both
// skipped, on the installed line and as the newer line it names.
func TestLatestReleaseSkipsPrereleaseTags(t *testing.T) {
	for _, tc := range []struct {
		name       string
		releases   []Release
		want       string
		newerMajor string
	}{
		{"flagged prerelease", []Release{{TagName: "v4.1.0", Prerelease: true}, {TagName: "v4.0.1"}}, "v4.0.1", ""},
		{"unflagged rc tag", []Release{{TagName: "v4.1.0-rc.1"}, {TagName: "v4.0.1"}}, "v4.0.1", ""},
		{"unflagged rc tag on a newer line", []Release{{TagName: "v5.0.0-rc.1"}, {TagName: "v4.0.1"}}, "v4.0.1", ""},
		{"stable tag", []Release{{TagName: "v4.1.0"}, {TagName: "v4.0.1"}, {TagName: "v5.0.0"}}, "v4.1.0", "v5.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := latestReleaseForInstalledMajor(tc.releases, "v4.0.0")
			if err != nil || got.TagName != tc.want || got.NewerMajor != tc.newerMajor {
				t.Fatalf("release = %+v, err = %v; want %s, NewerMajor %q", got, err, tc.want, tc.newerMajor)
			}
		})
	}
}
