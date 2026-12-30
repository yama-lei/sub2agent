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

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/install"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/signin"
)

type portal struct {
	t     *testing.T
	srv   *httptest.Server
	store *controlplane.SQLiteProvider
	api   *Server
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
	setLogin(t, store, adminID, "root@example.com", rootPW, false)
	aliceID, userKey, _ := store.CreateUser(ctx, "alice", []string{"claude"}, 0)
	setLogin(t, store, aliceID, "alice@example.com", alicePW, false)
	api := New(store, signin.New(store))
	api.Info.Agents = []string{"claude", "codex"}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	return &portal{t: t, srv: srv, store: store, api: api, c: &http.Client{Jar: jar}}, adminKey, userKey
}

const (
	rootPW  = "root-password-1"
	alicePW = "alice-password-1"
)

var (
	asRoot  = map[string]string{"login": "root@example.com", "password": rootPW}
	asAlice = map[string]string{"login": "alice@example.com", "password": alicePW}
)

func setLogin(t *testing.T, store *controlplane.SQLiteProvider, id, email, pw string, oneTime bool) {
	t.Helper()
	h, err := password.Hash(pw)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateUser(context.Background(), id, controlplane.UpdateUserParams{Email: &email}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPasswordHash(context.Background(), id, h, oneTime); err != nil {
		t.Fatal(err)
	}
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
	p, _, _ := newPortal(t)

	if code, _ := p.do("GET", "/admin/api/accounts", nil); code != http.StatusUnauthorized {
		t.Fatalf("accounts without signing in = %d", code)
	}
	if code, out := p.do("POST", "/admin/api/login", asRoot); code != 200 {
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

	// a user made in the portal signs in with email and a one-time password
	code, out = p.do("POST", "/admin/api/users", map[string]any{"name": "bob", "email": "bob@example.com", "password": "bob-first-pass",
		"allowed_agents": []string{"codex"}, "daily_budget_usd": 5})
	if code != 200 || out["password"] != nil {
		t.Fatalf("create user = %d %v", code, out)
	}
	bob, err := p.store.User(context.Background(), out["id"].(string))
	if err != nil || bob.Role != "user" || len(bob.AllowedAgents) != 1 || bob.DailyBudgetUSD != 5 || !bob.MustChangePassword {
		t.Fatalf("new user = %+v, %v", bob, err)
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
	p, _, _ := newPortal(t)
	p.do("POST", "/admin/api/login", asRoot)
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
	if code, _ := p.do("POST", "/admin/api/users", map[string]any{"name": "ok", "email": "ok@example.com"}, "Origin", p.srv.URL); code != 200 {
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
	p, _, _ := newPortal(t)
	for i := 0; i < loginTries; i++ {
		if code, _ := p.do("POST", "/admin/api/login", map[string]string{"login": "root@example.com", "password": "wrong-password"}); code != http.StatusUnauthorized {
			t.Fatalf("try %d = %d", i, code)
		}
	}
	if code, _ := p.do("POST", "/admin/api/login", asRoot); code != http.StatusTooManyRequests {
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

// The portal lives at / now: the root must serve the page (this was a
// 404 when Caddy sent / to the gateway), /admin/ stays as an alias, and
// /api mirrors /admin/api.
func TestPortalRootServesPageInsteadOf404(t *testing.T) {
	p, _, _ := newPortal(t)
	for _, path := range []string{"/", "/admin/"} {
		res, err := http.Get(p.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(b), "sub2agent") {
			t.Fatalf("GET %s = %d", path, res.StatusCode)
		}
	}
	// /admin keeps working but canonicalizes to /.
	noRedirect := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noRedirect.Get(p.srv.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound || res.Header.Get("Location") != "/" {
		t.Fatalf("GET /admin = %d location %q", res.StatusCode, res.Header.Get("Location"))
	}
	if code, _ := p.do("GET", "/api/accounts", nil); code != http.StatusUnauthorized {
		t.Fatalf("GET /api/accounts without signing in = %d, want 401", code)
	}
	if code, out := p.do("POST", "/api/login", asRoot); code != 200 {
		t.Fatalf("POST /api/login = %d %v", code, out)
	}
	if code, out := p.do("GET", "/api/me", nil); code != 200 || out["role"] != "admin" {
		t.Fatalf("GET /api/me = %d %v", code, out)
	}
	if code, out := p.do("GET", "/admin/api/me", nil); code != 200 || out["role"] != "admin" {
		t.Fatalf("GET /admin/api/me = %d %v", code, out)
	}
}

// A user who isn't an admin signs in to their own view: their keys, each
// of which they can see again to set up a machine, but none of the
// admin's pages.
func TestUserSignsInToOwnKeysButNotAdminPages(t *testing.T) {
	p, _, userKey := newPortal(t)
	if code, out := p.do("POST", "/admin/api/login", asAlice); code != 200 {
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
	if code, _ := a.do("POST", "/admin/api/login", asRoot); code != 200 {
		t.Fatal("admin login")
	}
	if code, _ := a.do("POST", "/admin/api/keys/"+secondID+"/reveal", map[string]any{}); code != 404 {
		t.Fatalf("admin revealed alice's key: %d", code)
	}
	if code, _ := a.do("DELETE", "/admin/api/keys/"+secondID, map[string]any{}); code != 404 {
		t.Fatalf("admin revoked alice's key: %d", code)
	}

	// a revoked key stops working; the portal session (a password one) stays
	if code, _ := p.do("DELETE", "/admin/api/keys/"+firstID, map[string]any{}); code != 200 {
		t.Fatalf("revoke = %d", code)
	}
	if _, err := p.store.Authenticate(context.Background(), userKey); err == nil {
		t.Fatal("a revoked key still works")
	}
	_, out = p.do("GET", "/admin/api/keys", nil)
	if ks := out["keys"].([]any); len(ks) != 1 || ks[0].(map[string]any)["name"] != "laptop" {
		t.Fatalf("keys after revoke = %v", out)
	}
}

// Cloud sync is ticked when a key is made, wants the password, and makes the
// server forget the key; turning it off leaves the key working.
func TestKeyWithCloudSync(t *testing.T) {
	p, _, userKey := newPortal(t)
	if code, out := p.do("POST", "/admin/api/login", asAlice); code != 200 {
		t.Fatalf("user login = %d %v", code, out)
	}
	ctx := context.Background()
	mk := func(pw string) (int, map[string]any) {
		return p.do("POST", "/admin/api/keys", map[string]any{"name": "laptop", "sync": true, "current_password": pw})
	}
	if code, _ := mk("not it"); code != http.StatusForbidden {
		t.Fatalf("a wrong password made a synced key: %d", code)
	}
	code, out := mk(alicePW)
	raw, _ := out["api_key"].(string)
	id, _ := out["id"].(string)
	if code != 200 || out["sync"] != true {
		t.Fatalf("new key = %d %v", code, out["error"])
	}
	synced := func(key string) bool {
		t.Helper()
		pr, err := p.store.Authenticate(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return pr.Sync
	}
	if !synced(raw) || synced(userKey) {
		t.Fatal("cloud sync is on for the wrong key")
	}
	list := func() map[string]any {
		t.Helper()
		_, out := p.do("GET", "/admin/api/keys", nil)
		for _, k := range out["keys"].([]any) {
			if k := k.(map[string]any); k["id"] == id {
				return k
			}
		}
		t.Fatalf("no key %s in %v", id, out)
		return nil
	}
	if k := list(); k["sync"] != true || k["revealable"] != false {
		t.Fatalf("synced key = %v", k)
	}
	if code, _ := p.do("POST", "/admin/api/keys/"+id+"/reveal", map[string]any{}); code != http.StatusConflict {
		t.Fatalf("revealed a synced key: %d", code)
	}

	// After a reset only a key that syncs can open the archive, and a
	// refused key is not left behind.
	pr, _ := p.store.Authenticate(ctx, raw)
	if err := p.store.ResetTranscriptKey(ctx, pr.UserID); err != nil {
		t.Fatal(err)
	}
	if code, _ := mk(alicePW); code != http.StatusConflict {
		t.Fatalf("a key after a reset = %d", code)
	}
	_, out = p.do("GET", "/admin/api/keys", nil)
	if n := len(out["keys"].([]any)); n != 2 {
		t.Fatalf("%d keys, want 2", n)
	}

	if code, _ := p.do("DELETE", "/admin/api/keys/"+id+"/sync", map[string]any{}); code != 200 {
		t.Fatalf("turning sync off = %d", code)
	}
	if synced(raw) || list()["sync"] != false {
		t.Fatal("cloud sync is still on")
	}
	if code, _ := p.do("DELETE", "/admin/api/keys/nope/sync", map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("unknown key = %d", code)
	}
}

// Taking an admin's role away shuts the admin pages to a session already
// open.
func TestAdminRoleRemovedTakesEffectAtOnce(t *testing.T) {
	p, _, _ := newPortal(t)
	if code, _ := p.do("POST", "/admin/api/login", asRoot); code != 200 {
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
	d, err := install.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	box, _ := crypto.NewBox(make([]byte, 32))
	store, err := controlplane.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	carol, _, _ := store.CreateUser(context.Background(), "carol", nil, 0)
	setLogin(t, store, carol, "carol@example.com", "carol-password-1", false)
	s := New(store, signin.New(store))
	s.Downloads = d
	s.PublicURL = "https://pub.example.com"
	d.PublicURL = s.PublicURL // as sub2agentd does
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	p := &portal{t: t, srv: srv, store: store, c: &http.Client{Jar: newJar()}}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"login": "carol", "password": "carol-password-1"}); code != 200 {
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

// The portal signs in with email (or user name) and password, never an
// API key; a wrong email and a wrong password look the same.
func TestPortalSignsInWithEmailAndPasswordNotKey(t *testing.T) {
	p, adminKey, _ := newPortal(t)
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"key": adminKey}); code != http.StatusBadRequest {
		t.Fatalf("key login = %d", code)
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"login": adminKey, "password": adminKey}); code != http.StatusUnauthorized {
		t.Fatalf("key as login = %d", code)
	}
	_, wrongPW := p.do("POST", "/admin/api/login", map[string]string{"login": "root@example.com", "password": "nope-nope-nope"})
	_, wrongUser := p.do("POST", "/admin/api/login", map[string]string{"login": "nobody@example.com", "password": "nope-nope-nope"})
	if wrongPW["error"] != wrongUser["error"] || wrongPW["error"] == nil {
		t.Fatalf("wrong password %v vs wrong email %v", wrongPW, wrongUser)
	}
	// a user from before passwords (no password yet) can't sign in at all
	if _, _, err := p.store.CreateUser(context.Background(), "legacy", nil, 0); err != nil {
		t.Fatal(err)
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"login": "legacy", "password": ""}); code != http.StatusUnauthorized {
		t.Fatalf("passwordless login = %d", code)
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"login": "ROOT@example.com", "password": rootPW}); code != 200 {
		t.Fatalf("email in capitals = %d", code)
	}
	if code, _ := p.do("POST", "/admin/api/login", map[string]string{"login": "root", "password": rootPW}); code != 200 {
		t.Fatalf("user name = %d", code)
	}
}

// A password the user didn't choose (generated, or set by an admin) only
// lets them set their own; doing so signs out their other sessions.
func TestOneTimePasswordMustBeReplacedFirst(t *testing.T) {
	a, _, _ := newPortal(t)
	if code, _ := a.do("POST", "/admin/api/login", asRoot); code != 200 {
		t.Fatal("admin login")
	}
	code, out := a.do("POST", "/admin/api/users", map[string]any{"email": "Dana@Example.com", "allowed_agents": []string{"claude"}})
	otp, _ := out["password"].(string)
	if code != 200 || len(otp) != 16 || out["name"] != "dana" || out["email"] != "dana@example.com" {
		t.Fatalf("create = %d %v", code, out)
	}
	if code, _ := a.do("POST", "/admin/api/users", map[string]any{"name": "eve"}); code != http.StatusBadRequest {
		t.Fatalf("user without email = %d", code)
	}
	if code, _ := a.do("POST", "/admin/api/users", map[string]any{"email": "dana@example.com", "name": "dana2"}); code != http.StatusConflict {
		t.Fatalf("same email = %d", code)
	}

	u := &portal{t: t, srv: a.srv, store: a.store, c: &http.Client{Jar: newJar()}}
	other := &portal{t: t, srv: a.srv, store: a.store, c: &http.Client{Jar: newJar()}}
	for _, q := range []*portal{u, other} {
		if code, _ := q.do("POST", "/admin/api/login", map[string]string{"login": "dana@example.com", "password": otp}); code != 200 {
			t.Fatalf("one-time login = %d", code)
		}
	}
	if code, out := u.do("GET", "/admin/api/me", nil); code != 200 || out["must_change_password"] != true {
		t.Fatalf("me = %d %v", code, out)
	}
	for _, r := range []string{"/admin/api/keys"} {
		if code, out := u.do("GET", r, nil); code != http.StatusForbidden || out["code"] != "password_change" {
			t.Fatalf("%s before setting a password = %d %v", r, code, out)
		}
	}
	if code, _ := u.do("POST", "/admin/api/account/password", map[string]string{"current_password": "wrong-wrong", "new_password": "dana-own-pass"}); code != http.StatusForbidden {
		t.Fatalf("wrong current = %d", code)
	}
	if code, _ := u.do("POST", "/admin/api/account/password", map[string]string{"current_password": otp, "new_password": otp}); code != http.StatusBadRequest {
		t.Fatalf("same password = %d", code)
	}
	if code, _ := u.do("POST", "/admin/api/account/password", map[string]string{"current_password": otp, "new_password": "short"}); code != http.StatusBadRequest {
		t.Fatalf("short password = %d", code)
	}
	if code, _ := u.do("POST", "/admin/api/account/password", map[string]string{"current_password": otp, "new_password": "dana-own-pass"}); code != 200 {
		t.Fatalf("set password = %d", code)
	}
	if code, _ := u.do("GET", "/admin/api/keys", nil); code != 200 {
		t.Fatalf("keys after setting a password = %d", code)
	}
	if code, _ := other.do("GET", "/admin/api/me", nil); code != http.StatusUnauthorized {
		t.Fatalf("the other session survived = %d", code)
	}
	if code, _ := other.do("POST", "/admin/api/login", map[string]string{"login": "dana", "password": otp}); code != http.StatusUnauthorized {
		t.Fatalf("the one-time password still works = %d", code)
	}
	if code, _ := other.do("POST", "/admin/api/login", map[string]string{"login": "dana", "password": "dana-own-pass"}); code != 200 {
		t.Fatalf("own password = %d", code)
	}
	if code, _ := u.do("POST", "/admin/api/account/email", map[string]string{"current_password": "dana-own-pass", "email": "root@example.com"}); code != http.StatusConflict {
		t.Fatalf("taking another's email = %d", code)
	}
	if code, _ := u.do("POST", "/admin/api/account/email", map[string]string{"current_password": "dana-own-pass", "email": "d@example.net"}); code != 200 {
		t.Fatalf("change email = %d", code)
	}
}

// An admin resets a password (one-time, signs the user out), disables a
// user (portal and keys stop at once), and can't lock themselves out.
func TestAdminManagesUsers(t *testing.T) {
	a, _, userKey := newPortal(t)
	u := &portal{t: t, srv: a.srv, store: a.store, c: &http.Client{Jar: newJar()}}
	if code, _ := a.do("POST", "/admin/api/login", asRoot); code != 200 {
		t.Fatal("admin login")
	}
	if code, _ := u.do("POST", "/admin/api/login", asAlice); code != 200 {
		t.Fatal("alice login")
	}
	_, out := a.do("GET", "/admin/api/users", nil)
	ids := map[string]string{}
	for _, x := range out["users"].([]any) {
		m := x.(map[string]any)
		ids[m["name"].(string)] = m["id"].(string)
		if _, has := m["password_hash"]; has {
			t.Fatal("the user list shows password hashes")
		}
	}
	root, alice := ids["root"], ids["alice"]
	if code, _ := a.do("PATCH", "/admin/api/users/"+root, map[string]any{"role": "user"}); code != http.StatusBadRequest {
		t.Fatalf("self-demotion = %d", code)
	}
	if code, _ := a.do("PATCH", "/admin/api/users/"+root, map[string]any{"status": "disabled"}); code != http.StatusBadRequest {
		t.Fatalf("self-disable = %d", code)
	}
	if code, _ := a.do("PATCH", "/admin/api/users/nobody", map[string]any{"daily_budget_usd": 5}); code != http.StatusNotFound {
		t.Fatalf("patch nobody = %d", code)
	}
	if code, _ := a.do("PATCH", "/admin/api/users/"+alice, map[string]any{"daily_budget_usd": 5, "allowed_agents": []string{"claude", "codex"}}); code != 200 {
		t.Fatalf("patch = %d", code)
	}
	if usr, _ := a.store.User(context.Background(), alice); usr.DailyBudgetUSD != 5 || len(usr.AllowedAgents) != 2 {
		t.Fatalf("alice = %+v", usr)
	}

	code, out := a.do("POST", "/admin/api/users/"+alice+"/password", map[string]any{})
	otp, _ := out["password"].(string)
	if code != 200 || otp == "" {
		t.Fatalf("reset = %d %v", code, out)
	}
	if code, _ := u.do("GET", "/admin/api/me", nil); code != http.StatusUnauthorized {
		t.Fatalf("alice still signed in after a reset = %d", code)
	}
	if code, _ := u.do("POST", "/admin/api/login", map[string]string{"login": "alice", "password": otp}); code != 200 {
		t.Fatal("login with the reset password")
	}
	if code, _ := u.do("GET", "/admin/api/keys", nil); code != http.StatusForbidden {
		t.Fatalf("a reset password isn't one-time: %d", code)
	}
	if code, _ := a.do("POST", "/admin/api/users/"+root+"/password", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("own reset = %d", code)
	}

	if code, _ := a.do("PATCH", "/admin/api/users/"+alice, map[string]any{"status": "disabled"}); code != 200 {
		t.Fatalf("disable = %d", code)
	}
	if code, _ := u.do("GET", "/admin/api/me", nil); code != http.StatusUnauthorized {
		t.Fatalf("disabled user still signed in = %d", code)
	}
	if code, out := u.do("POST", "/admin/api/login", map[string]string{"login": "alice", "password": otp}); code != http.StatusForbidden {
		t.Fatalf("disabled login = %d %v", code, out)
	}
	if _, err := a.store.Authenticate(context.Background(), userKey); err == nil {
		t.Fatal("a disabled user's key still works")
	}
}

func TestPortalAddsAndRotatesVendorAPIKeys(t *testing.T) {
	p, _, _ := newPortal(t)
	if code, _ := p.do("POST", "/admin/api/login", asRoot); code != http.StatusOK {
		t.Fatalf("admin login: %d", code)
	}
	ctx := context.Background()
	for _, agent := range []string{"codex", "claude"} {
		t.Run(agent, func(t *testing.T) {
			p := *p
			p.t = t
			method := agent + "-apikey"
			prefix := "sk-proj-"
			if agent == "claude" {
				prefix = "sk-ant-api03-"
			}
			original := prefix + strings.Repeat("A", 45)
			replacement := prefix + strings.Repeat("B", 45)
			create := func(key, name string) string {
				t.Helper()
				code, st := p.do("POST", "/admin/api/signin", map[string]any{
					"agent": agent, "method": method, "text": key, "name": name, "endpoint": "https://relay.example/v1",
					"max_concurrency": 3, "priority": 87, "proxy_url": "socks5://proxy.example:1080",
				})
				id, _ := st["account_id"].(string)
				if code != http.StatusOK || st["state"] != "done" || id == "" {
					t.Fatalf("add %s key: status %d, state %v", agent, code, st["state"])
				}
				return id
			}
			id := create(original, agent+" metered")
			other := prefix + strings.Repeat("C", 45)
			create(other, agent+" spare")
			if code, _ := p.do("PATCH", "/admin/api/accounts/"+id, map[string]string{"status": "disabled"}); code != http.StatusOK {
				t.Fatalf("disable: %d", code)
			}
			rotate := func(key, target string) (int, map[string]any) {
				return p.do("POST", "/admin/api/signin", map[string]any{
					"agent": agent, "method": method, "text": key, "account_id": target,
				})
			}
			if code, _ := rotate(other, id); code != http.StatusBadRequest {
				t.Fatalf("rotation using a key in another row returned %d", code)
			}
			if code, _ := rotate(replacement, "missing"); code != http.StatusBadRequest {
				t.Fatalf("rotation of a missing account returned %d", code)
			}
			code, st := rotate(replacement, id)
			if code != http.StatusOK || st["account_id"] != id || st["existed"] != true {
				t.Fatalf("rotation: status %d, account %v, existed %v", code, st["account_id"], st["existed"])
			}
			stored, err := p.store.SignInOf(ctx, id)
			if err != nil || stored.Status != "disabled" || stored.ProxyURL != "socks5://proxy.example:1080" {
				t.Fatalf("rotation changed proxy or status: %v", err)
			}
			if agent == "codex" {
				var auth map[string]string
				if err := json.Unmarshal(stored.Credentials[signin.CodexAuthFile], &auth); err != nil || auth["auth_mode"] != "apikey" || auth["OPENAI_API_KEY"] != replacement {
					t.Fatal("rotated Codex credential was not saved in native API key format")
				}
			} else if stored.Env["ANTHROPIC_API_KEY"] != replacement || len(stored.Credentials) != 0 {
				t.Fatal("rotated Claude API key was not saved as an environment credential")
			}
			// A replacement key keeps the account's endpoint...
			if got := stored.Env["OPENAI_BASE_URL"] + stored.Env["ANTHROPIC_BASE_URL"]; got != "https://relay.example/v1" {
				t.Fatalf("rotation changed the endpoint: %q", got)
			}
			// ...unless it names a new one.
			code, st = p.do("POST", "/admin/api/signin", map[string]any{
				"agent": agent, "method": method, "text": replacement, "account_id": id,
				"endpoint": "https://relay2.example/v1",
			})
			if code != http.StatusOK {
				t.Fatalf("rotation with a new endpoint: %d", code)
			}
			if stored, err = p.store.SignInOf(ctx, id); err != nil {
				t.Fatal(err)
			}
			if got := stored.Env["OPENAI_BASE_URL"] + stored.Env["ANTHROPIC_BASE_URL"]; got != "https://relay2.example/v1" {
				t.Fatalf("rotation ignored the new endpoint: %q", got)
			}
			rows, err := p.store.ListAccounts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range rows {
				if row.ID == id {
					found = true
					if row.Method != method || row.Name != agent+" metered" || row.Priority != 87 || row.MaxConcurrency != 3 {
						t.Fatal("rotation changed pool metadata")
					}
				}
			}
			if !found {
				t.Fatal("rotated row is missing")
			}
			_, list := p.do("GET", "/admin/api/accounts", nil)
			for _, response := range []map[string]any{st, list} {
				raw, _ := json.Marshal(response)
				if bytes.Contains(raw, []byte(original)) || bytes.Contains(raw, []byte(replacement)) {
					t.Fatal("admin API disclosed a vendor key")
				}
			}
		})
	}
}

func TestPortalGuideDoesNotSuggestTheRemovedYoloFlag(t *testing.T) {
	p, _, _ := newPortal(t)
	res, err := http.Get(p.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	page, err := io.ReadAll(res.Body)
	if err != nil || !bytes.Contains(page, []byte("Run an agent in your project")) {
		t.Fatalf("could not read guide: %v", err)
	}
	if bytes.Contains(page, []byte("--yolo")) {
		t.Fatal("the portal still recommends an unsupported flag")
	}
}
