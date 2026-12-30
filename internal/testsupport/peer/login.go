package peer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// secretURL is the https address of path beside the session endpoint, for
// requests that carry the password or transcripts.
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

// EnableSync turns cloud sync on for the login key token.
func EnableSync(ctx context.Context, server, token, password string) error {
	addr, err := secretURL(server, proto.SyncPath)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(proto.SyncRequest{Password: password})
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cloud sync: %s: %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	return nil
}
