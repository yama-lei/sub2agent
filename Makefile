.PHONY: build build-server build-client test vet clean

BIN_DIR := bin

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

vet:
	go vet ./...

clean:
	rm -rf $(BIN_DIR) dist
