package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bayma888/sub2agent/internal/controlplane"
	"github.com/bayma888/sub2agent/internal/crypto"
	"github.com/bayma888/sub2agent/internal/dist"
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
	_ = userKey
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

// A user who isn't an admin signs in to their own view: their keys, each
// of which they can see again to set up a machine, but none of the
// admin's pages.
func TestUserSignsInToOwnKeysButNotAdminPages(t *testing.T) {
	p, adminKey, userKey := newPortal(t)
	if code, out := p.do("POST", "/admin/api/login", map[string]string{"key": userKey}); code != 200 {
		t.Fatalf("user login = %d %v", code, out)
	}
	if code, out := p.do("GET", "/admin/api/me", nil); code != 200 || out["role"] != "user" || out["name"] != "alice" || out["downloads"] != false {
		t.Fatalf("me = %d %v", code, out)
	}
	for _, r := range [][2]string{{"GET", "/admin/api/accounts"}, {"GET", "/admin/api/users"}, {"GET", "/admin/api/signin/methods"}} {
		if code, _ := p.do(r[0], r[1], nil); code != http.StatusForbidden {
			t.Fatalf("user %s %s = %d", r[0], r[1], code)
		}
	}
	if code, _ := p.do("POST", "/admin/api/users", map[string]any{"name": "mallory", "admin": true}); code != http.StatusForbidden {
		t.Fatalf("a user made a user: %d", code)
	}

	_, out := p.do("GET", "/admin/api/keys", nil)
	keys := out["keys"].([]any)
	if len(keys) != 1 {
		t.Fatalf("keys = %v", out)
	}
	first := keys[0].(map[string]any)
	if first["revealable"] != true || !strings.HasPrefix(userKey, first["prefix"].(string)) {
		t.Fatalf("first key = %v", first)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), userKey) {
		t.Fatal("the key list shows the key itself")
	}
	firstID := first["id"].(string)
	if code, out := p.do("POST", "/admin/api/keys/"+firstID+"/reveal", map[string]any{}); code != 200 || out["api_key"] != userKey {
		t.Fatalf("reveal = %d", code)
	}
	if code, out := p.do("DELETE", "/admin/api/keys/"+firstID, map[string]any{}); code != http.StatusConflict {
		t.Fatalf("revoking the last key = %d %v", code, out)
	}

	code, out := p.do("POST", "/admin/api/keys", map[string]any{"name": "laptop"})
	second, _ := out["api_key"].(string)
	if code != 200 || !strings.HasPrefix(second, "sub_k_") {
		t.Fatalf("new key = %d", code)
	}
	if pr, err := p.store.Authenticate(context.Background(), second); err != nil || pr.UserID == "" {
		t.Fatalf("the new key doesn't work: %v", err)
	}
	secondID := out["id"].(string)

	// another user's key is not to be seen or revoked
	a := &portal{t: t, srv: p.srv, store: p.store, c: &http.Client{Jar: newJar()}}
	if code, _ := a.do("POST", "/admin/api/login", map[string]string{"key": adminKey}); code != 200 {
		t.Fatal("admin login")
	}
	if code, _ := a.do("POST", "/admin/api/keys/"+secondID+"/reveal", map[string]any{}); code != 404 {
		t.Fatalf("admin revealed alice's key: %d", code)
	}
	if code, _ := a.do("DELETE", "/admin/api/keys/"+secondID, map[string]any{}); code != 404 {
		t.Fatalf("admin revoked alice's key: %d", code)
	}

	// revoking the key signed in with ends the session, and the key
	if code, _ := p.do("DELETE", "/admin/api/keys/"+firstID, map[string]any{}); code != 200 {
		t.Fatalf("revoke = %d", code)
	}
	if _, err := p.store.Authenticate(context.Background(), userKey); err == nil {
		t.Fatal("a revoked key still works")
	}
	if code, _ := p.do("GET", "/admin/api/keys", nil); code != http.StatusUnauthorized {
		t.Fatalf("still signed in with a revoked key: %d", code)
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": second}); code != 200 {
		t.Fatal("login with the new key")
	}
	_, out = p.do("GET", "/admin/api/keys", nil)
	if ks := out["keys"].([]any); len(ks) != 1 || ks[0].(map[string]any)["name"] != "laptop" {
		t.Fatalf("keys after revoke = %v", out)
	}
}

// Taking an admin's role away shuts the admin pages to a session already
// open.
func TestAdminRoleRemovedTakesEffectAtOnce(t *testing.T) {
	p, adminKey, _ := newPortal(t)
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": adminKey}); code != 200 {
		t.Fatal("login")
	}
	if code, _ := p.do("GET", "/admin/api/accounts", nil); code != 200 {
		t.Fatalf("accounts = %d", code)
	}
	if err := p.store.SetUserRole(context.Background(), "root", "user"); err != nil {
		t.Fatal(err)
	}
	if code, _ := p.do("GET", "/admin/api/accounts", nil); code != http.StatusForbidden {
		t.Fatalf("accounts after demotion = %d", code)
	}
	if code, _ := p.do("GET", "/admin/api/keys", nil); code != 200 {
		t.Fatalf("own keys after demotion = %d", code)
	}
}

func newJar() http.CookieJar { j, _ := cookiejar.New(nil); return j }

// With downloads on, the portal's own address serves the installer the
// guide's commands fetch, and tells the page so.
func TestPortalServesInstallerWhenDownloadsAreOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sub2agent-linux-amd64"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := dist.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	box, _ := crypto.NewBox(make([]byte, 32))
	store, err := controlplane.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, key, _ := store.CreateUser(context.Background(), "carol", nil, 0)
	s := New(store, signin.New(store))
	s.Downloads = d
	s.PublicURL = "https://pub.example.com"
	d.PublicURL = s.PublicURL // as sub2agentd does
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	p := &portal{t: t, srv: srv, store: store, c: &http.Client{Jar: newJar()}}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": key}); code != 200 {
		t.Fatal("login")
	}
	if _, out := p.do("GET", "/admin/api/me", nil); out["downloads"] != true || out["server_url"] != "https://pub.example.com" {
		t.Fatalf("me = %v", out)
	}
	res, err := http.Get(srv.URL + "/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), `BASE="https://pub.example.com"`) {
		t.Fatalf("install.sh = %d", res.StatusCode)
	}
	res, err = http.Get(srv.URL + "/download/SHA256SUMS")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("sums = %v", err)
	}
	res.Body.Close()
}
