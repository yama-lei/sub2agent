# sub2agentd: the server, bubblewrap and the vendor CLIs it runs, and the
# client for every platform, which it hands out (/install.sh, /install.ps1).
#
#   docker build -t sub2agentd .
#
# A host too small to compile Go (the Tencent box has 2 GB of RAM shared
# with other services) builds the binaries elsewhere and passes them in:
#
#   CGO_ENABLED=0 go build -o bin/sub2agentd ./cmd/sub2agentd && make clients
#   docker build --build-arg BIN_STAGE=prebuilt -t sub2agentd .
#
# A release image takes the binaries `make dist` put under dist/release, for
# the architecture being built, so it ships the very files the GitHub Release
# and npm carry:
#
#   make dist VERSION=X.Y.Z
#   docker buildx build --build-arg BIN_STAGE=release --platform linux/amd64 .
#
# bwrap needs user namespaces in the container: run it with
# seccomp/apparmor/systempaths unconfined (deploy/docker/compose.yaml).
ARG BIN_STAGE=build

# Keep in step with GO_VERSION in .github/workflows/ci.yml.
FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=0.0.0-dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -buildid= -X main.version=${VERSION}" -o /out/sub2agentd ./cmd/sub2agentd
RUN set -e; for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
      os=${t%/*}; arch=${t#*/}; ext=; [ "$os" = windows ] && ext=.exe; \
      GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -buildid= -X main.version=${VERSION}" \
        -o /out/clients/sub2agent-$os-$arch$ext ./cmd/sub2agent; \
    done

FROM scratch AS prebuilt
COPY bin/sub2agentd /out/sub2agentd
COPY bin/clients /out/clients

FROM scratch AS release
ARG TARGETARCH
COPY dist/release/sub2agentd-linux-${TARGETARCH} /out/sub2agentd
COPY dist/release/sub2agent-* /out/clients/

FROM ${BIN_STAGE} AS bin

# Node for the npm-shipped CLIs, taken from the official image of the same
# Debian release as the runtime below.
FROM node:25-trixie-slim AS node

FROM debian:13-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends bubblewrap ca-certificates curl git libatomic1 ripgrep procps \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 65532 sub2agent \
    && useradd -u 65532 -g sub2agent -d /data -M -s /usr/sbin/nologin sub2agent

COPY --link --from=node /usr/local/bin/node /usr/local/bin/node
COPY --link --from=node /usr/local/lib/node_modules/npm /usr/local/lib/node_modules/npm
# node 25+ links libatomic.so.1 (installed above): fail here, not at the
# npm install below, when a node bump needs another shared library.
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx \
    && node --version && npm --version

# The vendor CLIs. Everything under /usr and /opt is bound read-only into
# each session's sandbox, so they are installed there, never under a HOME.
# agy has no public Linux package: mount its binary at /opt/agy/agy.
ARG CODEX_VERSION=latest
ARG PI_VERSION=latest
# claude-agent-acp serves `sub acp claude` (pinned: the server injects
# options it reads from _meta.claudeCode.options).
ARG CLAUDE_AGENT_ACP_VERSION=0.99.1
RUN npm install -g --no-fund --no-audit \
      "@openai/codex@${CODEX_VERSION}" "@earendil-works/pi-coding-agent@${PI_VERSION}" \
      "@agentclientprotocol/claude-agent-acp@${CLAUDE_AGENT_ACP_VERSION}" \
    && npm cache clean --force
# Claude Code's official installer puts a native binary under the
# installing user's HOME; copy the binary itself into /usr/local/bin.
RUN curl -fsSL https://claude.ai/install.sh | HOME=/tmp/claude-install bash \
    && install -m 0755 "$(readlink -f /tmp/claude-install/.local/bin/claude)" /usr/local/bin/claude \
    && rm -rf /tmp/claude-install \
    && claude --version

COPY --link --from=bin /out/sub2agentd /usr/local/bin/sub2agentd
COPY --link --from=bin /out/clients /usr/local/share/sub2agent/clients
COPY deploy/docker/sub2agentd.toml /etc/sub2agent/config.toml

RUN mkdir -p /data /opt/agy && chown sub2agent:sub2agent /data
USER sub2agent
ENV HOME=/data DISABLE_AUTOUPDATER=1 NPM_CONFIG_UPDATE_NOTIFIER=false
VOLUME /data
EXPOSE 8443 8444
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:8443/healthz"]
ENTRYPOINT ["sub2agentd"]
CMD ["serve", "--config", "/etc/sub2agent/config.toml"]
