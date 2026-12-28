# Cloudflare MCP Portal, Access, and Tunnel Runbook

This runbook documents the production ingress topology in front of `sandbox-mcp`. The Go service itself binds strictly to loopback (`127.0.0.1:8787`) and does not implement OAuth or TLS termination.

## Request Flow

```
Gemini (or MCP client)
  │  OAuth 2.1 (Portal-managed)
  ▼
Cloudflare MCP Portal (Zero Trust)
  │  Adds custom headers:
  │    CF-Access-Client-Id: <service-token-id>
  │    CF-Access-Client-Secret: <service-token-secret>
  │    Authorization: Bearer <origin-bearer-token>
  ▼
Cloudflare Access (protects origin hostname)
  │  Validates service token policy
  ▼
Cloudflare Tunnel (cloudflared, separate unprivileged user)
  │  Forwards to http://127.0.0.1:8787/mcp
  ▼
sandbox-mcp (User=sandbox, 127.0.0.1:8787/mcp)
  │  Constant-time validates Authorization: Bearer <origin-bearer-token>
  ▼
Bubblewrap job / os.Root workspace tool
```

## 1. Host Prerequisites & Process Isolation

- Run `sandbox-mcp` as `User=sandbox` / `Group=sandbox`.
- Run `cloudflared` as a **separate** unprivileged system user (for example `User=cloudflared`).
- `cloudflared` must **not** have read access to `/var/lib/sandbox-mcp/state` or `/var/lib/sandbox-mcp/state/origin-bearer.token` (`0600 sandbox:sandbox`).
- `sandbox-mcp` must **not** have read access to `cloudflared` tunnel credentials (`/etc/cloudflared/*`).
- Neither service runs as root.

## 2. Cloudflare Tunnel Configuration

Create a named tunnel in Cloudflare Zero Trust and route an origin hostname (for example `sandbox-mcp-origin.example.com`) to the loopback MCP service.

Example `/etc/cloudflared/config.yml` (owned by `cloudflared:cloudflared`, mode `0600`):

```yaml
tunnel: <TUNNEL-UUID>
credentials-file: /etc/cloudflared/<TUNNEL-UUID>.json

ingress:
  - hostname: sandbox-mcp-origin.example.com
    service: http://127.0.0.1:8787
    originRequest:
      # Optional defense-in-depth: rewrite Host header to match loopback if
      # allowed_hosts is restricted to 127.0.0.1:8787 in config.json.
      httpHostHeader: 127.0.0.1:8787
      connectTimeout: 10s
      noTLSVerify: false
  - service: http_status:404
```

Verify `cloudflared` cannot reach any path on `sandbox-mcp` without the origin bearer token:

```sh
curl -i http://127.0.0.1:8787/mcp
# Expect: HTTP/1.1 401 Unauthorized
```

## 3. Cloudflare Access Policy on the Origin Hostname

Protect `https://sandbox-mcp-origin.example.com` with a Cloudflare Access self-hosted application:

1. Create an **Access Service Token** dedicated to the MCP Portal (e.g., `sandbox-mcp-portal-token`). Save `CF-Access-Client-Id` and `CF-Access-Client-Secret`.
2. Create an Access Application for `sandbox-mcp-origin.example.com` (path `/mcp`).
3. Add a single **Service Auth** policy allowing **only** that Service Token. Do not allow bypass or public access.

## 4. Cloudflare MCP Portal Configuration

1. In Cloudflare Zero Trust -> **Access -> AI Controls -> MCP Servers**, register a new MCP server:
   - **URL**: `https://sandbox-mcp-origin.example.com/mcp`
   - **Transport**: Streamable HTTP (stateless)
   - **Custom Headers**:
     - `CF-Access-Client-Id`: `<service-token-id>`
     - `CF-Access-Client-Secret`: `<service-token-secret>`
     - `Authorization`: `Bearer <contents of /var/lib/sandbox-mcp/state/origin-bearer.token>`
2. Add the server to a **Cloudflare MCP Portal** and configure **Portal-managed OAuth** for your user identity policy (so Gemini / MCP clients authenticate to the Portal via OAuth without ever seeing the Access service token or the origin bearer token).
3. Restrict which tools are exposed if desired, or expose all 10 `sandbox-mcp` tools.

## 5. Timeout & Polling Contract

Cloudflare MCP Portal enforces a **60-second upstream timeout** on individual tool calls.

- `run_command` returns immediately with a `job_id` after launching the detached `sandbox-mcp exec-job` supervisor.
- `job_get` enforces a hard maximum `wait_seconds <= 20` (and the HTTP server sets `WriteTimeout: 45s`), ensuring every request finishes well inside the 60-second Cloudflare limit.
- Clients should loop on `job_get(workspace, job_id, wait_seconds=15, stdout_offset=..., stderr_offset=...)` until `status` is terminal (`succeeded`, `failed`, `timed_out`, or `canceled`).
- If a network retry occurs on `run_command`, pass a stable `idempotency_key` so `sandbox-mcp` returns the existing job instead of launching a duplicate.

## 6. Rotating the Origin Bearer Token

1. Generate a new token into a temporary file owned by `sandbox` (`0600`), then atomically move it over `origin-bearer.token`:
   ```sh
   sudo -u sandbox /var/lib/sandbox-mcp/bin/sandbox-mcp token-gen --out /var/lib/sandbox-mcp/state/origin-bearer.token.new
   sudo -u sandbox mv /var/lib/sandbox-mcp/state/origin-bearer.token.new /var/lib/sandbox-mcp/state/origin-bearer.token
   ```
2. Update the `Authorization: Bearer ...` custom header in Cloudflare MCP Portal.
3. Restart `sandbox-mcp.service` (`sudo systemctl restart sandbox-mcp.service`). Detached running jobs continue uninterrupted due to `KillMode=process`.
