package launcher

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// TestUsageTabShowsAccountQuotaAndAdminReadsItNow pins the quota section:
// each account's windows from GET /v1/quota, and u (an admin key) asking
// POST /v1/quota/refresh and showing its answer.
func TestUsageTabShowsAccountQuotaAndAdminReadsItNow(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	const key = "sub_k_quota0123456"
	reset := time.Now().Add(3*time.Hour + 30*time.Second).Unix()
	before := proto.QuotaResponse{Accounts: []proto.AccountQuota{
		{Agent: "claude", Account: "claude-1", ReadAt: time.Now().Add(-20 * time.Minute).Unix(),
			Windows: []proto.QuotaWindow{{Name: "5h", UsedPercent: 28, ResetsAt: reset}, {Name: "weekly", UsedPercent: 51}}},
		{Agent: "agy", Account: "agy-1"},
	}}
	after := proto.QuotaResponse{Accounts: []proto.AccountQuota{
		{Agent: "claude", Account: "claude-1", ReadAt: time.Now().Unix(), Windows: []proto.QuotaWindow{{Name: "5h", UsedPercent: 64}}},
		{Agent: "agy", Account: "agy-1", ReadAt: time.Now().Unix(), Windows: []proto.QuotaWindow{{Group: "Gemini Models", Name: "weekly", UsedPercent: 99.6}}},
	}}
	var reads atomic.Int32
	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("GET "+proto.MePath, func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			_ = json.NewEncoder(w).Encode(proto.MeResponse{User: "root", Admin: true})
		}
	})
	mux.HandleFunc("GET "+proto.UsagePath, func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			_ = json.NewEncoder(w).Encode(proto.UsageResponse{})
		}
	})
	mux.HandleFunc("GET "+proto.QuotaPath, func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			_ = json.NewEncoder(w).Encode(before)
		}
	})
	mux.HandleFunc("POST "+proto.QuotaRefreshPath, func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			reads.Add(1)
			_ = json.NewEncoder(w).Encode(after)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	path := writeConfig(t, func(c *config.ClientConfig) { c.Server, c.Token = "ws"+strings.TrimPrefix(srv.URL, "http"), key })
	tm := startTerm(t, Options{ConfigPath: path, Launch: noLaunch(t),
		Me: client.FetchMe, Usage: client.FetchUsage, Quota: client.FetchQuota, RefreshQuota: client.RefreshQuota})
	tm.waitFor("1 Launch")
	tm.press("3")
	tm.waitFor("Account quota")
	tm.waitFor("read 20m ago")
	tm.waitFor("28%  resets in 3h00m")
	tm.waitFor("not read yet")
	tm.waitFor("u read quotas now")
	tm.press("u")
	tm.waitFor("64%")
	tm.waitFor("gemini weekly")
	tm.press("q")
	tm.wait()
	if n := reads.Load(); n != 1 {
		t.Fatalf("%d read-now requests, want 1", n)
	}
}
