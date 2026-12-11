package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// versionFileName is the release tag file shipped beside the binary: the runtime
// image carries /usr/local/bin/VERSION and every release archive ships VERSION
// next to the executable. Reading it at runtime keeps the published artifact
// traceable to its ci run (main.Version stays ci-<full SHA>) while the Web UI
// and `version` report the release tag a user actually downloaded.
const versionFileName = "VERSION"

// maxVersionFileBytes bounds the file so a stray document named VERSION can never
// be read into memory.
const maxVersionFileBytes = 256

// releaseVersionPattern mirrors the tag rules in .github/scripts/resolve-ci-run.mjs:
// a tag starts with an alphanumeric character or underscore and then allows
// letters, digits, dot, underscore and hyphen.
var releaseVersionPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// resolveRuntimeVersion returns the version to display: the release tag from the
// VERSION file beside the executable when one is present and valid, otherwise the
// build label injected at compile time (or "dev").
func resolveRuntimeVersion(buildVersion string) string {
	fallback := normalizeBuildVersion(buildVersion)
	exe, err := os.Executable()
	if err != nil {
		return fallback
	}
	dirs := []string{filepath.Dir(exe)}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		if resolvedDir := filepath.Dir(resolved); resolvedDir != dirs[0] {
			dirs = append(dirs, resolvedDir)
		}
	}
	return resolveRuntimeVersionInDirs(dirs, fallback)
}

// resolveRuntimeVersionInDirs checks each directory in order for a valid VERSION
// file and returns the first match. Only directories derived from the executable
// are ever consulted: a VERSION file in the process working directory belongs to
// whatever tree the operator happened to start the binary from, not to the build.
func resolveRuntimeVersionInDirs(dirs []string, fallback string) string {
	for _, dir := range dirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if version, ok := readVersionFile(filepath.Join(dir, versionFileName)); ok {
			return version
		}
	}
	return normalizeBuildVersion(fallback)
}

// readVersionFile parses the first non-empty line of a VERSION file. The file must
// be a regular file within maxVersionFileBytes and its first non-empty line must be
// a valid release tag; anything else is treated as absent so a malformed file can
// never replace the build label with garbage.
func readVersionFile(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxVersionFileBytes {
		return "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) > maxVersionFileBytes {
		return "", false
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	for _, line := range strings.Split(text, "\n") {
		candidate := strings.TrimSpace(line)
		if candidate == "" {
			continue
		}
		if !releaseVersionPattern.MatchString(candidate) {
			return "", false
		}
		return candidate, true
	}
	return "", false
}

// normalizeBuildVersion trims the compile-time label and falls back to "dev" for
// an unstamped local build.
func normalizeBuildVersion(buildVersion string) string {
	if v := strings.TrimSpace(buildVersion); v != "" {
		return v
	}
	return "dev"
}

// formatCLIVersion renders the `version` command output, keeping the build label
// visible whenever the displayed release tag differs from it.
func formatCLIVersion(displayVersion, buildVersion string) string {
	display := strings.TrimSpace(displayVersion)
	if display == "" {
		display = normalizeBuildVersion(buildVersion)
	}
	build := normalizeBuildVersion(buildVersion)
	if display != build {
		return fmt.Sprintf("bohrium-club-auto %s (%s)", display, build)
	}
	return fmt.Sprintf("bohrium-club-auto %s", display)
}
