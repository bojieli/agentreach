package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var platforms = []string{
	"linux/amd64", "linux/arm64",
	"darwin/amd64", "darwin/arm64",
	"windows/amd64", "windows/arm64",
}

var (
	buildOnce sync.Once
	built     map[string][]byte
	buildErr  error
)

// binaries cross-compiles a trivial program once per platform. Real compiler
// output rather than hand-written headers, so the test checks the headers the
// release actually produces.
func binaries(t *testing.T) map[string][]byte {
	t.Helper()
	if testing.Short() {
		t.Skip("cross-compiles six binaries")
	}
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "verifyarchives")
		if err != nil {
			buildErr = err
			return
		}
		defer os.RemoveAll(dir)
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
			buildErr = err
			return
		}
		built = map[string][]byte{}
		for _, p := range platforms {
			goos, goarch, _ := strings.Cut(p, "/")
			out := filepath.Join(dir, goos+"-"+goarch)
			cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, src)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0", "GOFLAGS=")
			if b, err := cmd.CombinedOutput(); err != nil {
				buildErr = fmt.Errorf("go build %s: %v\n%s", p, err, b)
				return
			}
			if built[p], err = os.ReadFile(out); err != nil {
				buildErr = err
				return
			}
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return built
}

// release writes one archive per platform the way goreleaser lays them out,
// plus checksums.txt. swap maps an archive's platform to the platform whose
// reach binary it should carry instead.
func release(t *testing.T, swap map[string]string) string {
	t.Helper()
	bins := binaries(t)
	dir := t.TempDir()
	var sums strings.Builder
	for _, p := range platforms {
		goos, goarch, _ := strings.Cut(p, "/")
		mainP := p
		if s, ok := swap[p]; ok {
			mainP = s
		}
		files := map[string][]byte{
			"README.md":       []byte("# reach\n"),
			"docs/WINDOWS.md": []byte("windows\n"),
			"LICENSE":         []byte("MIT\n"),
		}
		for _, h := range wantHelpers {
			hp := strings.Replace(strings.TrimPrefix(h, "reach-helper-"), "-", "/", 1)
			files[h] = bins[hp]
		}
		name := fmt.Sprintf("reach_0.0.0-test_%s_%s", goos, goarch)
		if goos == "windows" {
			files["reach.exe"] = bins[mainP]
			name += ".zip"
			writeZip(t, filepath.Join(dir, name), files)
		} else {
			files["reach"] = bins[mainP]
			name += ".tar.gz"
			writeTarGz(t, filepath.Join(dir, name), files)
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeZip(t *testing.T, p string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for name, b := range files {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeTarGz(t *testing.T, p string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, b := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []interface{ Close() error }{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGoodReleasePasses(t *testing.T) {
	dir := release(t, nil)
	report, err := verifyDir(dir)
	if err != nil {
		t.Fatalf("a correct release failed: %v", err)
	}
	// six archives × (reach + four helpers), plus the checksums line
	if len(report) != 6*5+1 {
		t.Fatalf("checked %d things, want %d:\n%s", len(report), 6*5+1, strings.Join(report, "\n"))
	}
}

// The failure in issue #38: an arm64 reach.exe in the amd64 zip, with a
// checksums.txt that matches it perfectly.
func TestArm64ExeInAmd64ZipFails(t *testing.T) {
	dir := release(t, map[string]string{"windows/amd64": "windows/arm64"})
	_, err := verifyDir(dir)
	if err == nil {
		t.Fatal("an arm64 reach.exe in the windows_amd64 zip passed")
	}
	want := "reach_0.0.0-test_windows_amd64.zip: reach.exe is built for windows/arm64, but should be windows/amd64"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error does not name the mismatch:\n%v", err)
	}
}

// Swapped both ways must report both archives, not stop at the first.
func TestSwappedPairReportsBoth(t *testing.T) {
	dir := release(t, map[string]string{
		"linux/amd64": "linux/arm64",
		"linux/arm64": "linux/amd64",
	})
	_, err := verifyDir(dir)
	if err == nil {
		t.Fatal("swapped linux archives passed")
	}
	for _, a := range []string{"linux_amd64.tar.gz", "linux_arm64.tar.gz"} {
		if !strings.Contains(err.Error(), a) {
			t.Errorf("error does not mention %s:\n%v", a, err)
		}
	}
}

func TestWrongOSFails(t *testing.T) {
	dir := release(t, map[string]string{"darwin/arm64": "linux/arm64"})
	if _, err := verifyDir(dir); err == nil || !strings.Contains(err.Error(), "linux/arm64, but should be darwin/arm64") {
		t.Fatalf("a linux binary in the darwin archive was not caught: %v", err)
	}
}

func TestChecksumMismatchFails(t *testing.T) {
	dir := release(t, nil)
	sums := filepath.Join(dir, "checksums.txt")
	b, err := os.ReadFile(sums)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	lines[0] = strings.Repeat("0", 64) + lines[0][64:]
	if err := os.WriteFile(sums, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyDir(dir); err == nil || !strings.Contains(err.Error(), "checksums.txt says") {
		t.Fatalf("a wrong checksum was not caught: %v", err)
	}
}

func TestUnlistedArchiveFails(t *testing.T) {
	dir := release(t, nil)
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyDir(dir); err == nil || !strings.Contains(err.Error(), "does not list") {
		t.Fatalf("archives missing from checksums.txt were not caught: %v", err)
	}
}

func TestMissingBinaryFails(t *testing.T) {
	dir := t.TempDir()
	writeZip(t, filepath.Join(dir, "reach_0.0.0_windows_amd64.zip"), map[string][]byte{"README.md": []byte("x")})
	_, err := verifyDir(dir)
	if err == nil || !strings.Contains(err.Error(), "missing reach.exe") {
		t.Fatalf("an archive without reach.exe passed: %v", err)
	}
}

func TestEmptyDirFails(t *testing.T) {
	if _, err := verifyDir(t.TempDir()); err == nil {
		t.Fatal("a directory with no archives passed")
	}
}
