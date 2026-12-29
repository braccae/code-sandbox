package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/workspace"
)

func TestSandboxBuildAndFailClosed(t *testing.T) {
	tmp := t.TempDir()
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		BwrapPath:      "/nonexistent/bwrap",
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {
				Runtime:         config.RuntimeHost,
				AllowedCommands: []string{"echo", "git"},
			},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}

	ws := &workspace.Metadata{
		Name:    "ws1",
		Profile: "default",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws1", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws1", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws1", "tmp"),
	}
	prof := cfg.Profiles["default"]

	// Fail closed when bwrap binary is missing.
	if _, err := BuildCommand(cfg, ws, prof, CommandRequest{Command: "echo hi"}); err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("expected fail-closed error when bwrap missing, got %v", err)
	}

	// Disallowed command rejected before spawning.
	if _, err := ValidateCommandRequest(CommandRequest{Command: "curl https://example.com"}, prof); err == nil {
		t.Fatal("expected allowed_commands rejection for curl")
	}

	// Blocked env vars rejected.
	for _, badKey := range []string{"LD_PRELOAD", "LD_LIBRARY_PATH", "PATH", "HOME", "BASH_ENV", "UV_CACHE_DIR"} {
		_, err := ValidateCommandRequest(CommandRequest{
			Command: "echo hi",
			Env:     map[string]string{badKey: "evil"},
		}, prof)
		if err == nil {
			t.Fatalf("expected env key %q to be rejected", badKey)
		}
	}

	// Valid bwrap command construction (using /bin/true as dummy executable path for unit test).
	cfg.BwrapPath = "/bin/true"
	spec, err := BuildCommand(cfg, ws, prof, CommandRequest{
		Argv: []string{"echo", "hello"},
		Env:  map[string]string{"FOO": "bar"},
	})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if len(spec.Env) != 0 {
		t.Fatalf("expected empty parent env for bwrap, got %v", spec.Env)
	}
	for _, requiredFlag := range []string{"--unshare-pid", "--new-session", "--die-with-parent", "--clearenv", "--proc", "--dev"} {
		if !slices.Contains(spec.Args, requiredFlag) {
			t.Fatalf("missing required bwrap flag %q in %v", requiredFlag, spec.Args)
		}
	}
	if slices.Contains(spec.Args, "--unshare-net") {
		t.Fatalf("bwrap must inherit host network, found --unshare-net")
	}
}

func TestBwrapSharedHome(t *testing.T) {
	tmp := t.TempDir()
	sharedHome := filepath.Join(tmp, "shared-home")
	if err := os.MkdirAll(sharedHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		SharedHomeDir:  sharedHome,
		BwrapPath:      "/bin/true",
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	ws := &workspace.Metadata{
		Name:    "ws1",
		Profile: "default",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws1", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws1", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws1", "tmp"),
	}
	spec, err := BuildCommand(cfg, ws, cfg.Profiles["default"], CommandRequest{Command: "true"})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	found := false
	for i := 0; i+2 < len(spec.Args); i++ {
		if spec.Args[i] == "--bind" && spec.Args[i+1] == sharedHome && spec.Args[i+2] == "/home/sandbox" {
			found = true
		}
		if spec.Args[i] == "--bind" && spec.Args[i+1] == ws.HomeDir {
			t.Fatalf("per-workspace home must not be bound when shared_home_dir is set: %v", spec.Args)
		}
	}
	if !found {
		t.Fatalf("expected shared home bind %q -> /home/sandbox, args=%v", sharedHome, spec.Args)
	}
}

func TestBwrapSharedRWPath(t *testing.T) {
	tmp := t.TempDir()
	shared := filepath.Join(tmp, "nix")
	if err := os.MkdirAll(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		BwrapPath:      "/bin/true",
		RWSystemPaths:  []string{shared, filepath.Join(tmp, "missing-rw")},
		DefaultProfile: "default",
		Profiles: map[string]config.ProfileConfig{
			"default": {Runtime: config.RuntimeHost},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	ws := &workspace.Metadata{
		Name:    "ws1",
		Profile: "default",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws1", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws1", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws1", "tmp"),
	}
	spec, err := BuildCommand(cfg, ws, cfg.Profiles["default"], CommandRequest{Command: "true"})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	idx := slices.Index(spec.Args, "--bind")
	if idx < 0 || idx+2 >= len(spec.Args) || spec.Args[idx+1] != shared || spec.Args[idx+2] != shared {
		t.Fatalf("expected RW bind for %q, args=%v", shared, spec.Args)
	}
	for i := 0; i+2 < len(spec.Args); i++ {
		if spec.Args[i] == "--bind" && spec.Args[i+1] == filepath.Join(tmp, "missing-rw") {
			t.Fatalf("missing rw path must not be bound: %v", spec.Args)
		}
	}
	if slices.Contains(spec.Args, "--ro-bind") {
		for i := 0; i+2 < len(spec.Args); i++ {
			if spec.Args[i] == "--ro-bind" && spec.Args[i+1] == shared {
				t.Fatalf("rw path must not be read-only bound: %v", spec.Args)
			}
		}
	}
}

func TestPodmanBuilderNoPrivileged(t *testing.T) {
	tmp := t.TempDir()
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		PodmanPath:     "/bin/true",
		EnablePodman:   true,
		DefaultProfile: "ctr",
		Profiles: map[string]config.ProfileConfig{
			"ctr": {
				Runtime:      config.RuntimePodman,
				Image:        "docker.io/library/ubuntu:24.04",
				SharedCaches: []string{"uv"},
			},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}
	ws := &workspace.Metadata{
		Name:    "ws1",
		Profile: "ctr",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws1", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws1", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws1", "tmp"),
	}

	spec, err := BuildCommand(cfg, ws, cfg.Profiles["ctr"], CommandRequest{Command: "id"})
	if err != nil {
		t.Fatalf("BuildCommand(podman): %v", err)
	}
	if slices.Contains(spec.Args, "--privileged") {
		t.Fatalf("podman must never pass --privileged")
	}
	if slices.Contains(spec.Args, "--cap-drop=ALL") {
		t.Fatalf("podman must retain namespaced root capabilities for package managers: %v", spec.Args)
	}
	if !slices.Contains(spec.Args, "--security-opt=no-new-privileges") {
		t.Fatalf("missing podman no-new-privileges flag: %v", spec.Args)
	}
	if !slices.Contains(spec.Args, "docker.io/library/ubuntu:24.04") {
		t.Fatalf("missing pinned image in args: %v", spec.Args)
	}
}

func TestSecretEnvKeysNeverInArgsOrSpecEnv(t *testing.T) {
	tmp := t.TempDir()
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		BwrapPath:      "/bin/true",
		PodmanPath:     "/bin/true",
		EnablePodman:   true,
		DefaultProfile: "host",
		OpenBao: &config.OpenBaoConfig{
			Enabled:      true,
			Address:      "https://openbao.internal:8200",
			RoleIDFile:   filepath.Join(tmp, "openbao", "role_id"),
			SecretIDFile: filepath.Join(tmp, "openbao", "secret_id"),
		},
		Profiles: map[string]config.ProfileConfig{
			"host": {
				Runtime: config.RuntimeHost,
				SecretBindings: []config.SecretBinding{
					{Env: "DB_PASS", Kind: config.SecretKindDatabase, Role: "ro", Field: "password"},
				},
			},
			"ctr": {
				Runtime: config.RuntimePodman,
				Image:   "docker.io/library/ubuntu:24.04",
				SecretBindings: []config.SecretBinding{
					{Env: "DB_PASS", Kind: config.SecretKindDatabase, Role: "ro", Field: "password"},
				},
			},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}

	// Caller env cannot collide with profile secret_bindings.
	if _, err := ValidateCommandRequest(CommandRequest{
		Command: "echo hi",
		Env:     map[string]string{"DB_PASS": "spoofed"},
	}, cfg.Profiles["host"]); err == nil || !strings.Contains(err.Error(), "reserved by profile secret_bindings") {
		t.Fatalf("expected collision error, got %v", err)
	}

	wsHost := &workspace.Metadata{
		Name:    "ws1",
		Profile: "host",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws1", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws1", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws1", "tmp"),
	}
	bwrapSpec, err := BuildCommand(cfg, wsHost, cfg.Profiles["host"], CommandRequest{
		Command:       "echo ok",
		SecretEnvKeys: []string{"DB_PASS"},
	})
	if err != nil {
		t.Fatalf("BuildCommand(bwrap): %v", err)
	}
	if slices.Contains(bwrapSpec.Args, "--clearenv") {
		t.Fatal("bwrap must omit --clearenv when secrets are passed via scrubbed cmd.Env")
	}
	if slices.Contains(bwrapSpec.Args, "DB_PASS") {
		t.Fatalf("bwrap args must not contain secret env key/value: %v", bwrapSpec.Args)
	}
	if len(bwrapSpec.Env) != 0 {
		t.Fatalf("bwrap spec.Env must stay empty (secrets injected only in memory): %v", bwrapSpec.Env)
	}

	wsCtr := &workspace.Metadata{
		Name:    "ws2",
		Profile: "ctr",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws2", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws2", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws2", "tmp"),
	}
	podmanSpec, err := BuildCommand(cfg, wsCtr, cfg.Profiles["ctr"], CommandRequest{
		Command:       "echo ok",
		SecretEnvKeys: []string{"DB_PASS"},
	})
	if err != nil {
		t.Fatalf("BuildCommand(podman): %v", err)
	}
	foundNameOnly := false
	for i := 0; i < len(podmanSpec.Args)-1; i++ {
		if podmanSpec.Args[i] == "--env" && podmanSpec.Args[i+1] == "DB_PASS" {
			foundNameOnly = true
		}
		if strings.HasPrefix(podmanSpec.Args[i], "DB_PASS=") {
			t.Fatalf("podman args must not include secret value: %v", podmanSpec.Args)
		}
	}
	if !foundNameOnly {
		t.Fatalf("expected podman --env DB_PASS (name only), got %v", podmanSpec.Args)
	}
}

func TestBuildLSPCommandSecurity(t *testing.T) {
	tmp := t.TempDir()
	cfg := &config.Config{
		ListenAddr:     "127.0.0.1:8787",
		TokenFile:      filepath.Join(tmp, "state", "token"),
		StateDir:       filepath.Join(tmp, "state"),
		WorkspacesDir:  filepath.Join(tmp, "workspaces"),
		CacheDir:       filepath.Join(tmp, "cache"),
		BwrapPath:      "/nonexistent/bwrap",
		PodmanPath:     "/bin/true",
		EnablePodman:   true,
		DefaultProfile: "host",
		OpenBao: &config.OpenBaoConfig{
			Enabled:      true,
			Address:      "https://openbao.internal:8200",
			RoleIDFile:   filepath.Join(tmp, "openbao", "role_id"),
			SecretIDFile: filepath.Join(tmp, "openbao", "secret_id"),
		},
		Profiles: map[string]config.ProfileConfig{
			"host": {
				Runtime:         config.RuntimeHost,
				AllowedCommands: []string{"git"}, // LSP must not be blocked by user command allowlist
				ExtraEnv: map[string]string{
					"SAFE_FLAG": "1",
					"DB_PASS":   "should-be-filtered",
				},
				SecretBindings: []config.SecretBinding{
					{Env: "DB_PASS", Kind: config.SecretKindDatabase, Role: "ro", Field: "password"},
				},
			},
			"ctr": {
				Runtime: config.RuntimePodman,
				Image:   "docker.io/library/ubuntu:24.04",
			},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}

	wsHost := &workspace.Metadata{
		Name:    "ws1",
		Profile: "host",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws1", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws1", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws1", "tmp"),
	}
	wsPodman := &workspace.Metadata{
		Name:    "ws2",
		Profile: "ctr",
		WorkDir: filepath.Join(cfg.WorkspacesDir, "ws2", "work"),
		HomeDir: filepath.Join(cfg.WorkspacesDir, "ws2", "home"),
		TmpDir:  filepath.Join(cfg.WorkspacesDir, "ws2", "tmp"),
	}

	// 1. Podman runtime must return a clear unsupported error.
	if _, err := BuildLSPCommand(cfg, wsPodman, cfg.Profiles["ctr"], []string{"/bin/true"}); err == nil || !strings.Contains(err.Error(), "host-runtime") {
		t.Fatalf("expected host-runtime unsupported error for podman, got %v", err)
	}

	// 2. Missing bwrap must fail closed.
	if _, err := BuildLSPCommand(cfg, wsHost, cfg.Profiles["host"], []string{"/bin/true"}); err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("expected fail-closed error when bwrap missing, got %v", err)
	}

	// 3. Missing LSP binary must fail closed.
	cfg.BwrapPath = "/bin/true"
	if _, err := BuildLSPCommand(cfg, wsHost, cfg.Profiles["host"], []string{"nonexistent-lsp-server-xyz", "--stdio"}); err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("expected fail-closed error when LSP command missing, got %v", err)
	}

	// 4. Valid bwrap LSP command construction and isolation checks.
	spec, err := BuildLSPCommand(cfg, wsHost, cfg.Profiles["host"], []string{"/bin/true", "--stdio"})
	if err != nil {
		t.Fatalf("BuildLSPCommand: %v", err)
	}
	if len(spec.Env) != 0 {
		t.Fatalf("expected empty parent env, got %v", spec.Env)
	}
	for _, flag := range []string{"--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session", "--die-with-parent", "--clearenv", "--proc", "--dev"} {
		if !slices.Contains(spec.Args, flag) {
			t.Fatalf("missing required bwrap flag %q in %v", flag, spec.Args)
		}
	}
	// Verify private tmpfs /tmp and /home/sandbox and workspace bind.
	hasPrivateTmp := false
	hasPrivateHome := false
	hasWorkspaceBind := false
	for i := 0; i < len(spec.Args)-1; i++ {
		if spec.Args[i] == "--tmpfs" && spec.Args[i+1] == "/tmp" {
			hasPrivateTmp = true
		}
		if spec.Args[i] == "--tmpfs" && spec.Args[i+1] == "/home/sandbox" {
			hasPrivateHome = true
		}
		if i+2 < len(spec.Args) && spec.Args[i] == "--bind" && spec.Args[i+1] == wsHost.WorkDir && spec.Args[i+2] == "/workspace" {
			hasWorkspaceBind = true
		}
	}
	if !hasPrivateTmp || !hasPrivateHome || !hasWorkspaceBind {
		t.Fatalf("missing expected mounts (tmp=%v home=%v ws=%v) in %v", hasPrivateTmp, hasPrivateHome, hasWorkspaceBind, spec.Args)
	}

	// Verify no state_dir, token_file, openbao creds, workspace home/tmp, or secret bindings appear in args.
	joined := strings.Join(spec.Args, " ")
	for _, forbidden := range []string{cfg.StateDir, cfg.TokenFile, cfg.OpenBao.RoleIDFile, cfg.OpenBao.SecretIDFile, wsHost.HomeDir, wsHost.TmpDir, "DB_PASS"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("LSP bwrap args must not contain %q: %v", forbidden, spec.Args)
		}
	}
	if !slices.Contains(spec.Args, "SAFE_FLAG") {
		t.Fatalf("expected non-secret ExtraEnv SAFE_FLAG in args: %v", spec.Args)
	}
}
