package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TranscriptKeyPath is the server endpoint that turns the portal password
// into this user's transcript key (dev-docs/spec.md §7.2).
const TranscriptKeyPath = "/v1/transcript-key"

// transcriptKeyURL is the https address beside the session endpoint of
// server. The password is sent there, so plain http is refused unless the
// server is this machine.
func transcriptKeyURL(server string) (string, error) {
	return secretURL(server, TranscriptKeyPath)
}

// secretURL is the https address of path beside the session endpoint, for
// requests that carry the password or the transcript key.
func secretURL(server, path string) (string, error) {
	s, err := SessionURL(server)
	if err != nil {
		return "", err
	}
	u, _ := url.Parse(s)
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("server %q is not TLS (ws://): refusing to send secrets; use wss://", server)
		}
		u.Scheme = "http"
	}
	u.Path = strings.TrimSuffix(u.Path, SessionPath) + path
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

// FetchTranscriptKey asks the server for the transcript key the portal
// password derives. The key, not the password, is what `sub login` saves.
func FetchTranscriptKey(ctx context.Context, server, token, password string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("no API token: run `sub init` first")
	}
	addr, err := transcriptKeyURL(server)
	if err != nil {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{"password": password})
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return "", fmt.Errorf("the server refused the API token")
	case http.StatusForbidden:
		return "", fmt.Errorf("the server refused the password: %s", strings.TrimSpace(string(raw)))
	case http.StatusNotFound:
		return "", fmt.Errorf("this server does not keep transcripts")
	default:
		return "", fmt.Errorf("transcript key: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("transcript key: %w", err)
	}
	if k, err := base64.StdEncoding.DecodeString(out.Key); err != nil || len(k) != 32 {
		return "", fmt.Errorf("transcript key: the server sent no valid key")
	}
	return out.Key, nil
}
