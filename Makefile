.PHONY: help build build-server build-client clients dist npm-packages npm-smoke \
	install install-client install-server uninstall \
	test test-live vet fmt-check cross check clean

# `make` alone prints the commands below and the variables they take.
.DEFAULT_GOAL := help

BIN_DIR := bin

# A release tag vX.Y.Z builds version X.Y.Z; anything else is a dev build
# named after the commit. -buildid= and -trimpath make the binaries
# reproducible, so the GitHub Release, npm and the image carry equal bytes.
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

build-client: ## Build the client: bin/sub2agent and the bin/sub link
	mkdir -p $(BIN_DIR)
	$(GOBUILD) -o $(BIN_DIR)/sub2agent ./cmd/sub2agent
	ln -sf sub2agent $(BIN_DIR)/sub

# Client binaries for every platform, as sub2agentd's client_dir serves them
# (sub2agent-OS-ARCH[.exe]).
CLIENT_DIR := $(BIN_DIR)/clients
clients: ## Build the client for every platform into bin/clients/
	mkdir -p $(CLIENT_DIR)
	@set -e; for t in $(CLIENT_TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ "$$os" = windows ] && ext=.exe; \
	  echo "client $$t"; \
	  GOOS=$$os GOARCH=$$arch $(GOBUILD) -o $(CLIENT_DIR)/sub2agent-$$os-$$arch$$ext ./cmd/sub2agent; \
	done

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
	cp $(CLIENT_DIR)/* $(DIST)/release/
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

test: ## Run the tests with the race detector
	go test -race ./...

# Live tests spend real upstream account quota; they are opt-in.
test-live: ## Run live tests against real vendor accounts (spends quota)
	go test -tags live -count=1 -v -timeout 30m ./...

vet: ## go vet for linux, windows and darwin
	go vet ./...
	GOOS=windows go vet ./cmd/sub2agent/... ./internal/client/... ./internal/tools/...
	GOOS=darwin go vet ./cmd/sub2agent/... ./internal/client/... ./internal/tools/...

fmt-check: ## Fail if any Go file needs gofmt
	@out="$$(gofmt -l $$(git ls-files '*.go'))"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

cross: ## Compile the client and server for every target platform
	@set -e; for t in $(CLIENT_TARGETS); do \
	  echo "client $$t"; \
	  GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/sub2agent; \
	done; \
	for t in $(SERVER_TARGETS); do \
	  echo "server $$t"; \
	  GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/sub2agentd; \
	done

check: fmt-check vet test cross ## Everything above but live tests: run before committing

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
