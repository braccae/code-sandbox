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
  - Read-write mounts limited to the target workspace (`/workspace`), its per-workspace runtime `HOME` (`/home/sandbox`) and `TMPDIR` (`/tmp`), and profile-enabled shared caches (`/cache/uv`, `/cache/pnpm`).
  - Fresh `/proc` with `--unshare-pid`, `--unshare-ipc`, `--unshare-uts`, `--new-session`, `--die-with-parent`.
  - Host/VM network is inherited (no offline mode or egress proxy).
  - Parent environment is scrubbed (`--clearenv` + empty Go `exec.Cmd.Env`), and dangerous caller env overrides (`LD_*`, `PATH`, `HOME`, `BASH_ENV`, etc.) are blocked.
  - Service state directory, origin bearer token file, host home directory, other workspaces, `/run/systemd`, and Podman sockets are never mounted into jobs.
  - **Fail-closed**: If `bwrap` is missing, non-executable, or fails to start, the job fails immediately; commands are never run directly on the host.
- **Detached async job runner**: Cloudflare MCP Portal enforces a 60-second upstream timeout. `run_command` therefore launches a detached supervisor (`sandbox-mcp exec-job --job-dir ...`) in its own session (`Setsid: true`). Combined with `KillMode=process` in systemd, running jobs survive both HTTP request return and `sandbox-mcp` service restarts. `job_get` supports bounded long-polling (`wait_seconds <= 20`), incremental byte offsets, and per-stream output caps.
- **Admin-controlled profiles**: Models select only from admin-configured profile names in `config.json` and cannot specify arbitrary container images, host paths, or privileged flags. Optional opt-in rootless Podman support is available when `enable_podman: true` is configured with a pinned image.
- **Audit log**: Every tool call is recorded as append-only JSONL in `<state_dir>/audit.jsonl`.

## MCP Tools

| Tool | Description |
| --- | --- |
| `workspace_create` | Create a workspace (`name`, optional `profile`) with isolated `work/`, `home/`, and `tmp/` dirs. |
| `workspace_list` | List existing workspaces and available admin-configured profiles. |
| `read_file` | Read a bounded byte slice from a workspace-relative path (`offset`, `limit`). |
| `write_file` | Atomically write a workspace-relative file (rejects symlinks and escapes). |
| `apply_patch` | Apply exact `edits` (`old_text`/`new_text`) or a `unified_diff` to a workspace file. |
| `search_files` | Search literal or regex matches across workspace files (skips symlinks, `.git`, `node_modules`, and binaries). |
| `run_command` | Start a detached async sandbox job (`command` or `argv`, optional `workdir`, `env`, `timeout_seconds`, `idempotency_key`). |
| `job_get` | Fetch job status and incremental `stdout`/`stderr` chunks (`wait_seconds <= 20`, `stdout_offset`, `stderr_offset`, `max_bytes`). |
| `job_cancel` | Cleanly terminate a running job's process group (`SIGTERM` then `SIGKILL`). |
| `job_list` | List recent jobs for a workspace. |

## Build & Test

```sh
make build
make vet
make test
```

The static binary is written to `bin/sandbox-mcp`.

## Installation Summary (Linux VM)

1. Create the unprivileged `sandbox` user and directories. `/usr` is read-only
   on bootc, so the binary lives under the writable state tree:
   ```sh
   sudo useradd --system --home-dir /var/lib/sandbox-mcp/home --no-create-home --shell /usr/sbin/nologin sandbox
   sudo install -d -o root -g root -m 0755 /var/lib/sandbox-mcp /var/lib/sandbox-mcp/bin
   sudo install -d -o sandbox -g sandbox -m 0700 /var/lib/sandbox-mcp/home /var/lib/sandbox-mcp/run /var/lib/sandbox-mcp/state /var/lib/sandbox-mcp/workspaces /var/cache/sandbox-mcp
   sudo install -d -o root -g sandbox -m 0750 /etc/sandbox-mcp
   ```
2. Install the static binary, example config, and systemd unit. On SELinux
   hosts, label the binary `bin_t` so systemd can execute it:
   ```sh
   sudo install -m 0755 bin/sandbox-mcp /var/lib/sandbox-mcp/bin/sandbox-mcp
   sudo chcon -t bin_t /var/lib/sandbox-mcp/bin/sandbox-mcp   # SELinux hosts
   sudo install -o root -g sandbox -m 0640 deploy/config.example.json /etc/sandbox-mcp/config.json
   sudo install -m 0644 deploy/systemd/sandbox-mcp.service /etc/systemd/system/sandbox-mcp.service
   ```
   The unit deliberately does **not** set `ProtectKernelTunables=yes`:
   that hardening option prevents bubblewrap from mounting its fresh procfs.
   It also leaves `NoNewPrivileges` unset so rootless Podman's setuid
   `newuidmap`/`newgidmap` helpers work; bubblewrap applies no-new-privileges
   to each sandboxed command itself.
3. Generate the high-entropy origin bearer token as `sandbox`:
   ```sh
   sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp token-gen --out /var/lib/sandbox-mcp/state/origin-bearer.token
   sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp validate-config --config /etc/sandbox-mcp/config.json
   ```
4. Enable and start the service:
   ```sh
   sudo systemctl daemon-reload
   sudo systemctl enable --now sandbox-mcp.service
   ```

## Documentation

- [Cloudflare MCP Portal, Access, and Tunnel Runbook](docs/cloudflare-mcp-runbook.md)
- [Admin CLI, Import/Export, and Profiles Guide](docs/admin-workflow.md)
- [Example Configuration](deploy/config.example.json)
- [Systemd Unit](deploy/systemd/sandbox-mcp.service)
