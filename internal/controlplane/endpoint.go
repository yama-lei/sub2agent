package controlplane

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// An API-key account may be pointed at a custom endpoint (a relay, a
// gateway, a self-hosted proxy of the vendor's API). The address is kept in
// the vendor's own base-URL variable, next to the key, so it travels with
// the account to every session; Codex additionally reads it from its
// seeded config.toml (internal/sandbox).
//
// EndpointEnv is the variable that holds the endpoint of an agent's API key
// account. Empty means the agent has no such setting.
func EndpointEnv(agent string) string {
	switch agent {
	case "codex":
		return "OPENAI_BASE_URL"
	case "claude":
		return "ANTHROPIC_BASE_URL"
	}
	return ""
}

// EndpointEnvKeys are all the endpoint variables: replacing an account's API
// key keeps them unless the new sign-in names its own (SaveSignIn).
var EndpointEnvKeys = []string{"OPENAI_BASE_URL", "ANTHROPIC_BASE_URL"}

// NormalizeEndpoint validates a custom API endpoint and returns it in the
// form it is stored: https, or http only to this machine, with no trailing
// slash. An empty endpoint is the vendor's own and stays empty.
//
// The endpoint is where every request of the account goes, its API key
// included, so plain http to another host is refused outright rather than
// quietly leaking the key.
func NormalizeEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("the endpoint must be an http:// or https:// URL")
	}
	if u.User != nil {
		return "", errors.New("the endpoint must not carry a user name or password")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the endpoint must be a base URL, without a query or fragment")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", fmt.Errorf("endpoint %q is not TLS: refusing to send an API key in the clear; use https://", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String(), nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
