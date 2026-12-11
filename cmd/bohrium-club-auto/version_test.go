package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testBuildSHA = "ci-0123456789abcdef0123456789abcdef01234567"

func writeTestVersion(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, versionFileName)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestResolveRuntimeVersionPrefersSiblingFile(t *testing.T) {
	dir := t.TempDir()
	writeTestVersion(t, dir, "v0.0.1-beta32\n")
	if got := resolveRuntimeVersionInDirs([]string{dir}, testBuildSHA); got != "v0.0.1-beta32" {
		t.Fatalf("resolved version = %q, want v0.0.1-beta32", got)
	}
}

func TestResolveRuntimeVersionParsesTolerantly(t *testing.T) {
	cases := map[string]string{
		"bom+crlf":       "\ufeffv0.0.1-beta32\r\n",
		"leading blanks": "\n\n  v0.0.1-beta32  \n",
		"trailing text":  "v0.0.1-beta32\nsecond line ignored\n",
		"no newline":     "v0.0.1-beta32",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestVersion(t, dir, content)
			if got := resolveRuntimeVersionInDirs([]string{dir}, testBuildSHA); got != "v0.0.1-beta32" {
				t.Fatalf("resolved version = %q, want v0.0.1-beta32", got)
			}
		})
	}
}

func TestResolveRuntimeVersionFallsBackToBuildVersion(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"missing file": func(t *testing.T, dir string) {},
		"empty file": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, "")
		},
		"blank only": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, "   \n\n\t\n")
		},
		"space in tag": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, "v0.0.1 beta32\n")
		},
		"path separator": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, "release/v1\n")
		},
		"leading dot": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, ".hidden\n")
		},
		"too long": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, strings.Repeat("a", 129)+"\n")
		},
		"oversized file": func(t *testing.T, dir string) {
			writeTestVersion(t, dir, "v0.0.1-beta32\n"+strings.Repeat("#", maxVersionFileBytes)+"\n")
		},
		"directory": func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, versionFileName), 0o755); err != nil {
				t.Fatalf("mkdir VERSION: %v", err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			setup(t, dir)
			if got := resolveRuntimeVersionInDirs([]string{dir}, testBuildSHA); got != testBuildSHA {
				t.Fatalf("resolved version = %q, want the build label %q", got, testBuildSHA)
			}
		})
	}
}

func TestResolveRuntimeVersionUsesFirstValidDirectory(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	writeTestVersion(t, second, "v0.0.1-beta33\n")
	if got := resolveRuntimeVersionInDirs([]string{first, second}, testBuildSHA); got != "v0.0.1-beta33" {
		t.Fatalf("resolved version = %q, want the second directory's tag", got)
	}

	writeTestVersion(t, first, "not a tag\n")
	if got := resolveRuntimeVersionInDirs([]string{first, second}, testBuildSHA); got != "v0.0.1-beta33" {
		t.Fatalf("resolved version = %q, want the fallback to skip an invalid first file", got)
	}
}

func TestResolveRuntimeVersionSkipsBlankDirectories(t *testing.T) {
	dir := t.TempDir()
	writeTestVersion(t, dir, "v0.0.1-beta32\n")
	if got := resolveRuntimeVersionInDirs([]string{"", "  ", dir}, testBuildSHA); got != "v0.0.1-beta32" {
		t.Fatalf("resolved version = %q, want v0.0.1-beta32", got)
	}
}

func TestResolveRuntimeVersionEmptyBuildVersionFallsBackToDev(t *testing.T) {
	if got := resolveRuntimeVersionInDirs([]string{t.TempDir()}, ""); got != "dev" {
		t.Fatalf("resolved version = %q, want dev", got)
	}
	if got := normalizeBuildVersion("   "); got != "dev" {
		t.Fatalf("normalizeBuildVersion(blank) = %q, want dev", got)
	}
}

func TestResolveRuntimeVersionFollowsSymlinkedExecutable(t *testing.T) {
	realDir := t.TempDir()
	linkDir := t.TempDir()
	writeTestVersion(t, realDir, "v0.0.1-beta32\n")

	realExe := filepath.Join(realDir, "bohrium-club-auto")
	if err := os.WriteFile(realExe, []byte("binary"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	linkExe := filepath.Join(linkDir, "bohrium-club-auto")
	if err := os.Symlink(realExe, linkExe); err != nil {
		t.Skipf("symlink unavailable on this platform: %v", err)
	}
	resolved, err := filepath.EvalSymlinks(linkExe)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dirs := []string{filepath.Dir(linkExe)}
	if resolvedDir := filepath.Dir(resolved); resolvedDir != dirs[0] {
		dirs = append(dirs, resolvedDir)
	}
	if got := resolveRuntimeVersionInDirs(dirs, testBuildSHA); got != "v0.0.1-beta32" {
		t.Fatalf("resolved version = %q, want the tag beside the symlink target", got)
	}
}

func TestFormatCLIVersion(t *testing.T) {
	if got, want := formatCLIVersion("v0.0.1-beta32", testBuildSHA), "bohrium-club-auto v0.0.1-beta32 ("+testBuildSHA+")"; got != want {
		t.Fatalf("formatCLIVersion(release, build) = %q, want %q", got, want)
	}
	if got, want := formatCLIVersion(testBuildSHA, testBuildSHA), "bohrium-club-auto "+testBuildSHA; got != want {
		t.Fatalf("formatCLIVersion(same, same) = %q, want %q", got, want)
	}
	if got, want := formatCLIVersion("", ""), "bohrium-club-auto dev"; got != want {
		t.Fatalf("formatCLIVersion(empty, empty) = %q, want %q", got, want)
	}
	if got, want := formatCLIVersion("  ", ""), "bohrium-club-auto dev"; got != want {
		t.Fatalf("formatCLIVersion(blank, empty) = %q, want %q", got, want)
	}
}

func TestRepoVersionFileIsAValidReleaseTag(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "..", versionFileName))
	if err != nil {
		t.Fatalf("repo VERSION file: %v", err)
	}
	version, ok := readVersionFile(filepath.Join("..", "..", versionFileName))
	if !ok {
		t.Fatalf("repo VERSION file is not a valid release tag: %q", string(content))
	}
	if !strings.HasPrefix(version, "v") {
		t.Fatalf("repo VERSION file = %q, want a v-prefixed release tag", version)
	}
}
