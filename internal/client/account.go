package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// ErrNoAccountData is a server without /v1/me and /v1/usage (an older
// sub2agentd, or a control plane that keeps no usage).
var ErrNoAccountData = errors.New("this server does not report usage")

// accountURL is path on the same host and scheme the session dials: the
// key already goes there, so reading the account adds no exposure.
func accountURL(server, path string) (string, error) {
	s, err := SessionURL(server)
	if err != nil {
		return "", err
	}
	u, _ := url.Parse(s)
	if u.Scheme == "wss" {
		u.Scheme = "https"
	} else {
		u.Scheme = "http"
	}
	u.Path = strings.TrimSuffix(u.Path, SessionPath) + path
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

func getAccount(ctx context.Context, server, token, path string, query url.Values, out any) error {
	return callAccount(ctx, http.MethodGet, server, token, path, query, nil, 10*time.Second, out)
}

func callAccount(ctx context.Context, method, server, token, path string, query url.Values, body any, timeout time.Duration, out any) error {
	if token == "" {
		return fmt.Errorf("no API token: run `sub init` first")
	}
	addr, err := accountURL(server, path)
	if err != nil {
		return err
	}
	if len(query) > 0 {
		addr += "?" + query.Encode()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, addr, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return fmt.Errorf("the server refused the API token")
	case http.StatusForbidden:
		return fmt.Errorf("%s", strings.TrimSpace(string(raw)))
	case http.StatusNotFound:
		return ErrNoAccountData
	default:
		return fmt.Errorf("%s: %s: %s", path, resp.Status, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// FetchMe reads GET /v1/me: who the key belongs to, today's spend against
// the budget, and which agents it may run.
func FetchMe(ctx context.Context, server, token string) (*proto.MeResponse, error) {
	var out proto.MeResponse
	if err := getAccount(ctx, server, token, proto.MePath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FetchUsage reads GET /v1/usage?days=N for the key's owner.
func FetchUsage(ctx context.Context, server, token string, days int) (*proto.UsageResponse, error) {
	if days < 1 || days > proto.UsageMaxDays {
		return nil, fmt.Errorf("days: want 1 to %d", proto.UsageMaxDays)
	}
	var out proto.UsageResponse
	q := url.Values{"days": {strconv.Itoa(days)}}
	if err := getAccount(ctx, server, token, proto.UsagePath, q, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FetchQuota reads GET /v1/quota: the last quota reading of the accounts
// of the agents the key may run.
func FetchQuota(ctx context.Context, server, token string) (*proto.QuotaResponse, error) {
	var out proto.QuotaResponse
	if err := getAccount(ctx, server, token, proto.QuotaPath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RefreshQuota asks POST /v1/quota/refresh (an admin key) to read the
// accounts' quotas now, each with its agent's own CLI, and waits for them.
func RefreshQuota(ctx context.Context, server, token string, req proto.QuotaRefreshRequest) (*proto.QuotaResponse, error) {
	var out proto.QuotaResponse
	if err := callAccount(ctx, http.MethodPost, server, token, proto.QuotaRefreshPath, nil, req, 4*time.Minute, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
