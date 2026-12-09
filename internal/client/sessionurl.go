package client

import (
	"fmt"
	"net/url"
	"strings"
)

// SessionPath is where sub2agentd serves sessions.
const SessionPath = "/v1/session"

// SessionURL turns the configured server into the session WebSocket URL.
// A bare address (wss://host, or https://host as copied from a browser)
// gets the session path; a URL that already has a path is used as given.
func SessionURL(server string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil {
		return "", fmt.Errorf("server %q: %w", server, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "ws", "wss":
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("server %q: want a wss:// (or ws://) address", server)
	}
	if u.Host == "" {
		return "", fmt.Errorf("server %q: no host", server)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = SessionPath
	}
	return u.String(), nil
}
