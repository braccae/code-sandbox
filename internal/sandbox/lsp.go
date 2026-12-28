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

// BuildLSPCommand constructs an unprivileged, bwrap-isolated CommandSpec for a persistent
// Language Server Protocol process in a host-runtime workspace.
//
// Security invariants:
//   - Host runtime only for v1; Podman-runtime workspaces return a clear unsupported error.
//   - Fails closed if bwrap or the LSP server executable is missing or not executable.
//   - Always passes --clearenv with an empty parent Env (no OpenBao AppRole creds or secret bindings).
//   - Mounts only curated RO system/toolchain/etc paths, the target workspace at /workspace,
//     and private tmpfs mounts for /tmp and /home/sandbox.
func BuildLSPCommand(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, argv []string) (*CommandSpec, error) {
	if prof.Runtime != "" && prof.Runtime != config.RuntimeHost {
		return nil, fmt.Errorf("LSP is only supported for host-runtime workspaces (workspace %q uses runtime %q)", ws.Name, prof.Runtime)
	}
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, errors.New("LSP server command is empty (fail-closed)")
	}
	for _, a := range argv {
		if strings.ContainsRune(a, 0) {
			return nil, errors.New("LSP server command contains null byte")
		}
	}

	// Fail closed if bwrap is missing or not executable.
	if err := checkExecutable(cfg.BwrapPath); err != nil {
		return nil, fmt.Errorf("LSP sandbox unavailable (fail-closed): %w", err)
	}

	// Fail closed if the language server command is missing or not executable.
	if err := resolveLSPExecutable(argv[0], prof.PathEnv); err != nil {
		return nil, fmt.Errorf("LSP server command unavailable (fail-closed): %w", err)
	}

	args := []string{
		"--unshare-pid",
		"--unshare-ipc",
		"--unshare-uts",
		"--hostname", "sandbox",
		"--new-session",
		"--die-with-parent",
		"--clearenv",
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/dev/shm",
	}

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
			if target, err := os.Readlink(clean); err == nil {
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

	// Bind only the target workspace RW at /workspace, with private tmpfs for /tmp and /home/sandbox.
	args = append(args,
		"--bind", ws.WorkDir, "/workspace",
		"--tmpfs", "/home/sandbox",
		"--tmpfs", "/tmp",
	)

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

	// Exclude any env key reserved by profile secret_bindings so no secret binding name leaks.
	secretKeys := make(map[string]bool, len(prof.SecretBindings))
	for _, b := range prof.SecretBindings {
		secretKeys[b.Env] = true
	}
	for k, v := range prof.ExtraEnv {
		if secretKeys[k] {
			continue
		}
		if err := config.ValidateEnvKey(k); err != nil {
			continue
		}
		envMap[k] = v
	}

	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		args = append(args, "--setenv", k, envMap[k])
	}

	args = append(args, "--chdir", "/workspace", "--")
	args = append(args, argv...)

	return &CommandSpec{
		Path: cfg.BwrapPath,
		Args: args,
		Env:  []string{},
	}, nil
}

func resolveLSPExecutable(bin, pathEnv string) error {
	if filepath.IsAbs(bin) || strings.ContainsRune(bin, os.PathSeparator) {
		return checkExecutable(bin)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, bin)
		if err := checkExecutable(candidate); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%q not found in PATH %q", bin, pathEnv)
}
