package launcher

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/yama-lei/sub2agent/internal/client"
)

// healthURL maps the configured server to its GET /healthz address.
func healthURL(server string) (string, error) {
	ws, err := client.SessionURL(server)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(ws)
	if err != nil {
		return "", err
	}
	if u.Scheme == "wss" {
		u.Scheme = "https"
	} else {
		u.Scheme = "http"
	}
	u.Path, u.RawQuery, u.Fragment = "/healthz", "", ""
	return u.String(), nil
}

// serverHost is the host:port shown in the header, or "" for a bad address.
func serverHost(server string) string {
	ws, err := client.SessionURL(server)
	if err != nil {
		return ""
	}
	u, err := url.Parse(ws)
	if err != nil {
		return ""
	}
	return u.Host
}

// checkHealth asks the server's /healthz, through the same proxy settings
// the session dial uses, giving up after 3 seconds.
func checkHealth(ctx context.Context, server string) error {
	addr, err := healthURL(server)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return err
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
