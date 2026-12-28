package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validBaseConfig(tmp string) *Config {
	return &Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		DefaultProfile: "default",
		Profiles: map[string]ProfileConfig{
			"default": {
				Runtime:      RuntimeHost,
				SharedCaches: []string{"uv", "pnpm"},
			},
		},
	}
}

func TestConfigValidation(t *testing.T) {
	tmp := t.TempDir()

	t.Run("valid defaults", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		if err := cfg.ApplyDefaultsAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.MaxJobWaitSeconds != HardMaxJobWaitSec {
			t.Fatalf("expected max_job_wait_seconds=%d, got %d", HardMaxJobWaitSec, cfg.MaxJobWaitSeconds)
		}
		if cfg.BwrapPath != DefaultBwrapPath {
			t.Fatalf("expected default bwrap_path=%s, got %s", DefaultBwrapPath, cfg.BwrapPath)
		}
	})

	t.Run("rejects non-loopback by default", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.ListenAddr = "0.0.0.0:8787"
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "not loopback") {
			t.Fatalf("expected non-loopback error, got %v", err)
		}
	})

	t.Run("rejects overlapping state and workspaces", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.WorkspacesDir = filepath.Join(cfg.StateDir, "ws")
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected overlap error, got %v", err)
		}
	})

	t.Run("rejects token inside workspaces", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.TokenFile = filepath.Join(cfg.WorkspacesDir, "token")
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "token_file") {
			t.Fatalf("expected token_file error, got %v", err)
		}
	})

	t.Run("rejects podman profile when enable_podman is false", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.Profiles["ctr"] = ProfileConfig{
			Runtime: RuntimePodman,
			Image:   "docker.io/library/ubuntu:24.04",
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "enable_podman") {
			t.Fatalf("expected enable_podman error, got %v", err)
		}
	})

	t.Run("clamps max_job_wait_seconds to 20", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.MaxJobWaitSeconds = 99
		if err := cfg.ApplyDefaultsAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.MaxJobWaitSeconds != HardMaxJobWaitSec {
			t.Fatalf("expected clamped 20, got %d", cfg.MaxJobWaitSeconds)
		}
	})

	t.Run("rejects unknown JSON fields", func(t *testing.T) {
		p := filepath.Join(tmp, "bad.json")
		if err := os.WriteFile(p, []byte(`{"unknown_field": true}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Fatal("expected error for unknown JSON field")
		}
	})

	t.Run("rejects ro_system_paths overlapping state_dir", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.ROSystemPaths = []string{"/usr", cfg.StateDir}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "overlaps state_dir") {
			t.Fatalf("expected state_dir overlap error, got %v", err)
		}
	})
}
