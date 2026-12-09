package client

import "testing"

// The deployment check dialled server = "wss://sub2agent.rayama.site" and
// got "HTTP 404: websocket: bad handshake": the bare server address, as an
// operator writes it, must reach the session endpoint.
func TestBareServerAddressReachesSessionEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"wss://sub2agent.rayama.site":                "wss://sub2agent.rayama.site/v1/session",
		"wss://sub2agent.rayama.site/":               "wss://sub2agent.rayama.site/v1/session",
		"https://sub2agent.rayama.site":              "wss://sub2agent.rayama.site/v1/session",
		"http://127.0.0.1:8443":                      "ws://127.0.0.1:8443/v1/session",
		"ws://127.0.0.1:8443/v1/session":             "ws://127.0.0.1:8443/v1/session",
		"wss://example.com/prefix/v1/session":        "wss://example.com/prefix/v1/session",
		"wss://example.com/v1/session?region=eu":     "wss://example.com/v1/session?region=eu",
		"wss://sub2agent.rayama.site/custom/gateway": "wss://sub2agent.rayama.site/custom/gateway",
	} {
		got, err := SessionURL(in)
		if err != nil || got != want {
			t.Errorf("SessionURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "sub2agent.rayama.site", "ftp://x/", "wss://"} {
		if got, err := SessionURL(bad); err == nil {
			t.Errorf("SessionURL(%q) = %q; want an error", bad, got)
		}
	}
}
