# Admin Workflow & Profile Management

All administrative operations run as the `sandbox` user (or root only when installing systemd/config files). Models never invoke admin subcommands or modify `config.json`.

## Admin CLI Subcommands

### Generate Origin Bearer Token

Generates a 256-bit cryptographically random base64url token and writes it with mode `0600`:

```sh
sudo -u sandbox /usr/bin/sandbox-mcp token-gen --out /var/lib/sandbox-mcp/state/origin-bearer.token
```

### Validate Configuration

Verifies JSON schema (rejecting unknown fields), loopback bind address, non-overlapping directories, profile definitions, and token file permissions/length:

```sh
sudo -u sandbox /usr/bin/sandbox-mcp validate-config --config /etc/sandbox-mcp/config.json
```

### Export a Workspace

Exports `<workspaces_dir>/<name>/work` into a `.tar.gz` archive using `os.Root` (symlinks are skipped):

```sh
sudo -u sandbox /usr/bin/sandbox-mcp workspace-export \
  --config /etc/sandbox-mcp/config.json \
  --workspace my-project \
  --out /tmp/my-project.tar.gz
```

### Import into a Workspace

Imports a `.tar.gz` archive into `<workspaces_dir>/<name>/work`, creating the workspace if it does not already exist. Path traversal entries (`..`, absolute paths) and non-regular entries (symlinks, hardlinks, device nodes) are rejected:

```sh
sudo -u sandbox /usr/bin/sandbox-mcp workspace-import \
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
- `rw_system_paths` (top-level admin setting): host paths exposed read-write to every host-runtime bwrap job. The example config includes `/nix` so Nix can install into the shared store and use the daemon socket; `/etc/nix` is in `ro_etc_files`. These paths are rejected if they overlap service state/secrets, workspaces, caches, shared home, or any read-only bind.
- `shared_home_dir` (top-level admin setting, optional): host directory bound read-write at `/home/sandbox` for every bwrap/Podman job instead of the workspace-private `workspaces/<name>/home`. The example sets it to `/var/lib/sandbox-mcp/home`, the sandbox user's persistent home, so tool auth (for example `gh`), git config, Nix profiles, and caches are shared across workspaces. It must be an absolute path and is rejected if it overlaps service state/secrets, token/workspace/cache paths, or any read-only/read-write system bind. The LSP sandbox keeps a private tmpfs HOME; workspaces and jobs are all owned by the same single trusted sandbox user, so sharing this home does not cross a trust boundary.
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

## Optional OpenBao Ephemeral Secret Injection

`sandbox-mcp` supports optional OpenBao-backed ephemeral secret injection so sandbox jobs can consume short-lived credentials without static secrets in workspace files or `config.json`. It is disabled by default (`openbao.enabled: false`); when disabled or when a profile has no `secret_bindings`, job execution is unchanged.

### Runtime Credential Files (Never Baked)

Provision AppRole credentials and the optional CA certificate on the host as runtime files readable only by `sandbox`:

- `/var/lib/sandbox-mcp/openbao/role_id` (`0600`, `sandbox:sandbox`)
- `/var/lib/sandbox-mcp/openbao/secret_id` (`0600`, `sandbox:sandbox`)
- `/etc/sandbox-mcp/openbao-ca.crt` (optional PEM CA bundle, `0640`, `root:sandbox`)

`deploy/tmpfiles/sandbox-mcp.conf` creates `/var/lib/sandbox-mcp/openbao` (`0700 sandbox:sandbox`). `config.go` rejects any `ro_system_paths`, `ro_etc_files`, or `extra_ro_paths` entry that overlaps `role_id_file` or `secret_id_file`, so AppRole credentials are never mounted into sandboxes.

### Configuration & Secret Binding Shapes

Only administrators can define `secret_bindings` on a profile; models cannot supply arbitrary OpenBao paths, roles, or TTLs, and cannot override a bound env var via `run_command.env`.

Supported binding `kind` values:

- `"kv"`: Reads a KV v2 field from `GET /v1/<mount>/data/<path>` (default `mount`: `"secret"`, optional `version`).
- `"database"`: Fetches dynamic credentials from `GET /v1/<mount>/creds/<role>` (default `mount`: `"database"`), injecting `field` (`"username"` or `"password"`). Multiple bindings referencing the same `(mount, role)` in one profile share a single OpenBao call and lease per job.
- `"token"`: Creates a short-lived child token via `POST /v1/auth/token/create/<token_role>` with `ttl_seconds` (defaults to `openbao.default_token_ttl_seconds`, bounded by `openbao.max_lease_seconds`).

Each binding also supports:
- `env`: target environment variable name (blocked names such as `PATH`, `HOME`, `TMPDIR`, `LD_*`, `DYLD_*`, `BASH_ENV` are rejected).
- `required`: boolean (default `true`). If `true`, any fetch failure or lease-bound violation fails the job closed before launch and revokes any leases/tokens already acquired for that job. If `false`, a fetch failure logs a warning and skips injecting that variable.

Example configuration snippet:

```json
"openbao": {
  "enabled": true,
  "address": "https://openbao.example.internal:8200",
  "ca_cert": "/etc/sandbox-mcp/openbao-ca.crt",
  "role_id_file": "/var/lib/sandbox-mcp/openbao/role_id",
  "secret_id_file": "/var/lib/sandbox-mcp/openbao/secret_id",
  "approle_mount": "approle",
  "request_timeout_seconds": 10,
  "max_lease_seconds": 600,
  "default_token_ttl_seconds": 300,
  "renew_before_seconds": 60
},
"profiles": {
  "db-and-api": {
    "description": "Host-native sandbox with ephemeral DB creds, KV API key, and short-lived OpenBao token",
    "runtime": "host",
    "shared_caches": ["uv", "pnpm"],
    "secret_bindings": [
      {
        "env": "APP_API_KEY",
        "kind": "kv",
        "mount": "secret",
        "path": "sandbox/app",
        "field": "api_key"
      },
      {
        "env": "DB_USER",
        "kind": "database",
        "mount": "database",
        "role": "sandbox-readonly",
        "field": "username"
      },
      {
        "env": "DB_PASSWORD",
        "kind": "database",
        "mount": "database",
        "role": "sandbox-readonly",
        "field": "password"
      },
      {
        "env": "BAO_TOKEN",
        "kind": "token",
        "token_role": "sandbox-job",
        "ttl_seconds": 180,
        "required": false
      }
    ]
  }
}
```

### OpenBao Policy & Token Role Requirements

Grant the `sandbox-mcp` AppRole only the paths required by configured profiles:

```hcl
# Renew the service's own AppRole token before TTL expiry
path "auth/token/renew-self" {
  capabilities = ["update"]
}

# KV v2 secrets used by "kv" bindings
path "secret/data/sandbox/*" {
  capabilities = ["read"]
}

# Dynamic database roles used by "database" bindings
path "database/creds/sandbox-readonly" {
  capabilities = ["read"]
}

# Short-lived child token creation used by "token" bindings
path "auth/token/create/sandbox-job" {
  capabilities = ["create", "update"]
}

# Best-effort revocation on job completion or cancellation
path "sys/leases/revoke" {
  capabilities = ["update"]
}

path "auth/token/revoke-accessor" {
  capabilities = ["update"]
}
```

Example OpenBao token role bounded to short-lived, non-renewable child tokens:

```sh
bao write auth/token/roles/sandbox-job \
  allowed_policies="sandbox-job-policy" \
  orphan=true \
  renewable=false \
  token_explicit_max_ttl="600s"
```

### Security Model & Caveats

- **No secret persistence**: Secret values are passed to the detached `exec-job` supervisor over an in-memory pipe and injected only into the `bwrap`/`podman` process environment (`--env KEY` by name for Podman; scrubbed `cmd.Env` for `bwrap`). Secret values are never written to `spec.json`, `meta.json`, `audit.jsonl`, command-line arguments, or MCP API responses.
- **Lifecycle & revocation**: Secrets are fetched per job after request validation and before launch. Database lease IDs and child token accessors are tracked in memory by `sandbox-mcp` and revoked on terminal status or cancellation where policy allows. If `sandbox-mcp` crashes or restarts while detached jobs are running, OpenBao TTL expiry revokes the credentials automatically.
- **Command visibility caveat**: Any command executed in a profile with `secret_bindings` can still read or print its own environment variables (for example via `env` or `printenv`), which would appear in job `stdout`/`stderr`. Attach `secret_bindings` only to dedicated profiles that require them, and keep OpenBao policies minimal and short-lived.

## Optional Language Server Protocol (LSP) Tools

`sandbox-mcp` includes an optional LSP client and five read-only MCP tools (`lsp_diagnostics`, `lsp_hover`, `lsp_definition`, `lsp_references`, and `lsp_symbols`). It is disabled by default (`lsp.enabled: false`); when disabled, the LSP tools are not registered and existing server behavior is unchanged.

### Built-In Language Server Registry

When `lsp.enabled` is `true`, the following language servers are registered by default and resolved from the workspace profile's `path_env`:

| Language | Extensions | Default Command |
| --- | --- | --- |
| `python` | `.py`, `.pyi` | `basedpyright-langserver --stdio` |
| `typescript` | `.ts`, `.tsx`, `.js`, `.jsx`, `.mjs`, `.cjs` | `typescript-language-server --stdio` |
| `bash` | `.sh`, `.bash` | `bash-language-server start` |
| `yaml` | `.yml`, `.yaml` | `yaml-language-server --stdio` |
| `json` | `.json`, `.jsonc` | `vscode-json-language-server --stdio` |

### Configuration & Overrides

Administrators can tune session limits, timeouts, and per-language command or extension overrides under the top-level `lsp` section in `config.json`:

```json
"lsp": {
  "enabled": true,
  "idle_timeout_seconds": 300,
  "max_sessions": 4,
  "request_timeout_seconds": 15,
  "servers": {
    "python": {
      "command": ["basedpyright-langserver", "--stdio"]
    },
    "bash": {
      "disabled": true
    },
    "go": {
      "command": ["gopls"],
      "extensions": [".go"]
    }
  }
}
```

- `idle_timeout_seconds`: Idle timeout before an unused `(workspace, language)` LSP process is shut down (default `300`, max `3600`).
- `max_sessions`: Maximum concurrent persistent LSP server processes across all workspaces (default `4`, max `64`). When at capacity, the least-recently-used idle session is evicted.
- `request_timeout_seconds`: Per-request timeout for LSP RPC calls (default `15`, max `30`).
- `servers`: Optional map keyed by lowercase language identifier to override built-in `command`/`extensions`, disable a built-in server (`"disabled": true`), or register a custom language server. Duplicate extension mappings across enabled servers are rejected at config load time.

### Isolation, Security & Limitations

- **Unprivileged Bubblewrap isolation**: Each `(workspace, language)` server starts lazily inside `bwrap` with `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, `--new-session`, `--die-with-parent`, `--clearenv`, curated read-only toolchain and `/etc` binds, the target workspace bound at `/workspace`, and private `tmpfs` mounts for `/tmp` and `/home/sandbox`.
- **No secrets or service state**: LSP processes receive an empty parent environment and never receive OpenBao AppRole credentials, profile `secret_bindings`, `state_dir`, `token_file`, or other workspaces.
- **Fail closed**: If `bwrap` or the configured language server executable is missing or not executable, the LSP call fails closed rather than executing on the host.
- **Host runtime only (v1)**: Workspaces using `"runtime": "podman"` return a clear unsupported error for LSP calls.
- **Disk-only sync and URI confinement**: Every call reads the current file from disk using `os.Root` (rejecting symlinks and traversal), sends `didOpen` or full-text `didChange` when content changes, and uses `rootUri: file:///workspace`. All returned `file:///workspace/...` URIs are converted to workspace-relative paths and any result outside `/workspace` is discarded. All MCP coordinates are 1-based and converted to/from 0-based LSP coordinates internally.
