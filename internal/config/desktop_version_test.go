package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"bohrium-club-auto/internal/desktopcompat"
)

func TestDefaultDesktopVersionIsVerifiedDefault(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)

	m, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := m.Get().DesktopVersion; got != desktopcompat.DefaultVersion() {
		t.Fatalf("DesktopVersion = %q, want %q", got, desktopcompat.DefaultVersion())
	}
	if m.DesktopVersionFromEnv() {
		t.Fatal("DesktopVersionFromEnv() = true without BOHRIUM_DESKTOP_VERSION")
	}
	if got := m.Get().EffectiveDesktopVersion(); got != "0.11.0" {
		t.Fatalf("EffectiveDesktopVersion() = %q, want 0.11.0", got)
	}
}

func TestDesktopVersionFromEnvAcceptsVerifiedOnly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	t.Setenv("BOHRIUM_DESKTOP_VERSION", " 0.10.26 ")

	m, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := m.Get().DesktopVersion; got != "0.10.26" {
		t.Fatalf("DesktopVersion = %q, want 0.10.26", got)
	}
	if !m.DesktopVersionFromEnv() {
		t.Fatal("DesktopVersionFromEnv() = false after a verified env override")
	}
}

func TestDesktopVersionFromEnvRejectsUnverified(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	t.Setenv("BOHRIUM_DESKTOP_VERSION", "0.12.0")

	m, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := m.Get().DesktopVersion; got != desktopcompat.DefaultVersion() {
		t.Fatalf("DesktopVersion = %q, want the verified default %q", got, desktopcompat.DefaultVersion())
	}
	if m.DesktopVersionFromEnv() {
		t.Fatal("DesktopVersionFromEnv() = true for a rejected version")
	}
}

func TestDesktopVersionFromFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"desktopVersion":"0.10.26"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	m, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := m.Get().DesktopVersion; got != "0.10.26" {
		t.Fatalf("DesktopVersion = %q, want 0.10.26", got)
	}
}

func TestHandEditedUnverifiedDesktopVersionFallsBack(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"desktopVersion":"0.12.0"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	m, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := m.Get().DesktopVersion; got != desktopcompat.DefaultVersion() {
		t.Fatalf("DesktopVersion = %q, want the verified default %q", got, desktopcompat.DefaultVersion())
	}
}

func TestUpdatePersistsDesktopVersion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BOHRIUM_DATA_DIR", dir)

	m, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := m.Update(func(c *Config) error {
		c.DesktopVersion = "0.10.26"
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var persisted map[string]any
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if persisted["desktopVersion"] != "0.10.26" {
		t.Fatalf("persisted desktopVersion = %v", persisted["desktopVersion"])
	}

	reloaded, err := Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.Get().DesktopVersion; got != "0.10.26" {
		t.Fatalf("reloaded DesktopVersion = %q", got)
	}
}

func TestEffectiveDesktopVersionResolvesUnknown(t *testing.T) {
	if got := (Config{DesktopVersion: "0.12.0"}).EffectiveDesktopVersion(); got != desktopcompat.DefaultVersion() {
		t.Fatalf("EffectiveDesktopVersion(unverified) = %q", got)
	}
	if got := (Config{}).EffectiveDesktopVersion(); got != desktopcompat.DefaultVersion() {
		t.Fatalf("EffectiveDesktopVersion(empty) = %q", got)
	}
	if got := (Config{DesktopVersion: "0.10.26"}).EffectiveDesktopVersion(); got != "0.10.26" {
		t.Fatalf("EffectiveDesktopVersion(0.10.26) = %q", got)
	}
}
