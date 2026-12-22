.PHONY: help build build-server build-client clients clients-rust dist npm-packages npm-smoke \
	install install-client install-server uninstall \
	test test-live vet fmt-check cross cross-rust check check-rust clean

# `make` alone prints the commands below and the variables they take.
.DEFAULT_GOAL := help

BIN_DIR := bin

# A release tag vX.Y.Z builds version X.Y.Z; anything else is a dev build
# named after the commit. All distribution channels use the same artifacts.
VERSION ?= $(shell v=$$(git describe --tags --exact-match --match 'v[0-9]*' 2>/dev/null); \
  if [ -n "$$v" ]; then echo "$${v#v}"; else echo "0.0.0-dev.g$$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"; fi)
LDFLAGS := -s -w -buildid= -X main.version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)"

# Where `make install` puts the commands: $(DESTDIR)$(PREFIX)/bin.
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin
DESTDIR ?=
# Only the copy runs as root, and only when the target is not writable.
SUDO ?= $(shell d='$(DESTDIR)$(BINDIR)'; while [ ! -e "$$d" ]; do d=$$(dirname "$$d"); done; \
  [ -w "$$d" ] || echo sudo)
GOOS_HOST := $(shell go env GOOS 2>/dev/null)

# The client ships everywhere; the server needs PTYs + bubblewrap and is Linux-only.
CLIENT_TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
SERVER_TARGETS := linux/amd64 linux/arm64

##@ Build

build: build-server build-client ## Build sub2agentd and the client (sub, sub2agent) into bin/

build-server: ## Build the server: bin/sub2agentd
	mkdir -p $(BIN_DIR)
	$(GOBUILD) -o $(BIN_DIR)/sub2agentd ./cmd/sub2agentd

# Only native Rust and the pinned workspace toolchain are needed here.
# Replace the file, so a running Host can finish with its old executable.
build-client: ## Build the Rust client into bin/sub2agent and bin/sub
	mkdir -p $(BIN_DIR)
	cd client && SUB2AGENT_VERSION=$(VERSION) CARGO_TARGET_DIR="$(RUST_TARGET_DIR)" \
	  cargo build --locked --release -p sub --bin sub-next
	install -m 0755 "$(RUST_TARGET_DIR)/release/sub-next$(EXE)" $(BIN_DIR)/sub2agent
	ln -sf sub2agent $(BIN_DIR)/sub

# Client binaries for every platform, as sub2agentd's client_dir serves them
# (sub2agent-OS-ARCH[.exe]).
CLIENT_DIR := $(BIN_DIR)/clients
clients: clients-rust ## Build the six Rust clients in bin/clients/

# The Rust client, cross-compiled by cargo-zigbuild: zig is the C compiler
# and linker (ring has C and assembly). Linux builds are static (musl).
# Windows on arm64 takes the LLVM-based gnullvm target because
# mingw has no arm64 port. The macOS targets also need SDK stubs.
RUST_TARGET_linux_amd64   := x86_64-unknown-linux-musl
RUST_TARGET_linux_arm64   := aarch64-unknown-linux-musl
RUST_TARGET_darwin_amd64  := x86_64-apple-darwin
RUST_TARGET_darwin_arm64  := aarch64-apple-darwin
RUST_TARGET_windows_amd64 := x86_64-pc-windows-gnu
RUST_TARGET_windows_arm64 := aarch64-pc-windows-gnullvm
EXE := $(if $(filter Windows_NT,$(OS)),.exe,)
RUST_TARGET_DIR := $(abspath $(or $(CARGO_TARGET_DIR),client/target))
# Source paths in panic messages name the build machine's folders (and its
# user): map them to fixed names, so the binaries leak nothing and builds in
# different places can match, as -trimpath does for Go.
RUST_FLAGS := --remap-path-prefix=$(CURDIR)/client=client \
  --remap-path-prefix=$(or $(CARGO_HOME),$(HOME)/.cargo)=cargo

clients-rust:
	@command -v cargo-zigbuild >/dev/null && command -v zig >/dev/null || \
	  { echo "Cross-building the Rust client needs cargo-zigbuild and zig on PATH"; exit 1; }
	mkdir -p $(CLIENT_DIR)
	cd client && rustup target add $(foreach t,$(subst /,_,$(CLIENT_TARGETS)),$(RUST_TARGET_$(t)))
	@set -e; \
	if [ -n "$(filter darwin/%,$(CLIENT_TARGETS))" ]; then \
	  sdk=$$(scripts/darwin-sdk.sh "$(BIN_DIR)/macos-sdk"); \
	fi; \
	$(foreach t,$(subst /,_,$(CLIENT_TARGETS)),\
	  os=$(word 1,$(subst _, ,$(t))); arch=$(word 2,$(subst _, ,$(t))); rt=$(RUST_TARGET_$(t)); \
	  ext=; [ "$$os" = windows ] && ext=.exe; \
	  echo "client $$os/$$arch ($$rt)"; \
	  (if [ "$$os" = darwin ]; then export SDKROOT="$$sdk"; else unset SDKROOT; fi; \
	    cd client && SUB2AGENT_VERSION=$(VERSION) CARGO_TARGET_DIR="$(RUST_TARGET_DIR)" RUSTFLAGS='$(RUST_FLAGS)' \
	    cargo zigbuild --locked --release -p sub --bin sub-next --target $$rt); \
	  cp "$(RUST_TARGET_DIR)/$$rt/release/sub-next$$ext" $(CLIENT_DIR)/sub2agent-$$os-$$arch$$ext;)

##@ Release

# Everything one release ships, under dist/: the server for each Linux
# architecture (the image takes these), the clients, SHA256SUMS over all of
# them, and the npm packages built from the same client files.
DIST := dist
dist: clients ## Build all release files: dist/release (+SHA256SUMS) and dist/npm
	rm -rf $(DIST) && mkdir -p $(DIST)/release
	@set -e; for t in $(SERVER_TARGETS); do \
	  echo "server $$t"; \
	  GOOS=$${t%/*} GOARCH=$${t#*/} $(GOBUILD) -o $(DIST)/release/sub2agentd-$${t%/*}-$${t#*/} ./cmd/sub2agentd; \
	done
	@set -e; for t in $(CLIENT_TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ "$$os" = windows ] && ext=.exe; \
	  cp $(CLIENT_DIR)/sub2agent-$$os-$$arch$$ext $(DIST)/release/; \
	done
	cp LICENSE THIRD_PARTY_NOTICES $(DIST)/release/
	cd $(DIST)/release && sha256sum * > SHA256SUMS
	node npm/build.mjs --version $(VERSION) --clients $(CLIENT_DIR) --out $(DIST)/npm

npm-packages: clients ## Lay out the npm packages in dist/npm
	node npm/build.mjs --version $(VERSION) --clients $(CLIENT_DIR) --out $(DIST)/npm

# Installs the packed npm packages into a throwaway prefix and runs the
# commands, as a user's `npm i -g sub2agent` would.
npm-smoke: npm-packages ## Install the npm packages in a temp prefix and run them
	scripts/npm-smoke.sh $(DIST)/npm

##@ Install

install: ## Install the client, plus sub2agentd on Linux, into BINDIR
ifeq ($(GOOS_HOST),linux)
install: install-client install-server
else
install: install-client
endif

install-client: build-client ## Install sub2agent and the sub link into BINDIR
	$(SUDO) install -d '$(DESTDIR)$(BINDIR)'
	$(SUDO) install -m 0755 $(BIN_DIR)/sub2agent '$(DESTDIR)$(BINDIR)/sub2agent'
	$(SUDO) ln -sf sub2agent '$(DESTDIR)$(BINDIR)/sub'
	@case ":$$PATH:" in *':$(BINDIR):'*) ;; *) echo "note: $(BINDIR) is not on PATH";; esac

install-server: build-server ## Install sub2agentd into BINDIR (Linux only)
	@[ "$(GOOS_HOST)" = linux ] || { echo "sub2agentd runs on Linux only"; exit 1; }
	$(SUDO) install -d '$(DESTDIR)$(BINDIR)'
	$(SUDO) install -m 0755 $(BIN_DIR)/sub2agentd '$(DESTDIR)$(BINDIR)/sub2agentd'

uninstall: ## Remove what install put into BINDIR
	$(SUDO) rm -f '$(DESTDIR)$(BINDIR)/sub' '$(DESTDIR)$(BINDIR)/sub2agent' '$(DESTDIR)$(BINDIR)/sub2agentd'

##@ Check

test: build-client ## Test the server and the installer with the native Rust client
	SUB2AGENT_INSTALL_CLIENT="$(abspath $(BIN_DIR))/sub2agent" go test -race ./...

# Live tests spend real upstream account quota; they are opt-in.
test-live: ## Run live tests against real vendor accounts (spends quota)
	go test -tags live -count=1 -v -timeout 30m ./...

vet: ## Run go vet on the server and test packages
	go vet ./...

fmt-check: ## Fail if any Go file needs gofmt
	@out="$$(gofmt -l $$(git ls-files '*.go'))"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

cross: ## Cross-compile the Go server for both Linux targets
	@set -e; for t in $(SERVER_TARGETS); do \
	  echo "server $$t"; \
	  GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/sub2agentd; \
	done

cross-rust: clients-rust ## Cross-compile the Rust client for all six release targets

check-rust: ## Format, lint and test the Rust client in client/
	cd client && cargo fmt --all --check
	cd client && cargo clippy --locked --all-targets -- -D warnings
	cd client && cargo test --locked

check: fmt-check vet test cross check-rust ## Local checks without live tests or the Zig toolchain

##@ Other

clean: ## Remove bin/ and dist/
	rm -rf $(BIN_DIR) dist

help: ## Show this help
	@printf 'Usage: make <command> [VARIABLE=value ...]\n'
	@awk 'BEGIN { FS = ":.*## " } \
	  /^##@ / { printf "\n%s:\n", substr($$0, 5) } \
	  /^[a-zA-Z_-]+:.*## / { if (!seen[$$1]++) printf "  %-15s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
	@printf '\nVariables (current value):\n'
	@printf '  %-15s %s\n' \
	  VERSION  "version stamped into binaries and packages ($(VERSION))" \
	  PREFIX   "install prefix ($(PREFIX))" \
	  BINDIR   "install directory ($(BINDIR))" \
	  DESTDIR  "staging root prepended to BINDIR, for packagers ($(or $(DESTDIR),empty))" \
	  SUDO     "runs the install copy; auto: sudo when BINDIR is not writable ($(or $(SUDO),none))"
	@printf '\nExamples:\n'
	@printf '  make install                         # client + server into ~/.local/bin\n'
	@printf '  make install PREFIX=/usr/local       # builds as you, copies with sudo\n'
	@printf '  make dist VERSION=0.1.0              # release files for v0.1.0\n'
