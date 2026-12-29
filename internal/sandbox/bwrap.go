package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/workspace"
)

// CommandRequest describes a command to run inside a workspace sandbox.
type CommandRequest struct {
	Command       string            `json:"command,omitempty"` // Shell command string (run via /bin/sh -c)
	Argv          []string          `json:"argv,omitempty"`    // Direct argv (alternative to Command)
	Workdir       string            `json:"workdir,omitempty"` // Relative subdir inside /workspace (optional)
	Env           map[string]string `json:"env,omitempty"`     // Optional user env vars (filtered)
	SecretEnvKeys []string          `json:"-"`                 // Ephemeral secret env var names (values never placed in args or spec.json)
}

// CommandSpec is the concrete executable + argv + env built by a sandbox runtime.
type CommandSpec struct {
	Path string   `json:"path"`
	Args []string `json:"args"`
	Env  []string `json:"env"`
}

// ValidateCommandRequest checks command/argv, workdir, allowed_commands, and env keys.
func ValidateCommandRequest(req CommandRequest, prof config.ProfileConfig) (string, error) {
	hasCmd := strings.TrimSpace(req.Command) != ""
	hasArgv := len(req.Argv) > 0
	if hasCmd == hasArgv {
		return "", errors.New("provide exactly one of command or argv")
	}
	if hasArgv && strings.TrimSpace(req.Argv[0]) == "" {
		return "", errors.New("argv[0] must not be empty")
	}

	if len(prof.AllowedCommands) > 0 {
		var bin string
		if hasArgv {
			bin = filepath.Base(req.Argv[0])
		} else {
			fields := strings.Fields(req.Command)
			if len(fields) == 0 {
				return "", errors.New("command is empty")
			}
			bin = filepath.Base(fields[0])
		}
		allowed := false
		for _, a := range prof.AllowedCommands {
			if a == bin {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", fmt.Errorf("command %q is not in profile allowed_commands", bin)
		}
	}

	relWorkdir := "."
	if req.Workdir != "" {
		clean, err := workspace.CleanRelPath(req.Workdir, true)
		if err != nil {
			return "", fmt.Errorf("invalid workdir: %w", err)
		}
		relWorkdir = clean
	}

	reservedSecrets := make(map[string]bool, len(prof.SecretBindings))
	for _, b := range prof.SecretBindings {
		reservedSecrets[b.Env] = true
	}

	for k := range req.Env {
		if err := config.ValidateEnvKey(k); err != nil {
			return "", err
		}
		if reservedSecrets[k] {
			return "", fmt.Errorf("env variable %q is reserved by profile secret_bindings", k)
		}
	}

	for _, k := range req.SecretEnvKeys {
		if err := config.ValidateEnvKey(k); err != nil {
			return "", err
		}
	}

	return relWorkdir, nil
}

// BuildCommand constructs the sandboxed CommandSpec for the workspace's configured runtime.
// It always fails closed if the sandbox runtime binary is missing or invalid.
func BuildCommand(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, req CommandRequest) (*CommandSpec, error) {
	relWorkdir, err := ValidateCommandRequest(req, prof)
	if err != nil {
		return nil, err
	}

	switch prof.Runtime {
	case "", config.RuntimeHost:
		return buildBwrapCommand(cfg, ws, prof, req, relWorkdir)
	case config.RuntimePodman:
		return buildPodmanCommand(cfg, ws, prof, req, relWorkdir)
	default:
		return nil, fmt.Errorf("unsupported runtime %q", prof.Runtime)
	}
}

func buildBwrapCommand(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, req CommandRequest, relWorkdir string) (*CommandSpec, error) {
	// Fail closed: bwrap binary must exist and be executable.
	if err := checkExecutable(cfg.BwrapPath); err != nil {
		return nil, fmt.Errorf("sandbox unavailable (fail-closed): %w", err)
	}

	args := []string{
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--hostname", "sandbox",
		"--new-session",
		"--die-with-parent",
	}
	// When no ephemeral secrets are injected, pass --clearenv as defense in depth.
	// When secrets are injected, the supervisor passes ONLY the ephemeral secret
	// KEY=VALUE pairs in bwrap's exec.Cmd.Env (no parent env), so omitting --clearenv
	// lets bwrap forward them without placing secret values on the command line.
	if len(req.SecretEnvKeys) == 0 {
		args = append(args, "--clearenv")
	}
	args = append(args,
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/dev/shm",
	)

	// Bind curated read-only host system paths (only those that exist on host).
	seenRO := make(map[string]bool)
	addRO := func(hostPath string) {
		clean := filepath.Clean(hostPath)
		if seenRO[clean] {
			return
		}
		info, err := os.Lstat(clean)
		if err != nil {
			return
		}
		seenRO[clean] = true
		if info.Mode()&os.ModeSymlink != 0 {
			// Resolve symlink target for /bin -> usr/bin etc.
			if target, err := os.Readlink(clean); err == nil {
				// If it's a relative symlink (like usr/bin), preserve it as a symlink inside bwrap;
				// otherwise bind-mount the resolved target.
				if !filepath.IsAbs(target) {
					args = append(args, "--symlink", target, clean)
					return
				}
			}
		}
		args = append(args, "--ro-bind", clean, clean)
	}

	for _, p := range cfg.ROSystemPaths {
		addRO(p)
	}
	for _, p := range prof.ExtraROPaths {
		addRO(p)
	}
	for _, p := range cfg.ROEtcFiles {
		addRO(p)
	}

	// Admin-selected read-write host paths (for example /nix for the shared
	// Nix store and daemon socket). Missing paths are skipped so the same
	// profile config works on hosts that do not ship the feature.
	seenRW := make(map[string]bool)
	for _, p := range cfg.RWSystemPaths {
		clean := filepath.Clean(p)
		if seenRW[clean] || clean == "" || clean == "/" {
			continue
		}
		if _, err := os.Lstat(clean); err != nil {
			continue
		}
		seenRW[clean] = true
		args = append(args, "--bind", clean, clean)
	}

	// Bind directories RW: workspace root, HOME (the shared sandbox user home
	// when configured, otherwise the workspace-private runtime HOME), and TMP.
	homeDir := cfg.SandboxHomeFor(ws.HomeDir)
	args = append(args,
		"--bind", ws.WorkDir, "/workspace",
		"--bind", homeDir, "/home/sandbox",
		"--bind", ws.TmpDir, "/tmp",
	)

	// Collect curated environment variables.
	envMap := map[string]string{
		"PATH":    prof.PathEnv,
		"HOME":    "/home/sandbox",
		"TMPDIR":  "/tmp",
		"TEMP":    "/tmp",
		"TMP":     "/tmp",
		"USER":    "sandbox",
		"LOGNAME": "sandbox",
		"LANG":    "C.UTF-8",
		"LC_ALL":  "C.UTF-8",
		"TERM":    "dumb",
	}

	// Bind profile-enabled shared caches RW.
	for _, cacheName := range prof.SharedCaches {
		sc, ok := cfg.SharedCaches[cacheName]
		if !ok {
			continue
		}
		hostCache := filepath.Join(cfg.CacheDir, sc.Subdir)
		args = append(args, "--bind", hostCache, sc.MountPath)
		if sc.EnvVar != "" {
			envMap[sc.EnvVar] = sc.MountPath
		}
	}

	for k, v := range prof.ExtraEnv {
		envMap[k] = v
	}
	for k, v := range req.Env {
		envMap[k] = v
	}
	for _, k := range req.SecretEnvKeys {
		delete(envMap, k)
	}

	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		args = append(args, "--setenv", k, envMap[k])
	}

	containerWorkdir := "/workspace"
	if relWorkdir != "." {
		containerWorkdir = filepath.ToSlash(filepath.Join("/workspace", relWorkdir))
	}
	args = append(args, "--chdir", containerWorkdir, "--")

	// Apply per-job resource limits inside the sandbox via POSIX sh ulimit before exec.
	ulimitPrefix := buildUlimitPrefix(prof.Limits)
	if strings.TrimSpace(req.Command) != "" {
		script := req.Command
		if ulimitPrefix != "" {
			script = ulimitPrefix + "\n" + script
		}
		args = append(args, "/bin/sh", "-c", script)
	} else {
		if ulimitPrefix != "" {
			args = append(args, "/bin/sh", "-c", ulimitPrefix+` exec "$@"`, "--")
		}
		args = append(args, req.Argv...)
	}

	return &CommandSpec{
		Path: cfg.BwrapPath,
		Args: args,
		Env:  []string{}, // Scrubbed parent env; bwrap also receives --clearenv.
	}, nil
}

func buildUlimitPrefix(lim config.ResourceLimits) string {
	var parts []string
	if lim.CPUTimeSeconds > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -t %d 2>/dev/null || true;", lim.CPUTimeSeconds))
	}
	if lim.MaxFileSizeMB > 0 {
		blocks := lim.MaxFileSizeMB * 2048 // 512-byte blocks
		parts = append(parts, fmt.Sprintf("ulimit -f %d 2>/dev/null || true;", blocks))
	}
	if lim.MaxOpenFiles > 0 {
		parts = append(parts, fmt.Sprintf("ulimit -n %d 2>/dev/null || true;", lim.MaxOpenFiles))
	}
	if lim.MemoryMB > 0 {
		kb := lim.MemoryMB * 1024
		parts = append(parts, fmt.Sprintf("ulimit -v %d 2>/dev/null || true;", kb))
	}
	return strings.Join(parts, " ")
}

func checkExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat %q: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("%q is a directory", path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%q is not executable", path)
	}
	return nil
}
