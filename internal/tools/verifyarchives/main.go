// Command verifyarchives checks that every release archive holds binaries for
// the platform its name claims.
//
// An archive named reach_X_windows_amd64.zip is a promise: unzip it on an
// amd64 Windows machine and reach.exe runs. Nothing in goreleaser checks that
// promise — the name comes from a template and the contents from a build
// matrix, and if the two ever disagree (a swapped artifact, an overwritten
// dist/ path, a hand-replaced asset) the checksums still match, the signature
// still verifies, and the first person to notice is a user whose operating
// system refuses to start the program.
//
// So this reads the executable headers (ELF, Mach-O, PE) of reach itself and
// of every helper in each archive, and fails unless each one is the OS and
// architecture its name says. It never runs anything it inspects. When the
// directory also holds checksums.txt, every archive must be listed there with
// a matching SHA-256, so what was checked is what was signed.
//
// Usage: go run ./internal/tools/verifyarchives <dir>
package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// archiveName is goreleaser's name_template: {{.ProjectName}}_{{.Version}}_{{.Os}}_{{.Arch}}.
var archiveName = regexp.MustCompile(`^reach_(.+)_(linux|darwin|windows)_(amd64|arm64)\.(tar\.gz|zip)$`)

// helperName is how the before-hooks name the helper builds.
var helperName = regexp.MustCompile(`^reach-helper-(linux|darwin|windows)-(amd64|arm64)(\.exe)?$`)

// wantHelpers is what every archive ships, whatever platform it is for: the
// helper runs on the target, not the operator's machine.
var wantHelpers = []string{
	"reach-helper-darwin-amd64",
	"reach-helper-darwin-arm64",
	"reach-helper-linux-amd64",
	"reach-helper-linux-arm64",
}

// maxEntry bounds how much of one archive member is read into memory. The
// binaries are a few MB; anything near this is not something we built.
const maxEntry = 256 << 20

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: verifyarchives <dir>")
		os.Exit(2)
	}
	report, err := verifyDir(os.Args[1])
	for _, line := range report {
		fmt.Println(line)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "::error::"+strings.ReplaceAll(err.Error(), "\n", "%0A"))
		os.Exit(1)
	}
}

// verifyDir checks every release archive in dir. It returns one line per
// binary checked, and an error naming every problem found, not just the first.
func verifyDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var archives []string
	for _, e := range entries {
		if e.Type().IsRegular() && archiveName.MatchString(e.Name()) {
			archives = append(archives, e.Name())
		}
	}
	sort.Strings(archives)
	if len(archives) == 0 {
		return nil, fmt.Errorf("no reach_*_<os>_<arch> archives in %s", dir)
	}

	var report []string
	var problems []string
	for _, name := range archives {
		lines, errs := verifyArchive(filepath.Join(dir, name))
		report = append(report, lines...)
		for _, e := range errs {
			problems = append(problems, name+": "+e)
		}
	}

	sums := filepath.Join(dir, "checksums.txt")
	if _, err := os.Stat(sums); err == nil {
		errs := verifyChecksums(dir, sums, archives)
		problems = append(problems, errs...)
		if len(errs) == 0 {
			report = append(report, fmt.Sprintf("ok  checksums.txt covers all %d archives", len(archives)))
		}
	}

	if len(problems) > 0 {
		return report, errors.New(strings.Join(problems, "\n"))
	}
	return report, nil
}

// verifyArchive checks one archive's binaries against the platform in its name.
func verifyArchive(p string) (report, problems []string) {
	m := archiveName.FindStringSubmatch(filepath.Base(p))
	goos, goarch := m[2], m[3]
	mainBin := "reach"
	if goos == "windows" {
		mainBin = "reach.exe"
	}

	members, err := readMembers(p)
	if err != nil {
		return nil, []string{err.Error()}
	}

	seen := map[string]bool{}
	for name, data := range members {
		got, isExe, err := platformOf(data)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if !isExe {
			continue
		}
		var want string
		switch base := path.Base(name); {
		case name == mainBin:
			want = goos + "/" + goarch
		case path.Dir(name) == "." && helperName.MatchString(base):
			hm := helperName.FindStringSubmatch(base)
			want = hm[1] + "/" + hm[2]
		default:
			problems = append(problems, fmt.Sprintf("unexpected executable %s (%s)", name, got))
			continue
		}
		seen[name] = true
		if got != want {
			problems = append(problems, fmt.Sprintf("%s is built for %s, but should be %s", name, got, want))
			continue
		}
		report = append(report, fmt.Sprintf("ok  %-40s %-28s %s", filepath.Base(p), name, got))
	}

	for _, want := range append([]string{mainBin}, wantHelpers...) {
		if !seen[want] && !hasProblemFor(problems, want) {
			problems = append(problems, "missing "+want)
		}
	}
	sort.Strings(report)
	sort.Strings(problems)
	return report, problems
}

func hasProblemFor(problems []string, name string) bool {
	for _, p := range problems {
		if strings.HasPrefix(p, name+" ") || strings.HasPrefix(p, name+":") {
			return true
		}
	}
	return false
}

// readMembers returns every regular file in a .zip or .tar.gz, keyed by its
// cleaned path inside the archive.
func readMembers(p string) (map[string][]byte, error) {
	out := map[string][]byte{}
	add := func(name string, r io.Reader) error {
		name = path.Clean(strings.TrimPrefix(name, "./"))
		if _, dup := out[name]; dup {
			// Two members with one name: which one a user gets depends on
			// their unzip tool, so neither can be called the checked one.
			return fmt.Errorf("duplicate member %s", name)
		}
		b, err := io.ReadAll(io.LimitReader(r, maxEntry+1))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if len(b) > maxEntry {
			return fmt.Errorf("%s: larger than %d bytes", name, maxEntry)
		}
		out[name] = b
		return nil
	}

	if strings.HasSuffix(p, ".zip") {
		z, err := zip.OpenReader(p)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		for _, f := range z.File {
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f.Name, err)
			}
			err = add(f.Name, rc)
			_ = rc.Close()
			if err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if err := add(h.Name, tr); err != nil {
			return nil, err
		}
	}
}

// platformOf reads an executable header and returns "<goos>/<goarch>". isExe
// is false for anything that is not ELF, Mach-O or PE (docs, licences).
func platformOf(b []byte) (platform string, isExe bool, err error) {
	r := bytes.NewReader(b)
	switch {
	case bytes.HasPrefix(b, []byte(elf.ELFMAG)):
		f, err := elf.NewFile(r)
		if err != nil {
			return "", true, fmt.Errorf("bad ELF: %w", err)
		}
		switch f.Machine {
		case elf.EM_X86_64:
			return "linux/amd64", true, nil
		case elf.EM_AARCH64:
			return "linux/arm64", true, nil
		}
		return "linux/" + f.Machine.String(), true, nil

	case len(b) >= 4 && (bytes.Equal(b[:4], []byte{0xcf, 0xfa, 0xed, 0xfe}) ||
		bytes.Equal(b[:4], []byte{0xfe, 0xed, 0xfa, 0xcf})):
		f, err := macho.NewFile(r)
		if err != nil {
			return "", true, fmt.Errorf("bad Mach-O: %w", err)
		}
		switch f.Cpu {
		case macho.CpuAmd64:
			return "darwin/amd64", true, nil
		case macho.CpuArm64:
			return "darwin/arm64", true, nil
		}
		return "darwin/" + f.Cpu.String(), true, nil

	case len(b) >= 4 && (bytes.Equal(b[:4], []byte{0xca, 0xfe, 0xba, 0xbe}) ||
		bytes.Equal(b[:4], []byte{0xbe, 0xba, 0xfe, 0xca})):
		// A universal binary is not something this release builds, and it
		// would pass for either architecture.
		return "darwin/universal", true, nil

	case bytes.HasPrefix(b, []byte("MZ")):
		f, err := pe.NewFile(r)
		if err != nil {
			return "", true, fmt.Errorf("bad PE: %w", err)
		}
		switch f.Machine {
		case pe.IMAGE_FILE_MACHINE_AMD64:
			return "windows/amd64", true, nil
		case pe.IMAGE_FILE_MACHINE_ARM64:
			return "windows/arm64", true, nil
		}
		return fmt.Sprintf("windows/machine-0x%04x", f.Machine), true, nil
	}
	return "", false, nil
}

// verifyChecksums requires every archive to appear in checksums.txt with the
// SHA-256 of the file on disk.
func verifyChecksums(dir, sums string, archives []string) []string {
	f, err := os.Open(sums)
	if err != nil {
		return []string{err.Error()}
	}
	defer f.Close()
	listed := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 {
			listed[strings.TrimPrefix(fields[1], "*")] = strings.ToLower(fields[0])
		}
	}
	if err := sc.Err(); err != nil {
		return []string{"checksums.txt: " + err.Error()}
	}

	var problems []string
	for _, name := range archives {
		want, ok := listed[name]
		if !ok {
			problems = append(problems, "checksums.txt does not list "+name)
			continue
		}
		got, err := sha256File(filepath.Join(dir, name))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if got != want {
			problems = append(problems, fmt.Sprintf("checksums.txt says %s is %s, but it is %s", name, want, got))
		}
	}
	return problems
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
