# Protocol test fixtures

The Go server tests use the peer package to exercise WSS, reconnects, ACP and transcript synchronization over loopback. The Rust test suite also checks its terminal renderer and local tool policy against these reference implementations. These packages expose no client command and do not ship in the server or the Rust client.

Run the server tests with `go test ./...` and the Rust client tests with `make check-rust`.
