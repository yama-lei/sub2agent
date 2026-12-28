# sub2agentd: the server, bubblewrap and the vendor CLIs it runs, and the
# client for every platform, which it hands out (/install.sh, /install.ps1).
#
#   docker build -t sub2agentd .
#
# A host too small to compile the server and six Rust clients can build
# the binaries elsewhere and pass them in:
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

# Keep the Rust version in sync with client/rust-toolchain.toml and the Zig
# tools with ci.yml. The release and prebuilt stages skip both toolchains.
FROM --platform=$BUILDPLATFORM rust:1.100.0-trixie AS clients
WORKDIR /src
ARG ZIG_VERSION=0.15.2
ARG CARGO_ZIGBUILD_VERSION=0.23.0
RUN set -eu; \
    case "$(uname -m)" in \
      x86_64) sha=02aa270f183da276e5b5920b1dac44a63f1a49e55050ebde3aecc9eb82f93239 ;; \
      aarch64) sha=958ed7d1e00d0ea76590d27666efbf7a932281b3d7ba0c6b01b0ff26498f667f ;; \
      *) echo "Unsupported Rust builder architecture" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://ziglang.org/download/${ZIG_VERSION}/zig-$(uname -m)-linux-${ZIG_VERSION}.tar.xz" -o /tmp/zig.tar.xz; \
    echo "$sha  /tmp/zig.tar.xz" | sha256sum -c -; \
    mkdir /opt/zig; tar -xJf /tmp/zig.tar.xz --strip-components=1 -C /opt/zig; rm /tmp/zig.tar.xz; \
    cargo install --locked "cargo-zigbuild@${CARGO_ZIGBUILD_VERSION}"
ENV PATH="/opt/zig:$PATH"
COPY Makefile ./
COPY scripts/darwin-sdk.sh ./scripts/
RUN scripts/darwin-sdk.sh bin/macos-sdk
COPY client ./client
ARG VERSION=0.0.0-dev
RUN make clients VERSION="$VERSION"

# Keep in step with GO_VERSION in .github/workflows/ci.yml.
FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=0.0.0-dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -buildid= -X main.version=${VERSION}" -o /out/sub2agentd ./cmd/sub2agentd
COPY --from=clients /src/bin/clients /out/clients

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
ARG CODEX_VERSION=0.179.0
ARG PI_VERSION=1.8.0
ARG PI_ACP_VERSION=0.0.36
ARG OPENCODE_VERSION=1.19.6
# claude-agent-acp serves `sub acp claude` (pinned: the server injects
# options it reads from _meta.claudeCode.options).
ARG CLAUDE_AGENT_ACP_VERSION=0.99.1
RUN npm install -g --no-fund --no-audit \
      "@openai/codex@${CODEX_VERSION}" "@earendil-works/pi-coding-agent@${PI_VERSION}" \
      "pi-acp@${PI_ACP_VERSION}" "opencode-ai@${OPENCODE_VERSION}" \
      "@agentclientprotocol/claude-agent-acp@${CLAUDE_AGENT_ACP_VERSION}" \
    && npm cache clean --force && opencode --version
# Standalone OMP includes its Bun runtime. Pin both release assets.
ARG TARGETARCH
RUN case "$TARGETARCH" in \
      amd64) arch=x64; sum=677e13a5741fbb7b5485799f90e2c5493d3aec9cc22ccb98bd8fe81cdac344e7 ;; \
      arm64) arch=arm64; sum=ec7a53418562a4975026276d9c6750a81cf1cc2570071a5def56a0110afe6566 ;; \
      *) exit 1 ;; esac \
    && curl -fsSL --retry 3 "https://github.com/can1357/oh-my-pi/releases/download/v19.4.11/omp-linux-$arch" -o /tmp/omp \
    && echo "$sum  /tmp/omp" | sha256sum -c - \
    && install -m 0755 /tmp/omp /usr/local/bin/omp && rm /tmp/omp
# Claude Code's official installer puts a native binary under the
# installing user's HOME; copy the binary itself into /usr/local/bin.
RUN curl -fsSL https://claude.ai/install.sh | HOME=/tmp/claude-install bash \
    && install -m 0755 "$(readlink -f /tmp/claude-install/.local/bin/claude)" /usr/local/bin/claude \
    && rm -rf /tmp/claude-install \
    && claude --version

# Build contexts unpacked with umask 077 must still work as the service user.
COPY --link --chmod=0755 --from=bin /out/sub2agentd /usr/local/bin/sub2agentd
COPY --link --chmod=0755 --from=bin /out/clients /usr/local/share/sub2agent/clients
COPY --chmod=0644 LICENSE THIRD_PARTY_NOTICES /usr/local/share/sub2agent/
# COPY --chmod creates a missing parent directory with the file's mode, so
# create this one explicitly or the service user cannot traverse it.
RUN install -d -m 0755 /etc/sub2agent
COPY --chmod=0644 deploy/docker/sub2agentd.toml /etc/sub2agent/config.toml

RUN mkdir -p /data /opt/agy && chown sub2agent:sub2agent /data
USER sub2agent
ENV HOME=/data DISABLE_AUTOUPDATER=1 NPM_CONFIG_UPDATE_NOTIFIER=false
VOLUME /data
EXPOSE 8443 8444
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:8443/healthz"]
ENTRYPOINT ["sub2agentd"]
CMD ["serve", "--config", "/etc/sub2agent/config.toml"]
