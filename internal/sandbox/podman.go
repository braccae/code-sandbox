package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/braccae/code-sandbox/internal/config"
	"github.com/braccae/code-sandbox/internal/workspace"
)

// buildPodmanCommand constructs a rootless Podman invocation using an admin-pinned image.
// It is strictly opt-in via config (enable_podman=true + profile.runtime="podman") and never uses
// privileged mode, host root mounts, or arbitrary model-supplied images.
func buildPodmanCommand(cfg *config.Config, ws *workspace.Metadata, prof config.ProfileConfig, req CommandRequest, relWorkdir string) (*CommandSpec, error) {
	if !cfg.EnablePodman {
		return nil, fmt.Errorf("podman runtime is disabled in configuration")
	}
	if strings.TrimSpace(prof.Image) == "" {
		return nil, fmt.Errorf("profile %q has no pinned podman image", ws.Profile)
	}
	if err := checkExecutable(cfg.PodmanPath); err != nil {
		return nil, fmt.Errorf("podman unavailable (fail-closed): %w", err)
	}

	containerWorkdir := "/workspace"
	if relWorkdir != "." {
		containerWorkdir = filepath.ToSlash(filepath.Join("/workspace", relWorkdir))
	}

	args := []string{
		"run",
		"--rm",
		"--init",
		"--network=host",
		"--security-opt=no-new-privileges",
		// Keep Podman's default rootless capabilities inside the user
		// namespace: package managers (dnf/apt) need them to create users,
		// symlinks, and ownership metadata. The user namespace still bounds
		// every capability to the unprivileged sandbox user.
		"--workdir", containerWorkdir,
		"--volume", ws.WorkDir + ":/workspace:rw",
		"--volume", cfg.SandboxHomeFor(ws.HomeDir) + ":/home/sandbox:rw",
		"--volume", ws.TmpDir + ":/tmp:rw",
	}

	if prof.Limits.MemoryMB > 0 {
		args = append(args, "--memory", strconv.Itoa(prof.Limits.MemoryMB)+"m")
	}
	if prof.Limits.MaxProcesses > 0 {
		args = append(args, "--pids-limit", strconv.Itoa(prof.Limits.MaxProcesses))
	}

	envMap := map[string]string{
		"HOME":   "/home/sandbox",
		"TMPDIR": "/tmp",
		"TEMP":   "/tmp",
		"TMP":    "/tmp",
		"LANG":   "C.UTF-8",
		"LC_ALL": "C.UTF-8",
		"TERM":   "dumb",
	}

	for _, cacheName := range prof.SharedCaches {
		sc, ok := cfg.SharedCaches[cacheName]
		if !ok {
			continue
		}
		hostCache := filepath.Join(cfg.CacheDir, sc.Subdir)
		args = append(args, "--volume", hostCache+":"+sc.MountPath+":rw")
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
	secretKeys := make([]string, 0, len(req.SecretEnvKeys))
	for _, k := range req.SecretEnvKeys {
		delete(envMap, k)
		secretKeys = append(secretKeys, k)
	}

	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		args = append(args, "--env", k+"="+envMap[k])
	}
	// Pass secret env var names only (no values on command line); podman reads their
	// values from the supervisor-supplied process environment.
	sort.Strings(secretKeys)
	for _, k := range secretKeys {
		args = append(args, "--env", k)
	}

	args = append(args, prof.Image)

	if strings.TrimSpace(req.Command) != "" {
		args = append(args, "/bin/sh", "-c", req.Command)
	} else {
		args = append(args, req.Argv...)
	}

	// Rootless podman needs HOME and XDG_RUNTIME_DIR/PATH from the sandbox user environment to locate
	// its own rootless storage/pause state, NOT the container's environment.
	podmanEnv := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
	}
	for _, key := range []string{"HOME", "XDG_RUNTIME_DIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME"} {
		if v := os.Getenv(key); v != "" {
			podmanEnv = append(podmanEnv, key+"="+v)
		}
	}

	return &CommandSpec{
		Path: cfg.PodmanPath,
		Args: args,
		Env:  podmanEnv,
	}, nil
}
