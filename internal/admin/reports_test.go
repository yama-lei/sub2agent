package admin

import (
	"context"
	"encoding/csv"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

// spend runs one real lease for the key's user and reports a turn on it.
func spend(t *testing.T, p *portal, key, agent, model, session string, in int64) {
	t.Helper()
	ctx := context.Background()
	pr, err := p.store.Authenticate(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := p.store.AcquireLease(ctx, controlplane.LeaseRequest{Principal: pr, Agent: agent})
	if err != nil {
		t.Fatal(err)
	}
	defer p.store.ReleaseLease(ctx, lease.LeaseID, controlplane.ReleaseNormal)
	if err := p.store.RecordSessionStart(ctx, controlplane.SessionStart{ID: session, UserID: pr.UserID, AccountID: lease.AccountID,
		Agent: agent, Model: model, Mode: "pty", Cwd: "/home/x/proj-" + session, StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := p.store.ReportUsage(ctx, lease.LeaseID, controlplane.UsageReport{SessionID: session, Agent: agent, Model: model, InputTokens: in, OutputTokens: 1}); err != nil {
		t.Fatal(err)
	}
}

func usageFixture(t *testing.T) (*portal, string) {
	p, rootKey, aliceKey := newPortal(t)
	ctx := context.Background()
	for _, a := range []string{"claude", "codex"} {
		if _, err := p.store.AddAccount(ctx, controlplane.AddAccountParams{Agent: a, Name: a + "-pool", MaxConcurrency: 4}); err != nil {
			t.Fatal(err)
		}
	}
	spend(t, p, aliceKey, "claude", "opus", "alice-1", 100)
	spend(t, p, rootKey, "codex", "=HYPERLINK(\"x\")", "root-1", 7)
	if err := p.store.RecordSessionEnd(ctx, "root-1", controlplane.EndClosed, nil); err != nil {
		t.Fatal(err)
	}
	return p, aliceKey
}

// TestUserReportsSeeOnlyTheirOwnData pins that a user's dashboard, usage
// and sessions never include another user's rows, whatever they ask for,
// and never name the vendor account.
func TestUserReportsSeeOnlyTheirOwnData(t *testing.T) {
	p, _ := usageFixture(t)
	p.do("POST", "/admin/api/login", asAlice)

	code, d := p.do("GET", "/admin/api/dashboard", nil)
	if code != 200 {
		t.Fatalf("dashboard = %d %v", code, d)
	}
	if got := d["today"].(map[string]any)["input_tokens"]; got != 100.0 {
		t.Fatalf("today's input tokens = %v", got)
	}
	if days := d["days"].([]any); len(days) != dashboardDays {
		t.Fatalf("days = %d", len(days))
	}
	agents := map[string]bool{}
	for _, a := range d["agents"].([]any) {
		m := a.(map[string]any)
		agents[m["name"].(string)] = m["allowed"].(bool)
	}
	if !agents["claude"] || agents["codex"] {
		t.Fatalf("agents = %v", agents)
	}

	// user_id is an admin filter; a user passing it still sees only their own
	code, u := p.do("GET", "/admin/api/usage?days=30&user_id=anyone", nil)
	if code != 200 || u["totals"].(map[string]any)["input_tokens"] != 100.0 || u["users"] != nil {
		t.Fatalf("usage = %d %v", code, u)
	}
	code, r := p.do("GET", "/admin/api/usage/records", nil)
	recs, _ := r["records"].([]any)
	if code != 200 || r["total"] != 1.0 || len(recs) != 1 {
		t.Fatalf("records = %d %v", code, r)
	}
	if rec := recs[0].(map[string]any); rec["account_id"] != nil || rec["account_name"] != nil || rec["session_id"] != "alice-1" {
		t.Fatalf("a user's record = %v", rec)
	}
	res, err := p.c.Get(p.srv.URL + "/admin/api/usage/records?format=csv&user_id=anyone")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	csvRows, err := csv.NewReader(res.Body).ReadAll()
	if err != nil || len(csvRows) != 2 || strings.Contains(strings.Join(csvRows[0], ","), "account") || strings.Contains(strings.Join(csvRows[1], ","), "pool") {
		t.Fatalf("a user's csv = %v, %v", csvRows, err)
	}
	code, s := p.do("GET", "/admin/api/sessions?user_id=anyone", nil)
	rows, _ := s["sessions"].([]any)
	if code != 200 || len(rows) != 1 {
		t.Fatalf("sessions = %d %v", code, s)
	}
	if row := rows[0].(map[string]any); row["id"] != "alice-1" || row["project"] != "proj-alice-1" || row["account_id"] != nil {
		t.Fatalf("a user's session row = %v", row)
	}
	for _, bad := range []string{"/admin/api/usage?days=0", "/admin/api/usage?days=91", "/admin/api/sessions?limit=500", "/admin/api/sessions?status=x"} {
		if code, _ := p.do("GET", bad, nil); code != http.StatusBadRequest {
			t.Errorf("%s = %d", bad, code)
		}
	}
}

// TestAdminReportsNeedTheAdminRole pins that every admin read and action
// is refused to a plain user.
func TestAdminReportsNeedTheAdminRole(t *testing.T) {
	p, _ := usageFixture(t)
	p.do("POST", "/admin/api/login", asAlice)
	for _, c := range []struct{ method, path string }{
		{"GET", "/admin/api/admin/overview"}, {"GET", "/admin/api/admin/usage"},
		{"GET", "/admin/api/admin/usage/records?format=csv"}, {"GET", "/admin/api/admin/sessions"},
		{"POST", "/admin/api/admin/sessions/root-1/terminate"}, {"GET", "/admin/api/admin/system"},
		{"GET", "/admin/api/admin/sessions/root-1"}, {"GET", "/admin/api/admin/quota"},
		{"GET", "/admin/api/admin/quota/history?account_id=x"}, {"POST", "/admin/api/admin/quota/refresh"},
		{"GET", "/admin/api/users/x/keys"}, {"DELETE", "/admin/api/users/x/keys/y"},
	} {
		var body any
		if c.method != "GET" {
			body = map[string]any{}
		}
		if code, _ := p.do(c.method, c.path, body); code != http.StatusForbidden {
			t.Errorf("%s %s as a user = %d", c.method, c.path, code)
		}
	}
}

// TestAdminUsageFiltersAndCSVExport pins the admin usage report and its
// CSV, which must not let a spreadsheet run a cell as a formula.
func TestAdminUsageFiltersAndCSVExport(t *testing.T) {
	p, _ := usageFixture(t)
	p.do("POST", "/admin/api/login", asRoot)

	code, u := p.do("GET", "/admin/api/admin/usage?days=7", nil)
	if code != 200 || u["totals"].(map[string]any)["turns"] != 2.0 || len(u["users"].([]any)) != 2 || len(u["accounts"].([]any)) != 2 {
		t.Fatalf("admin usage = %d %v", code, u)
	}
	code, u = p.do("GET", "/admin/api/admin/usage?agent=claude", nil)
	if code != 200 || u["totals"].(map[string]any)["input_tokens"] != 100.0 {
		t.Fatalf("admin usage for claude = %d %v", code, u)
	}

	res, err := p.c.Get(p.srv.URL + "/admin/api/admin/usage/records?format=csv")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/csv") ||
		!strings.Contains(res.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("csv = %d %v", res.StatusCode, res.Header)
	}
	rows, err := csv.NewReader(res.Body).ReadAll()
	if err != nil || len(rows) != 3 || rows[0][0] != "time_utc" {
		t.Fatalf("csv rows = %v, %v", rows, err)
	}
	for _, row := range rows[1:] {
		if row[1] == "root" && row[6] != `'=HYPERLINK("x")` {
			t.Fatalf("a formula-like model was written as %q", row[6])
		}
	}

	code, o := p.do("GET", "/admin/api/admin/overview", nil)
	if code != 200 || o["live_sessions"] != 1.0 || len(o["pools"].([]any)) != 2 {
		t.Fatalf("overview = %d %v", code, o)
	}
	code, sy := p.do("GET", "/admin/api/admin/system", nil)
	if code != 200 || sy["system"] == nil {
		t.Fatalf("system = %d %v", code, sy)
	}
}

type fakeLive struct {
	mu   sync.Mutex
	live map[string]bool
	why  map[string]string // set by Terminate
}

func (f *fakeLive) Sessions() []LiveSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []LiveSession
	for id := range f.live {
		out = append(out, LiveSession{ID: id, Attached: true})
	}
	return out
}

func (f *fakeLive) Terminate(id, reason string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live[id] {
		return false
	}
	delete(f.live, id)
	if f.why == nil {
		f.why = map[string]string{}
	}
	f.why[id] = reason
	return true
}

// TestAdminSessionsListAndTerminate pins the admin sessions page: filters,
// the attached mark from the gateway, and terminate only of a live one.
// The gateway's own Terminate is exercised over real WSS in
// internal/server's TestAdminTerminatesLiveSession.
func TestAdminSessionsListAndTerminate(t *testing.T) {
	p, _ := usageFixture(t)
	p.api.Live = &fakeLive{live: map[string]bool{"alice-1": true}}
	p.do("POST", "/admin/api/login", asRoot)

	code, s := p.do("GET", "/admin/api/admin/sessions?status=live", nil)
	rows, _ := s["sessions"].([]any)
	if code != 200 || len(rows) != 1 {
		t.Fatalf("live sessions = %d %v", code, s)
	}
	if row := rows[0].(map[string]any); row["id"] != "alice-1" || row["attached"] != true || row["user_name"] != "alice" || row["account_name"] != "claude-pool" {
		t.Fatalf("admin session row = %v", row)
	}
	if code, _ := p.do("POST", "/admin/api/admin/sessions/root-1/terminate", map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("terminate an ended session = %d", code)
	}
	if code, out := p.do("POST", "/admin/api/admin/sessions/alice-1/terminate", map[string]any{}); code != 200 {
		t.Fatalf("terminate = %d %v", code, out)
	}
	if code, _ := p.do("POST", "/admin/api/admin/sessions/alice-1/terminate", map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("terminate twice = %d", code)
	}
}

// TestKeyRenameAndAdminRevokesAUsersKey pins that a user renames only
// their own key and an admin can list and revoke any user's key.
func TestKeyRenameAndAdminRevokesAUsersKey(t *testing.T) {
	p, _, aliceKey := newPortal(t)
	ctx := context.Background()
	alice, err := p.store.Authenticate(ctx, aliceKey)
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := p.store.ListKeys(ctx, alice.UserID)
	kid := keys[0].ID

	p.do("POST", "/admin/api/login", asRoot)
	if code, _ := p.do("PATCH", "/admin/api/keys/"+kid, map[string]any{"name": "hijack"}); code != http.StatusNotFound {
		t.Fatalf("root renames alice's key through the user route = %d", code)
	}
	code, out := p.do("GET", "/admin/api/users/"+alice.UserID+"/keys", nil)
	if code != 200 || len(out["keys"].([]any)) != 1 {
		t.Fatalf("alice's keys = %d %v", code, out)
	}
	p.do("POST", "/admin/api/logout", map[string]any{})

	p.do("POST", "/admin/api/login", asAlice)
	if code, _ := p.do("PATCH", "/admin/api/keys/"+kid, map[string]any{"name": strings.Repeat("x", 65)}); code != http.StatusBadRequest {
		t.Fatalf("a too long name = %d", code)
	}
	if code, out := p.do("PATCH", "/admin/api/keys/"+kid, map[string]any{"name": "laptop"}); code != 200 {
		t.Fatalf("rename = %d %v", code, out)
	}
	keys, _ = p.store.ListKeys(ctx, alice.UserID)
	if keys[0].Name != "laptop" {
		t.Fatalf("name = %q", keys[0].Name)
	}
	p.do("POST", "/admin/api/logout", map[string]any{})

	p.do("POST", "/admin/api/login", asRoot)
	if code, out := p.do("DELETE", "/admin/api/users/"+alice.UserID+"/keys/"+kid, map[string]any{}); code != 200 {
		t.Fatalf("revoke = %d %v", code, out)
	}
	if _, err := p.store.Authenticate(ctx, aliceKey); err == nil {
		t.Fatal("a revoked key still authenticates")
	}
	if code, _ := p.do("DELETE", "/admin/api/users/"+alice.UserID+"/keys/"+kid, map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("revoke twice = %d", code)
	}
}

// The All sessions page once showed a stray "null" under its table:
// replaceChildren prints a conditional null child as text. Every page
// fills its sections through the null-filtering Element.fill helper.
func TestPortalNeverPrintsNullChildren(t *testing.T) {
	src := string(indexHTML)
	if n := strings.Count(src, ".replaceChildren("); n != 1 {
		t.Fatalf("index.html calls replaceChildren %d times; only Element.fill may (it drops null children)", n)
	}
	if !strings.Contains(src, "Element.prototype.fill") {
		t.Fatal("Element.fill helper is missing")
	}
}

// A model without a list price is recorded at $0 and never counts against a
// budget; only a line in the server log said so.
func TestAdminUsageNamesModelsWithoutAPrice(t *testing.T) {
	p, key := usageFixture(t)
	spend(t, p, key, "claude", "claude-opus-5-5", "alice-2", 5)
	p.do("POST", "/admin/api/login", asRoot)
	code, d := p.do("GET", "/admin/api/admin/usage", nil)
	got, _ := d["unpriced_models"].([]any)
	if code != 200 || len(got) != 2 {
		t.Fatalf("%d unpriced_models = %v, want the two unknown models", code, d["unpriced_models"])
	}
	for _, m := range got {
		if m == "claude-opus-5-5" {
			t.Fatal("a priced model is listed as unpriced")
		}
	}
}
