# Pairing with VS Code or Zed

The MCP service and the remote editor run as the same unprivileged `sandbox`
user. You edit the same files on disk that Gemini reads and changes through the
MCP tools, so saved editor changes are immediately visible to subsequent AI
tool calls and vice versa.

## Host setup

The VM is already configured. To reproduce on a new VM:

```sh
# Allow root-managed per-user authorized_keys in addition to ~/.ssh/authorized_keys.
sudo install -m 0644 deploy/pairing/30-sandbox-authorized-keys.conf \
  /etc/ssh/sshd_config.d/30-sandbox-authorized-keys.conf
sudo install -d -o root -g root -m 0755 /etc/ssh/authorized_keys
sudo install -o root -g root -m 0644 ~/.ssh/authorized_keys \
  /etc/ssh/authorized_keys/sandbox

# Give the unprivileged service account a login shell for remote IDE servers.
# Password authentication stays disabled; only the authorized key is accepted.
sudo usermod -s /bin/bash sandbox
sudo sshd -t && sudo systemctl reload sshd
```

The `sandbox` user has no sudo, is not in `wheel`, and runs the remote editor
server outside the AI's bubblewrap sandbox. The editor therefore has the same
unprivileged host access as the service, including read access to the runtime
OpenBao AppRole files and MCP state. That is intentional for the owner's
pair-programming account; do not share the SSH key or expose SSH beyond the
trusted network.

## SSH config

Add to `~/.ssh/config` on the workstation (adjust the address if DHCP moves):

```sshconfig
Host code-sandbox
    HostName 10.8.10.29
    User sandbox
    IdentityFile ~/.ssh/homelab-key
```

Confirm:

```sh
ssh code-sandbox 'id; ls /var/lib/sandbox-mcp/workspaces'
```

## Find a workspace

Ask Gemini to call `workspace_list`, or list the directory over SSH:

```sh
ssh code-sandbox 'ls -1 /var/lib/sandbox-mcp/workspaces'
```

Each workspace's editable project files live at:

```text
/var/lib/sandbox-mcp/workspaces/<workspace>/work
```

The sibling `home/` and `tmp/` directories are the AI's private runtime state
for that workspace; open `work/` in the editor.

## VS Code

1. Install the **Remote - SSH** extension.
2. `Remote-SSH: Connect to Host...` → `code-sandbox`.
3. Choose **File → Open Folder…** and open
   `/var/lib/sandbox-mcp/workspaces/<workspace>/work`.
4. Install the language extensions you want on the remote (Python, ESLint,
   etc.). The VM also has command-line language servers, linters, and
   tree-sitter-based tools baked into the image for terminal use and for the
   MCP LSP tools.

VS Code Server installs into `/var/lib/sandbox-mcp/home/.vscode-server`, which
persists across image upgrades.

## Zed

Use Zed's remote development over SSH with the same `code-sandbox` SSH alias
and open `/var/lib/sandbox-mcp/workspaces/<workspace>/work`. On current Zed
builds this is available from the remote/SSH connection flow (or
`zed ssh://sandbox@10.8.10.29/var/lib/sandbox-mcp/workspaces/<workspace>/work`
when the CLI supports SSH URLs). Zed's remote server installs into the
`sandbox` home and persists across upgrades.

## Notes

- Save a file in the editor before asking Gemini to inspect it over LSP or
  read it; tooling reads files from disk, not unsaved editor buffers.
- The editor's own language servers are separate from the MCP LSP bridge and
  can be configured with your usual VS Code/Zed extensions.
- Use the VM's network ACL/VPN when the VM is moved to the isolated network;
  SSH is not exposed through Cloudflare Tunnel.
