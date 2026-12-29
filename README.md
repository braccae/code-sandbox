# sandbox-mcp

An unprivileged, host-native coding sandbox MCP server written in Go.

`sandbox-mcp` exposes a stateless Streamable HTTP MCP endpoint on loopback (`127.0.0.1:8787/mcp`) intended to sit behind Cloudflare Tunnel, Cloudflare Access, and Cloudflare MCP Portal. Every request is authenticated server-side with a high-entropy origin bearer token.

## Architecture & Security Model

- **Static Go binary**: Pure Go (`CGO_ENABLED=0`), built on the official `github.com/modelcontextprotocol/go-sdk` in stateless Streamable HTTP mode.
- **Unprivileged execution**: Runs under systemd as `User=sandbox` / `Group=sandbox`. No root process, no setuid helper, no privileged fallback.
- **Strict origin authentication**: Every HTTP request to `/mcp` (and `/healthz`) must include `Authorization: Bearer <token>` verified in constant time against a `0600` token file (minimum 32 bytes).
- **Traversal-safe file tools**: `read_file`, `write_file`, `apply_patch`, and `search_files` execute in-process using Go's `os.Root` (`openat2` / `RESOLVE_BENEATH`), rejecting relative escapes (`..`), absolute paths, and symlinks pointing outside the workspace root.
- **Host-native Bubblewrap isolation**: `run_command` executes inside `bwrap` as the `sandbox` user from an empty tmpfs root:
  - Read-only curated system/toolchain directories (`/usr`, `/bin`, `/sbin`, `/lib`, `/lib64`, `/opt`, plus optional admin-configured `extra_ro_paths`).
  - Read-only curated `/etc` files for TLS and DNS (`/etc/resolv.conf`, `/etc/hosts`, `/etc/nsswitch.conf`, `/etc/ssl`, `/etc/ca-certificates`, `/etc/pki`, `/etc/ld.so.cache`, etc.).
  - Read-write mounts limited to the target workspace (`/workspace`), `HOME` (`/home/sandbox`), `TMPDIR` (`/tmp`), and profile-enabled shared caches (`/cache/uv`, `/cache/pnpm`). With `shared_home_dir` set, `/home/sandbox` is the sandbox user's persistent home (`gh`/git auth, Nix profiles, editor caches) shared across workspaces; otherwise each workspace gets a private runtime HOME.
  - Fresh `/proc` with `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, `--new-session`, `--die-with-parent`.
  - Host/VM network is inherited (no offline mode or egress proxy).
  - Parent environment is scrubbed (`--clearenv` + empty Go `exec.Cmd.Env`), and dangerous caller env overrides (`LD_*`, `PATH`, `HOME`, `BASH_ENV`, etc.) are blocked.
  - Service state directory, openbao/AppRole material, origin bearer token file, other users' home directories (`/home`, `/var/home`, `core`), other workspaces, `/run/systemd`, and Podman sockets are never mounted into jobs. Only the dedicated `sandbox` user's own home is shared when configured via `shared_home_dir`.
  - **Fail-closed**: If `bwrap` is missing, non-executable, or fails to start, the job fails immediately; commands are never run directly on the host.
- **Detached async job runner**: Cloudflare MCP Portal enforces a 60-second upstream timeout. `run_command` therefore launches a detached supervisor (`sandbox-mcp exec-job --job-dir ...`) in its own session (`Setsid: true`). Combined with `KillMode=process` in systemd, running jobs survive both HTTP request return and `sandbox-mcp` service restarts. `job_get` supports bounded long-polling (`wait_seconds <= 20`), incremental byte offsets, and per-stream output caps.
- **Admin-controlled profiles**: Models select only from admin-configured profile names in `config.json` and cannot specify arbitrary container images, host paths, or privileged flags. Optional opt-in rootless Podman support is available when `enable_podman: true` is configured with a pinned image.
- **Optional OpenBao ephemeral secrets**: Disabled by default (`openbao.enabled: false`). When enabled, `sandbox-mcp` authenticates to OpenBao over HTTPS using AppRole runtime files under `/var/lib/sandbox-mcp/openbao` (and optional CA bundle under `/etc/sandbox-mcp`, never baked into the image) and resolves admin-defined per-profile `secret_bindings` (`kv`, deduped dynamic `database` credentials, and short-lived child `token`s) at job start. Secret values are never stored in `spec.json`, `meta.json`, `audit.jsonl`, command lines, or API responses; they are passed only via process environment to `bwrap`/`podman`, and dynamic leases/tokens are revoked on job completion or cancellation (with TTL expiry as fallback). Note that a sandboxed command can still inspect or print its own environment variables; see [Admin Workflow](docs/admin-workflow.md) for policy and profile examples.
- **Optional Language Server Protocol (LSP) tools**: Disabled by default (`lsp.enabled: false`). When enabled, `sandbox-mcp` exposes five read-only, stateless MCP tools (`lsp_diagnostics`, `lsp_hover`, `lsp_definition`, `lsp_references`, `lsp_symbols`) using 1-based line/character coordinates. One persistent language server is started lazily per `(workspace, language)` inside an unprivileged Bubblewrap sandbox with `rootUri: file:///workspace`, read-only system toolchains, private `/tmp` and `/home/sandbox`, scrubbed environment (`--clearenv`), and no service state or OpenBao secrets. Host-runtime workspaces only in v1; files are synced from disk via `os.Root`, and any outside-workspace URIs are rejected.
- **Audit log**: Every tool call is recorded as append-only JSONL in `<state_dir>/audit.jsonl`.

## MCP Tools

| Tool | Description |
| --- | --- |
| `workspace_create` | Create a workspace (`name`, optional `profile`) with isolated `work/`, `home/`, and `tmp/` dirs (`home/` is mounted as `/home/sandbox` only when `shared_home_dir` is unset). |
| `workspace_list` | List existing workspaces and available admin-configured profiles. |
| `read_file` | Read a bounded byte slice from a workspace-relative path (`offset`, `limit`). |
| `write_file` | Atomically write a workspace-relative file (rejects symlinks and escapes). |
| `apply_patch` | Apply exact `edits` (`old_text`/`new_text`) or a `unified_diff` to a workspace file. |
| `search_files` | Search literal or regex matches across workspace files (skips symlinks, `.git`, `node_modules`, and binaries). |
| `run_command` | Start a detached async sandbox job (`command` or `argv`, optional `workdir`, `env` as `[{name,value}]`, `timeout_seconds`, `idempotency_key`). |
| `job_get` | Fetch job status and incremental `stdout`/`stderr` chunks (`wait_seconds <= 20`, `stdout_offset`, `stderr_offset`, `max_bytes`). |
| `job_cancel` | Cleanly terminate a running job's process group (`SIGTERM` then `SIGKILL`). |
| `job_list` | List recent jobs for a workspace. |
| `lsp_diagnostics` | *(Optional, when `lsp.enabled: true`)* Sync a file from disk and return bounded diagnostics with `settled`/`pending` status (1-based coordinates). |
| `lsp_hover` | *(Optional, when `lsp.enabled: true`)* Return markdown/plain-text hover text at a 1-based `(line, character)` position. |
| `lsp_definition` | *(Optional, when `lsp.enabled: true`)* Resolve workspace-relative go-to-definition locations (1-based). |
| `lsp_references` | *(Optional, when `lsp.enabled: true`)* Find workspace-relative symbol reference locations (1-based). |
| `lsp_symbols` | *(Optional, when `lsp.enabled: true`)* Return bounded document symbols for a file or `workspace/symbol` matches when `query` is provided. |

## Build & Test

```sh
make build
make vet
make test
```

The static binary is written to `bin/sandbox-mcp`.

## Bootc Image Deployment

`Containerfile` layers `sandbox-mcp` onto `ghcr.io/braccae/alma:dx` and publishes
`ghcr.io/braccae/code-sandbox:latest` via GitHub Actions. The image places the
binary in immutable `/usr/bin`, installs and enables the systemd unit, and adds
sysusers/tmpfiles definitions for the `sandbox` account and writable state/cache
directories. The origin bearer token is generated on first start if absent; it
is never baked into the image.

```sh
sudo bootc switch ghcr.io/braccae/code-sandbox:latest
sudo systemctl reboot
```

Runtime state remains under `/var/lib/sandbox-mcp` and `/var/cache/sandbox-mcp`
across image upgrades and rollbacks. The cloudflared connector is intentionally
separate: it stays a rootless Podman Quadlet under the `cloudflared` user so it
can update independently of the OS (see the Cloudflare runbook).

For a fresh VM, provision `/etc/subuid` and `/etc/subgid` for `sandbox` before
using a Podman profile, and pre-pull the pinned container image as `sandbox`.

### Baked Language Tooling

The image carries toolchains for agents and remote IDE sessions:

- **Language servers:** basedpyright, typescript-language-server, bash-language-server, yaml-language-server, vscode-json-language-server (plus CSS/HTML/Markdown servers from vscode-langservers-extracted), gopls (configure as the `go` LSP override), and ruff.
- **Linters/formatters:** ruff, basedpyright, eslint, prettier, biome, shellcheck, yamllint, markdownlint-cli2, actionlint, staticcheck.
- **Structural tools:** tree-sitter CLI and ast-grep (`ast-grep`; its `sg` shim is deliberately removed so it does not shadow shadow-utils `sg`).
- **Toolchains:** Go 1.27, GitHub CLI (`gh`, inherited from `alma:dx`), and the existing uv/Python, Node/pnpm, and git toolchains.
- **Nix:** `nix.mount` and `nix-daemon.socket` are enabled by default; `/nix` is a persistent bind mount from `/var/lib/nix`, shared read-write with sandbox jobs via `rw_system_paths`, with `/etc/nix` read-only. Nix profiles live in the job's HOME (the shared sandbox home when `shared_home_dir` is set), while downloaded store paths are shared through the daemon.

Enable the MCP LSP tools in `/etc/sandbox-mcp/config.json` with `"lsp": {"enabled": true, ...}`. They are read-only semantic helpers alongside `run_command` for linters/formatters.

### Pair Programming with VS Code or Zed

Connect to the VM over SSH as the unprivileged `sandbox` user using an
OpenBao-signed SSH user certificate with principal `sandbox`, and open a
workspace's `work/` directory; VS Code Remote-SSH and Zed remote development
share the same files with the AI. See [Pairing with VS Code or Zed](docs/pairing.md).

### Manual / Development Install

The unit expects the binary at `/usr/bin/sandbox-mcp`. For a non-image install,
create the `sandbox` user and the `var` directories from
`deploy/tmpfiles/sandbox-mcp.conf` (the unit's `RuntimeDirectory=sandbox-mcp`
creates `/run/sandbox-mcp` at boot), install the binary there (or override
`ExecStart` to the binary path), install `deploy/config.example.json` as
`/etc/sandbox-mcp/config.json` (mode 0640) and the unit under
`/etc/systemd/system/`, then run `systemctl daemon-reload && systemctl enable
--now sandbox-mcp.service`. The unit deliberately does **not** set
`ProtectKernelTunables=yes` (it breaks bwrap's procfs mount) or
`NoNewPrivileges=yes` (it breaks rootless Podman's setuid UID-mapping helpers);
bubblewrap applies no-new-privileges to each sandboxed command itself.

## Documentation

- [Cloudflare MCP Portal, Access, and Tunnel Runbook](docs/cloudflare-mcp-runbook.md)
- [Admin CLI, Import/Export, and Profiles Guide](docs/admin-workflow.md)
- [Pairing with VS Code or Zed](docs/pairing.md)
- [Example Configuration](deploy/config.example.json)
- [Systemd Unit](deploy/systemd/sandbox-mcp.service)
