package launcher

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// accountServer answers /v1/me and /v1/usage like sub2agentd, for one key,
// and records the days each usage request asked for.
type accountServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	days []string
}

func startAccountServer(t *testing.T, key string, me proto.MeResponse, usage proto.UsageResponse) *accountServer {
	t.Helper()
	as := &accountServer{}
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
			_ = json.NewEncoder(w).Encode(me)
		}
	})
	mux.HandleFunc("GET "+proto.UsagePath, func(w http.ResponseWriter, r *http.Request) {
		if auth(w, r) {
			as.mu.Lock()
			as.days = append(as.days, r.URL.Query().Get("days"))
			as.mu.Unlock()
			_ = json.NewEncoder(w).Encode(usage)
		}
	})
	as.srv = httptest.NewServer(mux)
	t.Cleanup(as.srv.Close)
	return as
}

func (as *accountServer) server() string { return "ws" + strings.TrimPrefix(as.srv.URL, "http") }

func (as *accountServer) asked() []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	return append([]string(nil), as.days...)
}

func noLaunch(t *testing.T) LaunchFunc {
	return func(context.Context, config.ClientConfig, Choice, io.Writer) (int, error) {
		t.Error("launched")
		return 0, nil
	}
}

// TestUsageTabShowsBudgetDaysAndModels pins that tab 3 reads the key's
// account over HTTP and shows today against the budget, the days, and the
// models; ←→ asks for a longer range.
func TestUsageTabShowsBudgetDaysAndModels(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	const key = "sub_k_usage0123456"
	me := proto.MeResponse{User: "alice", DailyBudgetUSD: 10, SpentTodayUSD: 1.75}
	usage := proto.UsageResponse{
		Days: []proto.UsageDay{
			{Date: "2026-12-09", UsageTotals: proto.UsageTotals{Turns: 1, CostUSD: 0.5}},
			{Date: "2026-12-10", UsageTotals: proto.UsageTotals{Turns: 2, InputTokens: 1500, CostUSD: 1.75}},
		},
		Models: []proto.UsageModel{{Agent: "claude", Model: "opus", UsageTotals: proto.UsageTotals{Turns: 3, CostUSD: 2.25}}},
	}
	as := startAccountServer(t, key, me, usage)
	path := writeConfig(t, func(c *config.ClientConfig) { c.Server, c.Token = as.server(), key })
	tm := startTerm(t, Options{ConfigPath: path, Launch: noLaunch(t), Me: client.FetchMe, Usage: client.FetchUsage})
	tm.waitFor("1 Launch")
	tm.press("3")
	tm.waitFor("$1.75 of $10.00")
	tm.waitFor("claude / opus")
	tm.waitFor("12-10")
	tm.waitFor("total    $2.25")
	tm.press("\x1b[C") // →
	tm.waitFor("Last 30 days")
	tm.press("q")
	tm.wait()
	if got := as.asked(); len(got) < 2 || got[0] != "7" || got[len(got)-1] != "30" {
		t.Errorf("usage requests asked days %v, want 7 then 30", got)
	}
}

// TestLaunchTabMarksAgentsTheKeyCannotRun pins the Launch-tab notes from
// /v1/me: not allowed, no account ready, and not on this server.
func TestLaunchTabMarksAgentsTheKeyCannotRun(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	const key = "sub_k_marks0123456"
	me := proto.MeResponse{User: "bob", Agents: []proto.AgentStatus{
		{Name: "claude", Allowed: true, Ready: true},
		{Name: "codex", Allowed: false},
		{Name: "gemini", Allowed: true, Ready: false},
	}}
	as := startAccountServer(t, key, me, proto.UsageResponse{})
	path := writeConfig(t, func(c *config.ClientConfig) { c.Server, c.Token = as.server(), key })
	tm := startTerm(t, Options{ConfigPath: path, Launch: noLaunch(t), Me: client.FetchMe, Usage: client.FetchUsage})
	tm.waitFor("✗ not allowed")
	tm.waitFor("○ no account ready")
	tm.waitFor("✗ not on this server")
	tm.press("q")
	tm.wait()
}

// TestUsageTabOnServerWithoutAccountDataSaysWhy pins that an older server
// (404) leaves the launcher usable and the tab says why it is empty.
func TestUsageTabOnServerWithoutAccountDataSaysWhy(t *testing.T) {
	t.Setenv("SUB2AGENT_TOKEN", "")
	t.Setenv("SUB2AGENT_SERVER", "")
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	path := writeConfig(t, func(c *config.ClientConfig) {
		c.Server, c.Token = "ws"+strings.TrimPrefix(old.URL, "http"), "sub_k_old01234567"
	})
	tm := startTerm(t, Options{ConfigPath: path, Launch: noLaunch(t), Me: client.FetchMe, Usage: client.FetchUsage})
	tm.waitFor("1 Launch")
	tm.press("3")
	tm.waitFor("does not report usage")
	tm.press("1")
	tm.waitFor("enter launch")
	tm.press("q")
	tm.wait()
}
