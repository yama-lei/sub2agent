package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

func accountGet(t *testing.T, srv *testServer, path, key string, want int, out any) {
	t.Helper()
	u := "http" + strings.TrimSuffix(strings.TrimPrefix(srv.URL, "ws"), "/v1/session") + path
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("GET %s: status %d, want %d", path, resp.StatusCode, want)
	}
	if want == http.StatusOK && resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("GET %s: Cache-Control %q, want no-store", path, resp.Header.Get("Cache-Control"))
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

// spend records one turn of usage for the key's owner, the way a session does.
func spend(t *testing.T, srv *testServer, key, agent, model string, cost float64) {
	t.Helper()
	ctx := context.Background()
	p, err := srv.CP.Authenticate(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	l, err := srv.CP.AcquireLease(ctx, controlplane.LeaseRequest{Principal: p, Agent: agent})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.CP.ReleaseLease(ctx, l.LeaseID, controlplane.ReleaseNormal)
	if err := srv.CP.ReportUsage(ctx, l.LeaseID, controlplane.UsageReport{Agent: agent, Model: model, InputTokens: 100, OutputTokens: 10, CostUSD: cost}); err != nil {
		t.Fatal(err)
	}
}

// TestAccountReadsAnswerOnlyForTheKeyOwner pins that /v1/me and /v1/usage
// report the key owner's spend and nobody else's, and say which agents
// the key may run.
func TestAccountReadsAnswerOnlyForTheKeyOwner(t *testing.T) {
	srv := startTestServer(t, map[string]string{"claude": "/bin/true", "codex": "/bin/true"}, nil)
	ctx := context.Background()
	_, otherKey, err := srv.CP.CreateUser(ctx, "other", []string{"claude"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	spend(t, srv, srv.Key, "claude", "opus", 1.25)
	spend(t, srv, srv.Key, "codex", "gpt", 0.5)
	spend(t, srv, otherKey, "claude", "opus", 40)

	var me proto.MeResponse
	accountGet(t, srv, proto.MePath, srv.Key, http.StatusOK, &me)
	if me.User != "tester" || me.DailyBudgetUSD != 10 || me.SpentTodayUSD != 1.75 {
		t.Errorf("me = %+v, want tester, budget 10, spent 1.75", me)
	}
	var other proto.MeResponse
	accountGet(t, srv, proto.MePath, otherKey, http.StatusOK, &other)
	if other.User != "other" || other.SpentTodayUSD != 40 {
		t.Errorf("other me = %+v", other)
	}
	got := map[string]proto.AgentStatus{}
	for _, a := range other.Agents {
		got[a.Name] = a
	}
	if !got["claude"].Allowed || !got["claude"].Ready {
		t.Errorf("claude for other = %+v, want allowed and ready", got["claude"])
	}
	if got["codex"].Allowed || got["codex"].Ready {
		t.Errorf("codex for other = %+v, want neither allowed nor ready", got["codex"])
	}

	var u proto.UsageResponse
	accountGet(t, srv, proto.UsagePath+"?days=3", srv.Key, http.StatusOK, &u)
	if len(u.Days) != 3 {
		t.Fatalf("days = %d, want 3", len(u.Days))
	}
	if d := u.Days[2]; d.Turns != 2 || d.CostUSD != 1.75 || d.InputTokens != 200 {
		t.Errorf("today = %+v", d)
	}
	if u.Days[0].Turns != 0 {
		t.Errorf("oldest day = %+v, want zero-filled", u.Days[0])
	}
	if len(u.Models) != 2 || u.Models[0].Model != "opus" || u.Models[0].CostUSD != 1.25 {
		t.Errorf("models = %+v, want opus 1.25 first, nothing of other's", u.Models)
	}
}

// TestAccountReadsRefuseBadKeysAndRanges pins 401 for a missing or wrong
// key and 400 for days outside 1..90.
func TestAccountReadsRefuseBadKeysAndRanges(t *testing.T) {
	srv := startTestServer(t, map[string]string{"claude": "/bin/true"}, nil)
	for _, p := range []string{proto.MePath, proto.UsagePath} {
		accountGet(t, srv, p, "", http.StatusUnauthorized, nil)
		accountGet(t, srv, p, "sk-not-a-key", http.StatusUnauthorized, nil)
	}
	for _, q := range []string{"0", "91", "-1", "x"} {
		accountGet(t, srv, proto.UsagePath+"?days="+q, srv.Key, http.StatusBadRequest, nil)
	}
	var u proto.UsageResponse
	accountGet(t, srv, proto.UsagePath, srv.Key, http.StatusOK, &u)
	if len(u.Days) != proto.UsageDefaultDays {
		t.Errorf("default days = %d, want %d", len(u.Days), proto.UsageDefaultDays)
	}
}

func TestMeSeparatesPTYReadinessFromACPAvailability(t *testing.T) {
	srv := startTestServer(t, map[string]string{"claude": "/bin/true", "codex": "/bin/true", "agy": "/bin/true", "pi": "/bin/true"}, nil)
	var me struct {
		Agents []struct {
			Name string
			ACP  *bool
		}
	}
	accountGet(t, srv, proto.MePath, srv.Key, http.StatusOK, &me)
	wanted := map[string]bool{"claude": true, "codex": true, "agy": true, "pi": false}
	for _, a := range me.Agents {
		if want, ok := wanted[a.Name]; ok {
			if a.ACP == nil || *a.ACP != want {
				t.Errorf("agent %s missing or incorrect acp flag, want %v", a.Name, want)
			}
			delete(wanted, a.Name)
		}
	}
	if len(wanted) != 0 {
		t.Fatalf("missing agents %v", wanted)
	}
}
