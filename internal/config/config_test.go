package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDefaultsAndOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
		"max_seconds": 60,
		"replacements": [{"from":"去从","to":"去重"}]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath, true)
	if err != nil {
		t.Fatalf("Load error: %v", err)
	}
	if cfg.APIURL != DefaultAPIURL {
		t.Errorf("APIURL = %q", cfg.APIURL)
	}
	if cfg.MaxSeconds != 60 {
		t.Errorf("MaxSeconds = %d", cfg.MaxSeconds)
	}
	if cfg.RequestTimeout != DefaultTimeoutSec || cfg.MaxAttempts != DefaultMaxAttempts {
		t.Errorf("defaults not applied: %+v", cfg)
	}
	if cfg.ToggleHotkey != DefaultToggleHotkey {
		t.Errorf("ToggleHotkey = %q", cfg.ToggleHotkey)
	}
	if len(cfg.Replacements) != 1 || cfg.Replacements[0].From != "去从" {
		t.Errorf("replacements = %+v", cfg.Replacements)
	}
}

func TestLoadExplicitMissing(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json"), true); err == nil {
		t.Fatal("expected error for explicit missing config")
	}
}

func TestLoadRejectsBadMaxSeconds(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"max_seconds": 121}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfgPath, true); err == nil {
		t.Fatal("expected error for max_seconds > 120")
	}
}

func TestLoadAPIKeyPrecedence(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	if err := os.WriteFile(keyFile, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cliFile := filepath.Join(dir, "cli-key")
	if err := os.WriteFile(cliFile, []byte("cli-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Default()
	cfg.APIKeyFile = keyFile

	t.Setenv("DEEPSEEK_API_KEY", "")
	if got, err := LoadAPIKey(cfg, ""); err != nil || got != "file-key" {
		t.Fatalf("file key: got %q err %v", got, err)
	}
	t.Setenv("DEEPSEEK_API_KEY", "env-key")
	if got, err := LoadAPIKey(cfg, ""); err != nil || got != "env-key" {
		t.Fatalf("env key: got %q err %v", got, err)
	}
	if got, err := LoadAPIKey(cfg, cliFile); err != nil || got != "cli-key" {
		t.Fatalf("cli key: got %q err %v", got, err)
	}
}
