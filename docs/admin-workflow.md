# Admin Workflow & Profile Management

All administrative operations run as the `sandbox` user (or root only when installing systemd/config files). Models never invoke admin subcommands or modify `config.json`.

## Admin CLI Subcommands

### Generate Origin Bearer Token

Generates a 256-bit cryptographically random base64url token and writes it with mode `0600`:

```sh
sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp token-gen --out /var/lib/sandbox-mcp/state/origin-bearer.token
```

### Validate Configuration

Verifies JSON schema (rejecting unknown fields), loopback bind address, non-overlapping directories, profile definitions, and token file permissions/length:

```sh
sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp validate-config --config /etc/sandbox-mcp/config.json
```

### Export a Workspace

Exports `<workspaces_dir>/<name>/work` into a `.tar.gz` archive using `os.Root` (symlinks are skipped):

```sh
sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp workspace-export \
  --config /etc/sandbox-mcp/config.json \
  --workspace my-project \
  --out /tmp/my-project.tar.gz
```

### Import into a Workspace

Imports a `.tar.gz` archive into `<workspaces_dir>/<name>/work`, creating the workspace if it does not already exist. Path traversal entries (`..`, absolute paths) and non-regular entries (symlinks, hardlinks, device nodes) are rejected:

```sh
sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp workspace-import \
  --config /etc/sandbox-mcp/config.json \
  --workspace my-project \
  --profile default \
  --in /tmp/my-project.tar.gz
```

## Profile Configuration

Profiles are defined solely by the administrator in `config.json` under `profiles`:

- `runtime`: `"host"` (default, Bubblewrap) or `"podman"` (optional opt-in rootless Podman).
- `allowed_commands`: optional allowlist of command basenames (empty means any command inside the sandbox).
- `path_env`: `PATH` exposed inside the sandbox.
- `extra_ro_paths`: additional host read-only toolchain directories (must not overlap `state_dir` or `token_file`).
- `shared_caches`: subset of top-level `shared_caches` keys (e.g. `["uv", "pnpm"]`) to mount RW.
- `default_job_timeout_seconds`, `max_job_timeout_seconds`, `max_output_bytes`, `max_concurrent_jobs`.
- `limits`: per-job `cpu_time_seconds`, `max_file_size_mb`, `max_open_files`, `max_processes`, and optional `memory_mb`.

## Optional Opt-In Rootless Podman Profile

Host-native Bubblewrap is the default for Python (`uv`), Node (`npm`), Go, and `git` workloads. The current `alma-dx` image ships Node/npm but not standalone `pnpm`/`corepack`; projects can still use pnpm with `npm exec --yes pnpm@<version> -- ...` (the profile already sets `PNPM_STORE_DIR=/cache/pnpm`), or pnpm can be baked into the bootc image.

Only enable rootless Podman when a workflow genuinely requires a separate base OS userland or fake-root package installation:

1. Configure subuid/subgid mappings for the `sandbox` user (`/etc/subuid`, `/etc/subgid`) and pre-pull a single pinned base image as the `sandbox` user (`sudo -u sandbox podman pull docker.io/library/ubuntu:24.04`).
2. Set `"enable_podman": true` in `config.json`.
3. Add a profile with `"runtime": "podman"` and a pinned `"image"`:

```json
"ubuntu-rootless": {
  "description": "Opt-in rootless Podman sandbox with pinned Ubuntu base image",
  "runtime": "podman",
  "image": "docker.io/library/ubuntu:24.04",
  "shared_caches": ["uv", "pnpm"],
  "default_job_timeout_seconds": 180,
  "max_job_timeout_seconds": 600,
  "max_output_bytes": 1048576,
  "max_concurrent_jobs": 2,
  "limits": {
    "memory_mb": 2048,
    "max_processes": 256
  }
}
```

Security invariants for Podman profiles:
- Invoked strictly as rootless `sandbox` user with `--security-opt=no-new-privileges` (never rootful Podman, never `--privileged`).
- Podman's default namespaced capabilities are retained because package managers such as `dnf` need them to create symlinks, users, and file ownership. They remain capabilities inside the unprivileged user namespace and grant no host privilege.
- Models cannot choose images or run `podman build`.
- The Podman socket is never mounted into host-native `bwrap` jobs or containers.

The provided systemd unit supports this by keeping `RestrictSUIDSGID=yes` and `ProtectHome=yes`, while leaving `NoNewPrivileges` unset and setting writable `HOME` and `XDG_RUNTIME_DIR` paths under `/var/lib/sandbox-mcp`. Configure `/etc/subuid` and `/etc/subgid` for `sandbox`, pre-pull the pinned image as `sandbox`, and validate the Podman profile before relying on it.
