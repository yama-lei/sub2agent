package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

func quotaPost(t *testing.T, srv *testServer, key string, req proto.QuotaRefreshRequest, want int) proto.QuotaResponse {
	t.Helper()
	u := "http" + strings.TrimSuffix(strings.TrimPrefix(srv.URL, "ws"), "/v1/session") + proto.QuotaRefreshPath
	b, _ := json.Marshal(req)
	hr, _ := http.NewRequest(http.MethodPost, u, bytes.NewReader(b))
	hr.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("POST %s: status %d, want %d", proto.QuotaRefreshPath, resp.StatusCode, want)
	}
	var out proto.QuotaResponse
	if want == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func writeScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "drivers", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func makeAdmin(t *testing.T, srv *testServer) {
	t.Helper()
	role := "admin"
	if err := srv.CP.UpdateUser(context.Background(), srv.UserID, controlplane.UpdateUserParams{Role: &role}); err != nil {
		t.Fatal(err)
	}
}

func TestAdminQuotaRefreshReadsEachAgentWithItsOwnCLI(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	// Each fake answers only its quota read, and only in a seeded account
	// home (the account's own sign-in), as the real CLI would.
	claude := writeScript(t, filepath.Join(tmp, "claude"), `
[ "$2" = /usage ] && [ -d "$CLAUDE_CONFIG_DIR" ] || exit 3
cat '`+fixture(t, "claude-usage.json")+`'
`)
	agy := writeScript(t, filepath.Join(tmp, "agy"), `
[ "$1 $2" = "usage --json" ] && [ -n "$HOME" ] || exit 3
cat '`+fixture(t, "agy-usage.json")+`'
`)
	codex := writeScript(t, filepath.Join(tmp, "codex"), `
case "$*" in *"--model gpt-6-luna"*) ;; *) exit 3 ;; esac
d="$CODEX_HOME/sessions/2026/12/10"; mkdir -p "$d"
echo '{"type":"turn_context","payload":{"model":"gpt-6-luna"}}' >> "$d/rollout-x.jsonl"
echo '{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":20,"output_tokens":2}},"rate_limits":{"limit_id":"codex","primary":{"used_percent":12,"window_minutes":300,"resets_at":1795017215},"secondary":null}}}' >> "$d/rollout-x.jsonl"
`)
	srv := startTestServer(t, map[string]string{"claude": claude, "agy": agy, "codex": codex}, nil)
	ctx := context.Background()
	_, otherKey, err := srv.CP.CreateUser(ctx, "other", []string{"claude"}, 10)
	if err != nil {
		t.Fatal(err)
	}

	quotaPost(t, srv, srv.Key, proto.QuotaRefreshRequest{}, http.StatusForbidden)
	makeAdmin(t, srv)
	got := quotaPost(t, srv, srv.Key, proto.QuotaRefreshRequest{}, http.StatusOK)
	byAgent := map[string]proto.AccountQuota{}
	for _, a := range got.Accounts {
		byAgent[a.Agent] = a
	}
	if len(got.Accounts) != 3 {
		t.Fatalf("accounts = %+v", got.Accounts)
	}
	for agent, want := range map[string]proto.QuotaWindow{
		"claude": {Name: "5h", UsedPercent: 28, ResetsAt: 1796920199},
		"agy":    {Group: "Gemini Models", Name: "weekly", UsedPercent: 99.6, ResetsAt: 1797147099},
		"codex":  {Name: "5h", UsedPercent: 12, ResetsAt: 1795017215},
	} {
		a := byAgent[agent]
		if a.Account != agent+"-1" || a.Error != "" || a.ReadAt == 0 || len(a.Windows) == 0 || a.Windows[0] != want {
			t.Errorf("%s: %+v", agent, a)
		}
	}
	// No user pays for the ping.
	if rows := usageOf(t, srv, 0); len(rows) != 0 {
		t.Errorf("the codex ping was charged: %+v", rows)
	}

	// Others see only their agents' accounts, numbered, not named.
	var seen proto.QuotaResponse
	accountGet(t, srv, proto.QuotaPath, otherKey, http.StatusOK, &seen)
	if len(seen.Accounts) != 1 || seen.Accounts[0].Account != "#1" || seen.Accounts[0].Agent != "claude" || len(seen.Accounts[0].Windows) != 2 {
		t.Fatalf("other user's view: %+v", seen.Accounts)
	}
	accountGet(t, srv, proto.QuotaPath, "", http.StatusUnauthorized, nil)
	quotaPost(t, srv, srv.Key, proto.QuotaRefreshRequest{Account: "nope"}, http.StatusNotFound)
}

func TestFailedQuotaReadKeepsTheLastReading(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	flag := filepath.Join(tmp, "signed-out")
	claude := writeScript(t, filepath.Join(tmp, "claude"), `
if [ -e '`+flag+`' ]; then echo '[{"type":"result","is_error":true,"result":"Not logged in"}]'; exit 1; fi
cat '`+fixture(t, "claude-usage.json")+`'
`)
	srv := startTestServer(t, map[string]string{"claude": claude}, nil)
	makeAdmin(t, srv)
	quotaPost(t, srv, srv.Key, proto.QuotaRefreshRequest{Agent: "claude"}, http.StatusOK)
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := quotaPost(t, srv, srv.Key, proto.QuotaRefreshRequest{Agent: "claude"}, http.StatusOK).Accounts
	if len(got) != 1 || !strings.Contains(got[0].Error, "Not logged in") || len(got[0].Windows) != 2 || got[0].TriedAt < got[0].ReadAt || got[0].ReadAt == 0 {
		t.Fatalf("after a failed read: %+v", got)
	}
}

// A claude session's end reads its account's quota, at most once per
// quota_after_use. (A long test name makes TMPDIR overflow sun_path.)
func TestQuotaReadAfterUseThrottled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	count := filepath.Join(tmp, "reads")
	claude := writeScript(t, filepath.Join(tmp, "claude"), `
[ "$2" = /usage ] || exit 0
echo x >> '`+count+`'
cat '`+fixture(t, "claude-usage.json")+`'
`)
	srv := startTestServer(t, map[string]string{"claude": claude}, func(c *config.ServerConfig) { c.QuotaAfterUse = "10m" })
	runToExit(t, srv, "claude", tmp)
	runToExit(t, srv, "claude", tmp)
	srv.GW.WaitQuotaReads()
	b, _ := os.ReadFile(count)
	if n := strings.Count(string(b), "x"); n != 1 {
		t.Fatalf("%d quota reads after two sessions, want 1", n)
	}
	qs, err := srv.CP.AccountQuotas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 1 || qs[0].ReadAt == 0 || len(qs[0].Windows) != 2 {
		t.Fatalf("quota = %+v", qs)
	}
}
