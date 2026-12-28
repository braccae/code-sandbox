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

LABEL org.opencontainers.image.title="code-sandbox" \
      org.opencontainers.image.description="AlmaLinux DX bootc image with the sandbox-mcp coding sandbox service" \
      org.opencontainers.image.source="https://github.com/braccae/code-sandbox" \
      org.opencontainers.image.base.name="${BASE_IMAGE}"

ENTRYPOINT [ "/sbin/init" ]
