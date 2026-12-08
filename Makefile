.PHONY: build build-server build-client test test-live vet fmt-check cross check clean

BIN_DIR := bin

# The client ships everywhere; the server needs PTYs + bubblewrap and is Linux-only.
CLIENT_TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
SERVER_TARGETS := linux/amd64 linux/arm64

build: build-server build-client

build-server:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -o $(BIN_DIR)/sub2agentd ./cmd/sub2agentd

build-client:
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build -o $(BIN_DIR)/sub2agent ./cmd/sub2agent
	ln -sf sub2agent $(BIN_DIR)/sub

test:
	go test -race ./...

# Live tests spend real upstream account quota; they are opt-in.
test-live:
	go test -tags live -count=1 -v -timeout 30m ./...

vet:
	go vet ./...
	GOOS=windows go vet ./cmd/sub2agent/... ./internal/client/... ./internal/tools/...
	GOOS=darwin go vet ./cmd/sub2agent/... ./internal/client/... ./internal/tools/...

fmt-check:
	@out="$$(gofmt -l $$(git ls-files '*.go'))"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

cross:
	@set -e; for t in $(CLIENT_TARGETS); do \
	  echo "client $$t"; \
	  GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/sub2agent; \
	done; \
	for t in $(SERVER_TARGETS); do \
	  echo "server $$t"; \
	  GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -o /dev/null ./cmd/sub2agentd; \
	done

check: fmt-check vet test cross

clean:
	rm -rf $(BIN_DIR) dist
