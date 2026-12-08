package netproxy

import (
	"strings"
	"testing"
)

func TestMaybeWrap(t *testing.T) {
	u, clean, err := MaybeWrap("")
	if err != nil || u != "" {
		t.Fatalf("empty proxy: u=%q err=%v", u, err)
	}
	clean()

	u, clean, err = MaybeWrap("http://127.0.0.1:8080")
	if err != nil || u != "http://127.0.0.1:8080" {
		t.Fatalf("http proxy: u=%q err=%v", u, err)
	}
	clean()

	if _, _, err := MaybeWrap("ftp://1.2.3.4:21"); err == nil {
		t.Fatal("expected error for unsupported scheme")
	}

	u, clean, err = MaybeWrap("socks5://user:pass@127.0.0.1:1080")
	if err != nil {
		t.Fatalf("socks5 wrap: %v", err)
	}
	defer clean()
	if !strings.HasPrefix(u, "http://127.0.0.1:") {
		t.Fatalf("expected loopback http bridge URL, got %q", u)
	}
}
