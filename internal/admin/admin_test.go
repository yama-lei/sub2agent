package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bayma888/sub2agent/internal/controlplane"
	"github.com/bayma888/sub2agent/internal/crypto"
	"github.com/bayma888/sub2agent/internal/signin"
)

type portal struct {
	t     *testing.T
	srv   *httptest.Server
	store *controlplane.SQLiteProvider
	c     *http.Client
}

func newPortal(t *testing.T) (*portal, string, string) {
	box, _ := crypto.NewBox(make([]byte, 32))
	store, err := controlplane.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	adminID, adminKey, _ := store.CreateUser(ctx, "root", nil, 0)
	if err := store.SetUserRole(ctx, adminID, "admin"); err != nil {
		t.Fatal(err)
	}
	_, userKey, _ := store.CreateUser(ctx, "alice", []string{"claude"}, 0)
	srv := httptest.NewServer(New(store, signin.New(store)).Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	return &portal{t: t, srv: srv, store: store, c: &http.Client{Jar: jar}}, adminKey, userKey
}

func (p *portal) do(method, path string, body any, hdr ...string) (int, map[string]any) {
	p.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, p.srv.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := p.c.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestAdminPortalSignsInAndManagesAccounts(t *testing.T) {
	p, adminKey, userKey := newPortal(t)

	if code, _ := p.do("GET", "/admin/api/accounts", nil); code != http.StatusUnauthorized {
		t.Fatalf("accounts without signing in = %d", code)
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": userKey}); code != http.StatusUnauthorized {
		t.Fatalf("a non-admin's key signed in: %d", code)
	}
	if code, out := p.do("POST", "/admin/api/login", map[string]string{"key": adminKey}); code != 200 {
		t.Fatalf("login = %d %v", code, out)
	}
	u, _ := http.NewRequest("GET", p.srv.URL+"/admin/", nil)
	for _, c := range p.c.Jar.Cookies(u.URL) {
		if c.Name == cookieName && c.Value == "" {
			t.Fatal("empty session cookie")
		}
	}
	if code, out := p.do("GET", "/admin/api/me", nil); code != 200 || out["role"] != "admin" || out["name"] != "root" {
		t.Fatalf("me = %d %v", code, out)
	}

	// add a Claude account by setup-token
	code, st := p.do("POST", "/admin/api/signin", map[string]any{"agent": "claude", "method": "setup-token",
		"text": "sk-ant-oat01-" + strings.Repeat("B", 40), "name": "team claude", "max_concurrency": 3, "priority": 5})
	if code != 200 || st["state"] != "done" || st["account_id"] == "" {
		t.Fatalf("sign-in = %d %v", code, st)
	}
	id := st["account_id"].(string)
	code, out := p.do("GET", "/admin/api/accounts", nil)
	accts, _ := out["accounts"].([]any)
	if code != 200 || len(accts) != 1 {
		t.Fatalf("accounts = %d %v", code, out)
	}
	a := accts[0].(map[string]any)
	if a["name"] != "team claude" || a["method"] != "setup-token" || a["max_concurrency"] != float64(3) || a["priority"] != float64(5) {
		t.Fatalf("account = %v", a)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "sk-ant-oat01") {
		t.Fatal("the account list shows its token")
	}

	if code, out := p.do("PATCH", "/admin/api/accounts/"+id, map[string]any{"status": "disabled", "proxy_url": "socks5://127.0.0.1:1080"}); code != 200 {
		t.Fatalf("patch = %d %v", code, out)
	}
	if code, _ := p.do("PATCH", "/admin/api/accounts/"+id, map[string]any{"proxy_url": "ftp://x"}); code != 400 {
		t.Fatalf("an ftp proxy was taken: %d", code)
	}
	_, out = p.do("GET", "/admin/api/accounts", nil)
	a = out["accounts"].([]any)[0].(map[string]any)
	if a["status"] != "disabled" || a["has_proxy"] != true {
		t.Fatalf("patched account = %v", a)
	}
	if code, _ := p.do("DELETE", "/admin/api/accounts/nope", map[string]any{}); code != 404 {
		t.Fatalf("delete of no account = %d", code)
	}
	if code, _ := p.do("DELETE", "/admin/api/accounts/"+id, map[string]any{}); code != 200 {
		t.Fatalf("delete = %d", code)
	}
	if _, out := p.do("GET", "/admin/api/accounts", nil); len(out["accounts"].([]any)) != 0 {
		t.Fatalf("after delete = %v", out)
	}

	// a user made in the portal gets a key that works
	code, out = p.do("POST", "/admin/api/users", map[string]any{"name": "bob", "allowed_agents": []string{"codex"}, "daily_budget_usd": 5})
	if code != 200 || !strings.HasPrefix(out["api_key"].(string), "sub_k_") {
		t.Fatalf("create user = %d %v", code, out)
	}
	pr, err := p.store.Authenticate(context.Background(), out["api_key"].(string))
	if err != nil || pr.Admin || len(pr.AllowedAgents) != 1 {
		t.Fatalf("new user = %+v, %v", pr, err)
	}

	if code, _ := p.do("POST", "/admin/api/logout", map[string]any{}); code != 200 {
		t.Fatal("logout")
	}
	if code, _ := p.do("GET", "/admin/api/me", nil); code != http.StatusUnauthorized {
		t.Fatal("still signed in after logout")
	}
}

// Another site can't drive a signed-in admin's browser: no form posts,
// no cross-origin JSON.
func TestAdminPortalRefusesCrossSiteRequests(t *testing.T) {
	p, adminKey, _ := newPortal(t)
	p.do("POST", "/admin/api/login", map[string]string{"key": adminKey})
	req, _ := http.NewRequest("POST", p.srv.URL+"/admin/api/users", strings.NewReader("name=evil"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := p.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("form post = %d", res.StatusCode)
	}
	if code, _ := p.do("POST", "/admin/api/users", map[string]any{"name": "evil"}, "Origin", "https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("cross-origin JSON = %d", code)
	}
	if code, _ := p.do("POST", "/admin/api/users", map[string]any{"name": "ok"}, "Origin", p.srv.URL); code != 200 {
		t.Fatalf("same-origin JSON = %d", code)
	}
	users, _ := p.store.ListUsers(context.Background())
	for _, u := range users {
		if u.Name == "evil" {
			t.Fatal("a cross-site request made a user")
		}
	}
}

func TestAdminLoginIsRateLimited(t *testing.T) {
	p, adminKey, _ := newPortal(t)
	for i := 0; i < loginTries; i++ {
		if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": "sub_k_wrong"}); code != http.StatusUnauthorized {
			t.Fatalf("try %d = %d", i, code)
		}
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": adminKey}); code != http.StatusTooManyRequests {
		t.Fatalf("after %d failures = %d", loginTries, code)
	}
}

func TestAdminPageIsServed(t *testing.T) {
	p, _, _ := newPortal(t)
	res, err := http.Get(p.srv.URL + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), "sub2agent") || res.Header.Get("X-Frame-Options") != "DENY" ||
		!strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("page = %d %v", res.StatusCode, res.Header)
	}
}
