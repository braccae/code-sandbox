# code-sandbox bootc image: sandbox-mcp layered onto the homelab AlmaLinux DX image.
# Build and push via .github/workflows/container.yml; switch a VM with:
#   sudo bootc switch ghcr.io/braccae/code-sandbox:latest && sudo systemctl reboot
ARG BASE_IMAGE=ghcr.io/braccae/alma:dx
ARG GO_IMAGE=golang:1.27.3-bookworm

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOFLAGS=-trimpath go build -ldflags="-s -w" -o /out/sandbox-mcp ./cmd/sandbox-mcp

FROM ${BASE_IMAGE}
ARG BASE_IMAGE
ARG RUFF_VERSION=0.17.8
ARG BASEDPYRIGHT_VERSION=1.40.3
ARG YAMLLINT_VERSION=1.38.0
ARG GOPLS_VERSION=v0.25.0
ARG ACTIONLINT_VERSION=v1.7.12
ARG STATICCHECK_VERSION=v0.8.2
# TypeScript 6.x is the last JS tsserver line understood by typescript-language-server 6.x;
# TS 7 replaced tsserver with the native Go port and has no lib/tsserver.js.
ARG TYPESCRIPT_VERSION=6.0.3
ARG TYPESCRIPT_LS_VERSION=6.1.0
ARG ESLINT_VERSION=10.17.0
ARG PRETTIER_VERSION=3.10.3
ARG BIOME_VERSION=2.6.12
ARG BASH_LS_VERSION=5.8.1
ARG YAML_LS_VERSION=2.0.0
ARG VSCODE_LS_VERSION=4.10.0
ARG MARKDOWNLINT_VERSION=0.25.0
ARG AST_GREP_VERSION=0.51.4
ARG TREE_SITTER_VERSION=0.27.3

# The binary lives in the immutable /usr tree so bootc upgrades and rollbacks
# move the server and OS toolchain together. State, workspaces, caches, the
# origin bearer token, and OpenBao credentials stay runtime data under /var.
COPY --from=build /out/sandbox-mcp /usr/bin/sandbox-mcp
RUN chmod 0755 /usr/bin/sandbox-mcp

COPY deploy/systemd/sandbox-mcp.service /usr/lib/systemd/system/sandbox-mcp.service
COPY deploy/sysusers/sandbox-mcp.conf /usr/lib/sysusers.d/sandbox-mcp.conf
COPY deploy/tmpfiles/sandbox-mcp.conf /usr/lib/tmpfiles.d/sandbox-mcp.conf
COPY deploy/config.example.json /etc/sandbox-mcp/config.json
RUN chmod 0644 /usr/lib/systemd/system/sandbox-mcp.service /etc/sandbox-mcp/config.json && \
    systemctl enable sandbox-mcp.service

# --- Nix store enabled by default --------------------------------------------
# The dx base ships Nix with nix.mount/nix-daemon.socket disabled. Seed the
# persistent daemon directories and enable both so /nix is a writable persistent
# bind mount from /var/lib/nix on every code-sandbox host; per-workspace Nix
# profiles live in each workspace's private HOME while the store is shared.
RUN mkdir -p /var/lib/nix/var/nix/daemon-socket /var/lib/nix/var/nix/builds && \
    chmod 0755 /var/lib/nix/var/nix/daemon-socket /var/lib/nix/var/nix/builds && \
    systemctl enable nix.mount nix-daemon.socket

# --- Language tooling baked for agents and remote IDE clients ----------------
# Go toolchain + language servers/linters. Go is intentionally baked so Go
# projects can build, test, and use gopls without package installs on the host.
RUN --mount=type=cache,target=/var/cache/dnf \
    dnf install -y --setopt=install_weak_deps=False golang shellcheck gh && \
    dnf clean all
ENV GOBIN=/usr/local/bin GOPATH=/tmp/go GOCACHE=/tmp/go-cache GOTOOLCHAIN=local
RUN --mount=type=cache,target=/tmp/go/pkg/mod \
    go install "golang.org/x/tools/gopls@${GOPLS_VERSION}" && \
    go install "github.com/rhysd/actionlint/cmd/actionlint@${ACTIONLINT_VERSION}" && \
    go install "honnef.co/go/tools/cmd/staticcheck@${STATICCHECK_VERSION}" && \
    rm -rf /tmp/go-cache

# Node-based language servers, linters, formatters, and structural search.
# ast-grep installs both `ast-grep` and `sg`; remove the `sg` shim so it never
# shadows the system shadow-utils `sg` command.
RUN set -eux; \
    mkdir -p /tmp/npm-home /tmp/npm-cache; \
    HOME=/tmp/npm-home npm_config_cache=/tmp/npm-cache \
        npm install -g --prefix /usr/local --no-audit --no-fund --loglevel=error \
        "typescript@${TYPESCRIPT_VERSION}" \
        "typescript-language-server@${TYPESCRIPT_LS_VERSION}" \
        "eslint@${ESLINT_VERSION}" \
        "prettier@${PRETTIER_VERSION}" \
        "@biomejs/biome@${BIOME_VERSION}" \
        "bash-language-server@${BASH_LS_VERSION}" \
        "yaml-language-server@${YAML_LS_VERSION}" \
        "vscode-langservers-extracted@${VSCODE_LS_VERSION}" \
        "markdownlint-cli2@${MARKDOWNLINT_VERSION}" \
        "@ast-grep/cli@${AST_GREP_VERSION}" \
        "tree-sitter-cli@${TREE_SITTER_VERSION}"; \
    rm -f /usr/local/bin/sg; \
    mkdir -p /usr/local/lib/node_modules/typescript-language-server/node_modules; \
    ln -sfn /usr/local/lib/node_modules/typescript \
        /usr/local/lib/node_modules/typescript-language-server/node_modules/typescript; \
    rm -rf /tmp/npm-home /tmp/npm-cache; \
    rm -rf /root/.npm 2>/dev/null || true

# Python linters/type checker installed in isolated uv tool envs under /opt.
RUN UV_TOOL_DIR=/opt/uv-tools UV_TOOL_BIN_DIR=/usr/local/bin UV_CACHE_DIR=/tmp/uv-cache \
        uv tool install --python /usr/bin/python3 "ruff==${RUFF_VERSION}" && \
    UV_TOOL_DIR=/opt/uv-tools UV_TOOL_BIN_DIR=/usr/local/bin UV_CACHE_DIR=/tmp/uv-cache \
        uv tool install --python /usr/bin/python3 "basedpyright==${BASEDPYRIGHT_VERSION}" && \
    UV_TOOL_DIR=/opt/uv-tools UV_TOOL_BIN_DIR=/usr/local/bin UV_CACHE_DIR=/tmp/uv-cache \
        uv tool install --python /usr/bin/python3 "yamllint==${YAMLLINT_VERSION}" && \
    rm -rf /tmp/uv-cache

LABEL org.opencontainers.image.title="code-sandbox" \
      org.opencontainers.image.description="AlmaLinux DX bootc image with the sandbox-mcp coding sandbox service" \
      org.opencontainers.image.source="https://github.com/braccae/code-sandbox" \
      org.opencontainers.image.base.name="${BASE_IMAGE}"

ENTRYPOINT [ "/sbin/init" ]
