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

func TestConfigSharedHomeDir(t *testing.T) {
	tmp := t.TempDir()
	cfg := validBaseConfig(tmp)
	cfg.SharedHomeDir = filepath.Join(tmp, "home")
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatalf("valid shared_home_dir rejected: %v", err)
	}
	if got := cfg.SandboxHomeFor("/workspace/home"); got != cfg.SharedHomeDir {
		t.Fatalf("SandboxHomeFor = %q, want %q", got, cfg.SharedHomeDir)
	}

	cfg2 := validBaseConfig(tmp)
	cfg2.SharedHomeDir = cfg2.StateDir
	if err := cfg2.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "shared_home_dir") {
		t.Fatalf("expected shared_home_dir overlap error, got %v", err)
	}

	cfg3 := validBaseConfig(tmp)
	if got := cfg3.SandboxHomeFor("/workspace/home"); got != "/workspace/home" {
		t.Fatalf("without shared home, SandboxHomeFor = %q", got)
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

	t.Run("allows shared Nix rw path but rejects state and ro overlaps", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.RWSystemPaths = []string{"/nix"}
		if err := cfg.ApplyDefaultsAndValidate(); err != nil {
			t.Fatalf("expected /nix to be allowed: %v", err)
		}

		cfg2 := validBaseConfig(tmp)
		cfg2.RWSystemPaths = []string{cfg2.StateDir}
		if err := cfg2.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "overlaps state_dir") {
			t.Fatalf("expected rw path state overlap error, got %v", err)
		}

		cfg3 := validBaseConfig(tmp)
		cfg3.RWSystemPaths = []string{"/usr"}
		if err := cfg3.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "read-only path") {
			t.Fatalf("expected rw path read-only overlap error, got %v", err)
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

func validOpenBaoConfig(tmp string) *Config {
	cfg := validBaseConfig(tmp)
	obDir := filepath.Join(tmp, "openbao")
	cfg.OpenBao = &OpenBaoConfig{
		Enabled:      true,
		Address:      "https://openbao.internal:8200",
		CACert:       filepath.Join(tmp, "etc", "openbao-ca.crt"),
		RoleIDFile:   filepath.Join(obDir, "role_id"),
		SecretIDFile: filepath.Join(obDir, "secret_id"),
	}
	return cfg
}

func TestOpenBaoConfigValidation(t *testing.T) {
	tmp := t.TempDir()

	t.Run("valid openbao defaults and bindings", func(t *testing.T) {
		cfg := validOpenBaoConfig(tmp)
		opt := false
		cfg.Profiles["default"] = ProfileConfig{
			Runtime: RuntimeHost,
			SecretBindings: []SecretBinding{
				{Env: "API_KEY", Kind: SecretKindKV, Path: "app/prod", Field: "api_key"},
				{Env: "DB_USER", Kind: SecretKindDatabase, Role: "readonly", Field: "username"},
				{Env: "DB_PASS", Kind: SecretKindDatabase, Role: "readonly", Field: "password"},
				{Env: "BAO_TOKEN", Kind: SecretKindToken, TokenRole: "sandbox-job", TTLSeconds: 120, Required: &opt},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.OpenBao.AppRoleMount != DefaultOpenBaoAppRoleMount {
			t.Fatalf("expected default approle_mount, got %q", cfg.OpenBao.AppRoleMount)
		}
		if cfg.OpenBao.MaxLeaseSeconds != DefaultOpenBaoMaxLeaseSec {
			t.Fatalf("expected default max_lease_seconds, got %d", cfg.OpenBao.MaxLeaseSeconds)
		}
		if cfg.OpenBao.DefaultTokenTTLSeconds != DefaultOpenBaoTokenTTLSec {
			t.Fatalf("expected default_token_ttl_seconds=%d, got %d", DefaultOpenBaoTokenTTLSec, cfg.OpenBao.DefaultTokenTTLSeconds)
		}
		prof := cfg.Profiles["default"]
		if prof.SecretBindings[0].Mount != DefaultOpenBaoKVMount {
			t.Fatalf("expected default kv mount, got %q", prof.SecretBindings[0].Mount)
		}
		if prof.SecretBindings[1].Mount != DefaultOpenBaoDBMount {
			t.Fatalf("expected default db mount, got %q", prof.SecretBindings[1].Mount)
		}
	})

	t.Run("rejects non-https openbao address", func(t *testing.T) {
		cfg := validOpenBaoConfig(tmp)
		cfg.OpenBao.Address = "http://openbao.internal:8200"
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "https://") {
			t.Fatalf("expected https error, got %v", err)
		}
	})

	t.Run("rejects secret_bindings when openbao disabled", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.Profiles["default"] = ProfileConfig{
			Runtime: RuntimeHost,
			SecretBindings: []SecretBinding{
				{Env: "API_KEY", Kind: SecretKindKV, Path: "app/prod", Field: "api_key"},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "openbao is not enabled") {
			t.Fatalf("expected openbao disabled error, got %v", err)
		}
	})

	t.Run("rejects blocked env vars in secret_bindings", func(t *testing.T) {
		for _, env := range []string{"PATH", "HOME", "TMPDIR", "LD_PRELOAD", "LD_LIBRARY_PATH", "BASH_ENV"} {
			cfg := validOpenBaoConfig(tmp)
			cfg.Profiles["default"] = ProfileConfig{
				Runtime: RuntimeHost,
				SecretBindings: []SecretBinding{
					{Env: env, Kind: SecretKindKV, Path: "app/prod", Field: "k"},
				},
			}
			if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "not permitted") {
				t.Fatalf("expected blocked env error for %q, got %v", env, err)
			}
		}
	})

	t.Run("rejects duplicate env vars in secret_bindings", func(t *testing.T) {
		cfg := validOpenBaoConfig(tmp)
		cfg.Profiles["default"] = ProfileConfig{
			Runtime: RuntimeHost,
			SecretBindings: []SecretBinding{
				{Env: "DUP_KEY", Kind: SecretKindKV, Path: "app/a", Field: "k"},
				{Env: "DUP_KEY", Kind: SecretKindKV, Path: "app/b", Field: "k"},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "duplicate env") {
			t.Fatalf("expected duplicate env error, got %v", err)
		}
	})

	t.Run("rejects token ttl exceeding max_lease_seconds", func(t *testing.T) {
		cfg := validOpenBaoConfig(tmp)
		cfg.OpenBao.MaxLeaseSeconds = 120
		cfg.Profiles["default"] = ProfileConfig{
			Runtime: RuntimeHost,
			SecretBindings: []SecretBinding{
				{Env: "BAO_TOKEN", Kind: SecretKindToken, TokenRole: "job", TTLSeconds: 300},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "exceeds openbao.max_lease_seconds") {
			t.Fatalf("expected max_lease_seconds error, got %v", err)
		}
	})

	t.Run("rejects ro bind path overlapping openbao credential files", func(t *testing.T) {
		cfg := validOpenBaoConfig(tmp)
		cfg.ROSystemPaths = []string{"/usr", filepath.Dir(cfg.OpenBao.SecretIDFile)}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "openbao.") {
			t.Fatalf("expected openbao credential overlap error, got %v", err)
		}
	})

	t.Run("rejects invalid database field and mixed binding fields", func(t *testing.T) {
		cfg := validOpenBaoConfig(tmp)
		cfg.Profiles["default"] = ProfileConfig{
			Runtime: RuntimeHost,
			SecretBindings: []SecretBinding{
				{Env: "DB_HOST", Kind: SecretKindDatabase, Role: "ro", Field: "host"},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "database field") {
			t.Fatalf("expected database field error, got %v", err)
		}
	})

	t.Run("deploy config.example.json is valid", func(t *testing.T) {
		cfg, err := Load(filepath.Join("..", "..", "deploy", "config.example.json"))
		if err != nil {
			t.Fatalf("Load(config.example.json): %v", err)
		}
		if cfg.OpenBao == nil || cfg.OpenBao.Enabled {
			t.Fatalf("expected openbao section present and disabled by default, got %+v", cfg.OpenBao)
		}
		if cfg.LSP == nil || cfg.LSP.Enabled {
			t.Fatalf("expected lsp section present and disabled by default, got %+v", cfg.LSP)
		}
	})
}

func TestLSPConfigValidation(t *testing.T) {
	tmp := t.TempDir()

	t.Run("valid lsp defaults", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.LSP = &LSPConfig{Enabled: true}
		if err := cfg.ApplyDefaultsAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.LSP.IdleTimeoutSeconds != DefaultLSPIdleTimeoutSec {
			t.Fatalf("expected idle_timeout_seconds=%d, got %d", DefaultLSPIdleTimeoutSec, cfg.LSP.IdleTimeoutSeconds)
		}
		if cfg.LSP.MaxSessions != DefaultLSPMaxSessions {
			t.Fatalf("expected max_sessions=%d, got %d", DefaultLSPMaxSessions, cfg.LSP.MaxSessions)
		}
		if cfg.LSP.RequestTimeoutSeconds != DefaultLSPRequestTimeoutSec {
			t.Fatalf("expected request_timeout_seconds=%d, got %d", DefaultLSPRequestTimeoutSec, cfg.LSP.RequestTimeoutSeconds)
		}
	})

	t.Run("valid custom server and builtin override", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.LSP = &LSPConfig{
			Enabled:               true,
			IdleTimeoutSeconds:    120,
			MaxSessions:           6,
			RequestTimeoutSeconds: 10,
			Servers: map[string]LSPServerConfig{
				"python": {Command: []string{"pyright-langserver", "--stdio"}},
				"bash":   {Disabled: true},
				"go":     {Command: []string{"gopls"}, Extensions: []string{".go"}},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects negative or excessive limits", func(t *testing.T) {
		cases := []struct {
			name string
			lsp  *LSPConfig
		}{
			{"neg idle", &LSPConfig{Enabled: true, IdleTimeoutSeconds: -1}},
			{"too high idle", &LSPConfig{Enabled: true, IdleTimeoutSeconds: MaxLSPIdleTimeoutSec + 1}},
			{"neg sessions", &LSPConfig{Enabled: true, MaxSessions: -1}},
			{"too high sessions", &LSPConfig{Enabled: true, MaxSessions: MaxLSPMaxSessions + 1}},
			{"neg req timeout", &LSPConfig{Enabled: true, RequestTimeoutSeconds: -1}},
			{"too high req timeout", &LSPConfig{Enabled: true, RequestTimeoutSeconds: MaxLSPRequestTimeoutSec + 1}},
		}
		for _, tc := range cases {
			cfg := validBaseConfig(tmp)
			cfg.LSP = tc.lsp
			if err := cfg.ApplyDefaultsAndValidate(); err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
		}
	})

	t.Run("rejects custom server missing command or extensions", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.LSP = &LSPConfig{
			Enabled: true,
			Servers: map[string]LSPServerConfig{
				"rust": {Extensions: []string{".rs"}},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "command is required") {
			t.Fatalf("expected command required error, got %v", err)
		}

		cfg2 := validBaseConfig(tmp)
		cfg2.LSP = &LSPConfig{
			Enabled: true,
			Servers: map[string]LSPServerConfig{
				"rust": {Command: []string{"rust-analyzer"}},
			},
		}
		if err := cfg2.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "extensions are required") {
			t.Fatalf("expected extensions required error, got %v", err)
		}
	})

	t.Run("rejects invalid extension and duplicate extension", func(t *testing.T) {
		cfg := validBaseConfig(tmp)
		cfg.LSP = &LSPConfig{
			Enabled: true,
			Servers: map[string]LSPServerConfig{
				"rust": {Command: []string{"rust-analyzer"}, Extensions: []string{"rs"}},
			},
		}
		if err := cfg.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "invalid file extension") {
			t.Fatalf("expected invalid extension error, got %v", err)
		}

		cfg2 := validBaseConfig(tmp)
		cfg2.LSP = &LSPConfig{
			Enabled: true,
			Servers: map[string]LSPServerConfig{
				"custompy": {Command: []string{"pylsp"}, Extensions: []string{".py"}},
			},
		}
		if err := cfg2.ApplyDefaultsAndValidate(); err == nil || !strings.Contains(err.Error(), "mapped to multiple") {
			t.Fatalf("expected duplicate extension error, got %v", err)
		}
	})
}
