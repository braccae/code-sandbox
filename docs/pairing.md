# Pairing with VS Code or Zed

The MCP service and the remote editor run as the same unprivileged `sandbox`
user. You edit the same files on disk that Gemini reads and changes through the
MCP tools, so saved editor changes are immediately visible to subsequent AI
tool calls and vice versa.

## Host setup

The VM is already configured. To reproduce on a new VM:

SSH access uses the homelab OpenBao SSH user CA; there is no static
`authorized_keys` entry for `sandbox`.

```sh
# Fetch the public OpenBao SSH user CA (or copy /etc/ssh/openbao_user_ca.pub
# from another enrolled host) into the VM.
sudo install -o root -g root -m 0644 deploy/pairing/60-openbao-user-ca.conf \
  /etc/ssh/sshd_config.d/60-openbao-user-ca.conf
# /etc/ssh/openbao_user_ca.pub must contain the public key from:
#   bao read -field=public_key ssh-client-signer/config/ca
sudo test -s /etc/ssh/openbao_user_ca.pub

# Give the unprivileged service account a login shell for remote IDE servers.
# Password authentication stays disabled; login requires a certificate signed by
# the OpenBao SSH user CA with principal "sandbox".
sudo usermod -s /bin/bash sandbox
sudo sshd -t && sudo systemctl reload sshd
```

The `sandbox` user has no sudo, is not in `wheel`, and runs the remote editor
server outside the AI's bubblewrap sandbox. The editor therefore has the same
unprivileged host access as the service, including read access to the runtime
OpenBao AppRole files and MCP state. That is intentional for the owner's
pair-programming account; protect the signing token and expose SSH only on the
trusted network.

## OpenBao SSH certificate and SSH config

Create a dedicated workstation key for pairing and sign it with the
`homelab-user` SSH role for principal `sandbox`:

```sh
ssh-keygen -t ed25519 -f ~/.ssh/code-sandbox -N ''
# Use an OpenBao token that can update ssh-client-signer/sign/homelab-user.
bao write -field=signed_key ssh-client-signer/sign/homelab-user \
  public_key="$(cat ~/.ssh/code-sandbox.pub)" \
  valid_principals=sandbox ttl=8h > ~/.ssh/code-sandbox-cert.pub
```

The role allows a maximum TTL of 8 hours, so re-sign the key when the
certificate expires. Add to `~/.ssh/config` on the workstation (adjust the
address if DHCP moves):

```sshconfig
Host code-sandbox
    HostName 10.8.10.29
    User sandbox
    IdentityFile ~/.ssh/code-sandbox
    CertificateFile ~/.ssh/code-sandbox-cert.pub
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
