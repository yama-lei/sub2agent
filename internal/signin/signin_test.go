package signin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
)

func openStore(t *testing.T) *controlplane.SQLiteProvider {
	t.Helper()
	box, err := crypto.NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	p, err := controlplane.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func testManager(t *testing.T, store *controlplane.SQLiteProvider, ep Endpoints) *Manager {
	m := New(store)
	m.Endpoints = ep
	m.AllowPrivate = true // the fake vendors are on loopback
	m.Timeout = 30 * time.Second
	return m
}

func fakeJWT(claims map[string]any) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "none"}) + "." + enc(claims) + ".sig"
}

func chatgptIDToken(account, email string) string {
	return fakeJWT(map[string]any{"email": email, "https://api.openai.com/auth": map[string]any{
		"chatgpt_account_id": account, "chatgpt_plan_type": "pro"}})
}

func waitState(t *testing.T, m *Manager, id string) State {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, ok := m.Status(id)
		if !ok {
			t.Fatalf("sign-in %s is gone", id)
		}
		if st.State != "waiting" {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("sign-in still waiting: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func accountByID(t *testing.T, store *controlplane.SQLiteProvider, id string) controlplane.AccountSummary {
	t.Helper()
	list, err := store.ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("no account %s in %+v", id, list)
	return controlplane.AccountSummary{}
}

// fakeChatGPT is auth.openai.com's device code, token and refresh endpoints.
type fakeChatGPT struct {
	t          *testing.T
	polls      atomic.Int32
	mu         sync.Mutex
	live       map[string]bool // refresh tokens that still work
	reused     atomic.Int32
	refreshes  atomic.Int32
	account    string
	gotHeaders http.Header
}

func (f *fakeChatGPT) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/accounts/deviceauth/usercode", func(w http.ResponseWriter, r *http.Request) {
		f.gotHeaders = r.Header.Clone()
		fmt.Fprint(w, `{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":"0"}`)
	})
	mux.HandleFunc("POST /api/accounts/deviceauth/token", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["device_auth_id"] != "dev-1" || in["user_code"] != "ABCD-1234" {
			http.Error(w, "bad device", http.StatusBadRequest)
			return
		}
		if f.polls.Add(1) < 3 {
			http.Error(w, `{"error":"pending"}`, http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"authorization_code":"dev-code","code_verifier":"dev-verifier"}`)
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			f.mu.Lock()
			ok := f.live[in["refresh_token"]]
			delete(f.live, in["refresh_token"])
			next := fmt.Sprintf("rt-%d", f.refreshes.Add(1))
			f.live[next] = true
			f.mu.Unlock()
			if !ok {
				f.reused.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":{"code":"refresh_token_reused","message":"already used"}}`)
				return
			}
			time.Sleep(20 * time.Millisecond) // widen the window two renewals could share
			fmt.Fprintf(w, `{"access_token":"at-%s","refresh_token":%q,"id_token":%q}`, next, next, chatgptIDToken(f.account, "dev@example.com"))
			return
		}
		_ = r.ParseForm()
		want := map[string]string{"grant_type": "authorization_code", "client_id": codexClientID}
		for k, v := range want {
			if r.PostForm.Get(k) != v {
				http.Error(w, "bad "+k, http.StatusBadRequest)
				return
			}
		}
		code, verifier := r.PostForm.Get("code"), r.PostForm.Get("code_verifier")
		if !(code == "dev-code" && verifier == "dev-verifier" && strings.HasSuffix(r.PostForm.Get("redirect_uri"), "/deviceauth/callback")) &&
			!(code == "browser-code" && r.PostForm.Get("redirect_uri") == codexRedirect && verifier != "") {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.live["rt-0"] = true
		f.mu.Unlock()
		fmt.Fprintf(w, `{"access_token":"at-0","refresh_token":"rt-0","id_token":%q}`, chatgptIDToken(f.account, "dev@example.com"))
	})
	return mux
}

func newFakeChatGPT(t *testing.T) (*fakeChatGPT, Endpoints) {
	f := &fakeChatGPT{t: t, live: map[string]bool{}, account: "acct-1"}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, Endpoints{CodexIssuer: srv.URL, CodexToken: srv.URL + "/oauth/token"}
}

func TestCodexDeviceSignInAddsAccount(t *testing.T) {
	old := pollFloor
	pollFloor = 10 * time.Millisecond
	t.Cleanup(func() { pollFloor = old })
	fake, ep := newFakeChatGPT(t)
	store := openStore(t)
	m := testManager(t, store, ep)

	st, err := m.Start("codex", MethodDevice, Options{MaxConcurrency: 2})
	if err != nil {
		t.Fatal(err)
	}
	if st.UserCode != "ABCD-1234" || st.URL != ep.CodexIssuer+"/codex/device" || st.Paste != "" {
		t.Fatalf("started = %+v", st)
	}
	if fake.gotHeaders.Get("originator") != "codex_cli_rs" {
		t.Fatalf("originator header = %q", fake.gotHeaders.Get("originator"))
	}
	st = waitState(t, m, st.ID)
	if st.State != "done" || st.Email != "dev@example.com" || st.Plan != "pro" || st.Account == "" {
		t.Fatalf("finished = %+v", st)
	}
	a := accountByID(t, store, st.Account)
	if a.Agent != "codex" || a.Method != MethodDevice || a.MaxConcurrency != 2 || !a.HasCredentials || a.Name != "codex:dev@example.com" {
		t.Fatalf("account = %+v", a)
	}
	s, err := store.SignInOf(context.Background(), st.Account)
	if err != nil {
		t.Fatal(err)
	}
	var auth struct {
		Mode   string            `json:"auth_mode"`
		Tokens map[string]string `json:"tokens"`
	}
	if err := json.Unmarshal(s.Credentials[CodexAuthFile], &auth); err != nil || auth.Mode != "chatgpt" ||
		auth.Tokens["refresh_token"] != "rt-0" || auth.Tokens["account_id"] != "acct-1" {
		t.Fatalf("auth.json = %s (%v)", s.Credentials[CodexAuthFile], err)
	}
}

func TestCodexBrowserSignInAgainUpdatesSameAccount(t *testing.T) {
	_, ep := newFakeChatGPT(t)
	store := openStore(t)
	m := testManager(t, store, ep)
	var first string
	for i := 0; i < 2; i++ {
		st, err := m.Start("codex", MethodBrowser, Options{})
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(st.URL)
		state := u.Query().Get("state")
		if st.Paste != "address" || u.Query().Get("redirect_uri") != codexRedirect || u.Query().Get("code_challenge") == "" {
			t.Fatalf("started = %+v", st)
		}
		// an address from another sign-in (wrong state) is refused, and
		// the sign-in goes on
		if _, err := m.Submit(st.ID, codexRedirect+"?code=browser-code&state=forged"); err == nil {
			t.Fatal("a forged state was taken")
		}
		if _, err := m.Submit(st.ID, "http://evil.example:1455/auth/callback?code=browser-code&state="+state); err == nil {
			t.Fatal("an address on another host was taken")
		}
		st, err = m.Submit(st.ID, codexRedirect+"?code=browser-code&state="+state)
		if err != nil || st.State != "done" {
			t.Fatalf("submit = %+v, %v", st, err)
		}
		if i == 0 {
			first = st.Account
		} else if st.Account != first || !st.Existed {
			t.Fatalf("signing in again made account %s (existed=%v), want %s", st.Account, st.Existed, first)
		}
	}
	list, _ := store.ListAccounts(context.Background())
	if len(list) != 1 {
		t.Fatalf("accounts = %+v", list)
	}
}

// The live run found codex's rotating refresh token spent by two copies of
// one sign-in, which signed the account out. Renewals of one account are
// serialised, each from what the previous one stored.
func TestConcurrentRenewalsNeverReuseARotatedRefreshToken(t *testing.T) {
	fake, ep := newFakeChatGPT(t)
	store := openStore(t)
	m := testManager(t, store, ep)
	in, err := codexSignIn(chatgptIDToken("acct-1", "dev@example.com"), "at-0", "rt-0", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	in.Agent, in.Method = "codex", MethodImport
	fake.live["rt-0"] = true
	id, _, err := store.SaveSignIn(context.Background(), controlplane.SaveSignInParams{SignedIn: in})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.RenewSignIn(context.Background(), id, m.Renewer(true))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := fake.reused.Load(); n != 0 {
		t.Fatalf("%d renewals spent a refresh token already spent", n)
	}
	if a := accountByID(t, store, id); a.Status != "active" || a.RenewedAt.IsZero() {
		t.Fatalf("account = %+v", a)
	}
	s, _ := store.SignInOf(context.Background(), id)
	if !strings.Contains(string(s.Credentials[CodexAuthFile]), `"rt-8"`) {
		t.Fatalf("stored auth.json isn't the last renewal's: %s", s.Credentials[CodexAuthFile])
	}
}

func TestCodexRenewalOnlyWhenDue(t *testing.T) {
	fake, ep := newFakeChatGPT(t)
	store := openStore(t)
	m := testManager(t, store, ep)
	fresh := fakeJWT(map[string]any{"exp": time.Now().Add(5 * time.Hour).Unix()})
	in, _ := codexSignIn(chatgptIDToken("acct-1", "dev@example.com"), fresh, "rt-0", "", time.Now())
	in.Agent = "codex"
	fake.live["rt-0"] = true
	id, _, _ := store.SaveSignIn(context.Background(), controlplane.SaveSignInParams{SignedIn: in})
	if _, err := store.RenewSignIn(context.Background(), id, m.Renewer(false)); err != nil {
		t.Fatal(err)
	}
	if fake.refreshes.Load() != 0 {
		t.Fatal("a fresh sign-in was renewed before a session")
	}
	// an API-key auth.json has nothing to renew with, even when forced,
	// and isn't taken for a signed-out account
	key := controlplane.SignedIn{Agent: "codex", Identity: "api-key:1",
		Credentials: map[string][]byte{CodexAuthFile: []byte(`{"OPENAI_API_KEY":"sk-test","tokens":null}`)}}
	id2, _, err := store.SaveSignIn(context.Background(), controlplane.SaveSignInParams{SignedIn: key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RenewSignIn(context.Background(), id2, m.Renewer(true)); err != nil {
		t.Fatal(err)
	}
	if a := accountByID(t, store, id2); a.Status != "active" {
		t.Fatalf("API-key account = %+v", a)
	}
}

func TestAgyRenewalSkippedWithoutClientSecret(t *testing.T) {
	const envName = "SUB2AGENTD_ANTIGRAVITY_CLIENT_SECRET"
	t.Setenv(envName, "")
	store := openStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("Google got a request without a configured client secret")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	m := testManager(t, store, Endpoints{GoogleToken: srv.URL})
	stored := controlplane.StoredSignIn{Agent: "agy", Credentials: map[string][]byte{
		AgyTokenFile: []byte(`{"token":{"refresh_token":"test-refresh","expiry":"2000-01-01T00:00:00Z"}}`),
	}}
	creds, err := m.Renewer(true)(context.Background(), stored)
	if err != nil || creds != nil {
		t.Fatalf("Google refresh without secret = %v, %v; want nil, nil", creds, err)
	}
}

// fakeAgy is `agy acp --login` as far as the portal sees it: it prints a
// Google OAuth URL, reads an authorization code or full callback URL on
// stdin, and saves .gemini/antigravity-cli/antigravity-oauth-token in $HOME.
const fakeAgy = `#!/bin/sh
[ "$1 $2" = "acp --login" ] || { echo "bad args: $*"; exit 2; }
[ -n "$HTTPS_PROXY" ] || { echo "no proxy"; exit 2; }
[ -z "$DBUS_SESSION_BUS_ADDRESS" ] || { echo "leaked dbus"; exit 2; }
cat <<'OUT'
Open this link in a browser to log in with Google:

  https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com&code_challenge=abc&code_challenge_method=S256&prompt=consent&redirect_uri=https%3A%2F%2Fantigravity.google%2Foauth-callback&response_type=code&scope=openid&state=st

Then paste the authorization code, or the full URL of the page you land on, and press Enter:
OUT
read answer
case "$answer" in
  g-code|"https://antigravity.google/oauth-callback?state=st&code=g-code")
    mkdir -p "$HOME/.gemini/antigravity-cli"
    printf '{"token":{"access_token":"ya29.a","refresh_token":"1//g-refresh","expiry":"2099-01-01T00:00:00Z","expires_in":3599,"token_type":"Bearer"},"auth_method":"consumer","id_token_email":"Agy.User@example.com"}' > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
    ;;
  *)
    echo "login failed: invalid authorization code"
    exit 1
    ;;
esac
`

func TestAgyCLISignInWorksWithoutClientSecret(t *testing.T) {
	t.Setenv(antigravityClientSecretEnv, "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/tmp/should-not-leak")
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	browser := filepath.Join(dir, "browser")
	if err := os.WriteFile(agy, []byte(fakeAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(browser, []byte("#!/bin/sh\nprintf %s \"$1\" > \"$"+OpenedURLEnv+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	m := testManager(t, store, DefaultEndpoints)
	m.AgyBin, m.Browser, m.ScratchDir = agy, browser, filepath.Join(dir, "scratch")

	// Rejected input keeps the error surfaced and cleans up scratch.
	st, err := m.Start("agy", "", Options{Name: "team agy"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(st.URL, "https://accounts.google.com/o/oauth2/auth?") || st.Paste != "code-or-address" {
		t.Fatalf("started = %+v", st)
	}
	if _, err := m.Submit(st.ID, "bad\nline"); err == nil {
		t.Fatal("multiline input was accepted")
	}
	if st, err = m.Submit(st.ID, "wrong-code"); err == nil || st.State != "failed" || !strings.Contains(st.Error, "invalid authorization code") {
		t.Fatalf("bad code = %+v, %v", st, err)
	}

	// Both a bare code and a full callback URL succeed.
	for _, answer := range []string{"g-code", "https://antigravity.google/oauth-callback?state=st&code=g-code"} {
		st, err := m.Start("agy", MethodGoogle, Options{Name: "team agy"})
		if err != nil {
			t.Fatal(err)
		}
		st, err = m.Submit(st.ID, answer)
		if err != nil || st.State != "done" || st.Email != "Agy.User@example.com" {
			t.Fatalf("submit %q = %+v, %v", answer, st, err)
		}
		a := accountByID(t, store, st.Account)
		if a.Name != "team agy" || a.Agent != "agy" || a.Method != MethodGoogle {
			t.Fatalf("account = %+v", a)
		}
		s, _ := store.SignInOf(context.Background(), st.Account)
		var tok agyStored
		if err := json.Unmarshal(s.Credentials[AgyTokenFile], &tok); err != nil || tok.Token["refresh_token"] != "1//g-refresh" ||
			tok.Email != "Agy.User@example.com" || tok.Token["expiry"] == nil {
			t.Fatalf("token file = %s (%v)", s.Credentials[AgyTokenFile], err)
		}
	}

	// All scratch HOME dirs are deleted after exit.
	deadline := time.Now().Add(5 * time.Second)
	for {
		left, _ := os.ReadDir(m.ScratchDir)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scratch left behind: %v", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAgyCLISignInPrefersBrowserOpenedURL(t *testing.T) {
	t.Setenv(antigravityClientSecretEnv, "")
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	browser := filepath.Join(dir, "browser")
	script := `#!/bin/sh
echo "https://accounts.google.com/o/oauth2/auth?short=1"
sleep 0.1
"$BROWSER" "https://accounts.google.com/o/oauth2/auth?full=1&state=st"
read answer
[ "$answer" = "g-code" ] || exit 1
mkdir -p "$HOME/.gemini/antigravity-cli"
printf '{"token":{"access_token":"ya29.a","refresh_token":"1//r"},"id_token_email":"b@example.com"}' > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
`
	if err := os.WriteFile(agy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(browser, []byte("#!/bin/sh\nprintf %s \"$1\" > \"$"+OpenedURLEnv+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	m := testManager(t, store, DefaultEndpoints)
	m.AgyBin, m.Browser, m.ScratchDir = agy, browser, filepath.Join(dir, "scratch")
	st, err := m.Start("agy", MethodGoogle, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if st.URL != "https://accounts.google.com/o/oauth2/auth?full=1&state=st" {
		t.Fatalf("URL = %s, want browser-opened full link", st.URL)
	}
	if st, err := m.Submit(st.ID, "g-code"); err != nil || st.State != "done" || st.Email != "b@example.com" {
		t.Fatalf("submit = %+v, %v", st, err)
	}
}

func TestAgyCLISignInMissingBinary(t *testing.T) {
	t.Setenv(antigravityClientSecretEnv, "")
	m := testManager(t, openStore(t), DefaultEndpoints)
	m.AgyBin = filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := m.Start("agy", MethodGoogle, Options{}); err == nil || !strings.Contains(err.Error(), "agy") {
		t.Fatalf("missing agy err = %v", err)
	}
}

// fakeGoogle is Google's token and userinfo endpoints for testing optional
// server-side renewal when SUB2AGENTD_ANTIGRAVITY_CLIENT_SECRET is set.
func fakeGoogle(t *testing.T, refuseRefresh bool) Endpoints {
	const testSecret = "antigravity-test"
	t.Setenv(antigravityClientSecretEnv, testSecret)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("client_id") != antigravityApp.clientID || r.PostForm.Get("client_secret") != testSecret {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			if refuseRefresh {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
				return
			}
			fmt.Fprint(w, `{"access_token":"ya29.b","expires_in":3599,"token_type":"Bearer"}`)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return Endpoints{GoogleAuthorize: "https://accounts.example/auth", GoogleToken: srv.URL + "/token", GoogleUserInfo: srv.URL + "/userinfo"}
}

func TestAgyRenewalWithClientSecret(t *testing.T) {
	store := openStore(t)
	m := testManager(t, store, fakeGoogle(t, false))
	in, err := importAgy([]byte(`{"token":{"access_token":"ya29.a","refresh_token":"1//g-refresh","expiry":"2000-01-01T00:00:00Z"},"id_token_email":"Agy.User@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	in.Agent, in.Method = "agy", MethodGoogle
	id, _, err := store.SaveSignIn(context.Background(), controlplane.SaveSignInParams{SignedIn: in})
	if err != nil {
		t.Fatal(err)
	}
	if due, _ := agyRenewDue(in.Credentials[AgyTokenFile], time.Now()); !due {
		t.Fatal("an expiring agy token isn't due")
	}
	creds, err := store.RenewSignIn(context.Background(), id, m.Renewer(true))
	if err != nil || !strings.Contains(string(creds[AgyTokenFile]), "ya29.b") || !strings.Contains(string(creds[AgyTokenFile]), "1//g-refresh") {
		t.Fatalf("renewed = %s, %v", creds[AgyTokenFile], err)
	}
}

func TestRevokedAgySignInDisablesAccount(t *testing.T) {
	store := openStore(t)
	m := testManager(t, store, fakeGoogle(t, true))
	in, err := importAgy([]byte(`{"token":{"access_token":"a","refresh_token":"r","expiry":"2000-01-01T00:00:00Z"},"id_token_email":"x@example.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	in.Agent = "agy"
	id, _, _ := store.SaveSignIn(context.Background(), controlplane.SaveSignInParams{SignedIn: in})
	_, err = store.RenewSignIn(context.Background(), id, m.Renewer(false))
	var refused *controlplane.Refused
	if !errorsAs(err, &refused) {
		t.Fatalf("renewal = %v, want refused", err)
	}
	if a := accountByID(t, store, id); a.Status != "disabled" || !strings.HasPrefix(a.LastError, "signed out") {
		t.Fatalf("account = %+v", a)
	}
}

func TestImportsAndSetupToken(t *testing.T) {
	store := openStore(t)
	m := testManager(t, store, DefaultEndpoints)
	agy := `{"token":{"access_token":"a","refresh_token":"r"},"id_token_email":"k@example.com"}`
	for _, c := range []struct{ agent, method, text, want string }{
		{"agy", MethodImport, "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(agy)), "k@example.com"},
		{"agy", MethodImport, fmt.Sprintf("go-keyring-encoded:%x", agy), "k@example.com"},
		{"codex", MethodImport, `{"auth_mode":"chatgpt","tokens":{"id_token":"` + chatgptIDToken("a2", "c@example.com") + `","access_token":"x","refresh_token":"y"}}`, "c@example.com"},
		{"claude", MethodSetupToken, "  sk-ant-oat01-" + strings.Repeat("A", 40) + "\n", ""},
		{"claude", MethodImport, `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","subscriptionType":"max"}}`, ""},
	} {
		st, err := m.Start(c.agent, c.method, Options{Text: c.text})
		if err != nil || st.State != "done" || st.Email != c.want {
			t.Fatalf("%s %s: %+v, %v", c.agent, c.method, st, err)
		}
	}
	for _, c := range []struct{ agent, method, text string }{
		{"claude", MethodSetupToken, "sk-ant-api03-notasetuptoken"},
		{"claude", MethodSetupToken, "sk-ant-oat01-" + strings.Repeat("A", 40) + " extra"},
		{"agy", MethodImport, `{"not":"agy"}`},
		{"codex", MethodImport, `{"auth_mode":"chatgpt","tokens":{"access_token":"x"}}`},
		{"codex", MethodGoogle, ""},
	} {
		if st, err := m.Start(c.agent, c.method, Options{Text: c.text}); err == nil {
			t.Fatalf("%s %s %q was taken: %+v", c.agent, c.method, c.text, st)
		}
	}
	// a setup-token goes in the account's environment, not a file
	list, _ := store.ListAccounts(context.Background())
	for _, a := range list {
		if a.Method != MethodSetupToken {
			continue
		}
		s, _ := store.SignInOf(context.Background(), a.ID)
		if !strings.HasPrefix(s.Env["CLAUDE_CODE_OAUTH_TOKEN"], "sk-ant-oat01-") {
			t.Fatalf("setup-token env = %v", s.Env)
		}
		return
	}
	t.Fatal("no setup-token account")
}

func TestTookOpenedURL(t *testing.T) {
	f := filepath.Join(t.TempDir(), "opened")
	t.Setenv(OpenedURLEnv, f)
	if TookOpenedURL([]string{"serve"}) || TookOpenedURL([]string{"http://x"}) {
		t.Fatal("took a non-browser call")
	}
	if !TookOpenedURL([]string{"https://claude.ai/oauth/authorize?x=1"}) {
		t.Fatal("didn't take the page")
	}
	if b, _ := os.ReadFile(f); string(b) != "https://claude.ai/oauth/authorize?x=1" {
		t.Fatalf("wrote %q", b)
	}
	t.Setenv(OpenedURLEnv, "")
	if TookOpenedURL([]string{"https://claude.ai/"}) {
		t.Fatal("took a page without the env")
	}
}

// fakeClaude is `claude auth login --claudeai` as far as the portal sees
// it: it opens the sign-in page with $BROWSER, prints it, waits for the
// pasted code and keeps the sign-in in $CLAUDE_CONFIG_DIR.
const fakeClaude = `#!/bin/sh
[ "$1 $2 $3" = "auth login --claudeai" ] || { echo "bad args: $*"; exit 2; }
[ -n "$HTTPS_PROXY" ] || { echo "no proxy"; exit 2; }
url='https://claude.ai/oauth/authorize?code=true&client_id=x&redirect_uri=https%3A%2F%2Fconsole.anthropic.com%2Foauth%2Fcode%2Fcallback&state=st'
# the live CLI prints a short 79-column link and gives $BROWSER the whole one
printf 'If the browser didn'"'"'t open, visit:\nhttps://claude.ai/oauth/authorize?z-SHORTFORM\n'
sleep 0.2
"$BROWSER" "$url"
printf 'Paste code here if prompted > '
read code
[ "$code" = "the-code#st" ] || { echo "OAuth error: Invalid code"; exit 1; }
printf '{"claudeAiOauth":{"accessToken":"sk-ant-oat01-a","refreshToken":"sk-ant-ort01-r","subscriptionType":"max"}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
printf '{"oauthAccount":{"emailAddress":"cl@example.com","accountUuid":"uuid-1","organizationUuid":"org-1"}}' > "$CLAUDE_CONFIG_DIR/.claude.json"
echo "Login successful."
`

func TestClaudeCLISignIn(t *testing.T) {
	dir := t.TempDir()
	claude := filepath.Join(dir, "claude")
	browser := filepath.Join(dir, "browser")
	if err := os.WriteFile(claude, []byte(fakeClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(browser, []byte("#!/bin/sh\nprintf %s \"$1\" > \"$"+OpenedURLEnv+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	store := openStore(t)
	m := testManager(t, store, DefaultEndpoints)
	m.ClaudeBin, m.Browser, m.ScratchDir = claude, browser, filepath.Join(dir, "scratch")

	for _, bad := range []bool{true, false} {
		st, err := m.Start("claude", MethodCLI, Options{})
		if err != nil {
			t.Fatal(err)
		}
		// The live run showed the printed link cut short; the portal must
		// hand out the one Claude Code gave its browser.
		if !strings.HasPrefix(st.URL, "https://claude.ai/oauth/authorize?code=true&client_id=x") || st.Paste != "code" {
			t.Fatalf("started = %+v", st)
		}
		if _, err := m.Submit(st.ID, "no hash here"); err == nil {
			t.Fatal("a code without its state was taken")
		}
		if bad {
			st, err = m.Submit(st.ID, "wrong#st")
			if err == nil || st.State != "failed" || !strings.Contains(st.Error, "Invalid code") {
				t.Fatalf("bad code = %+v, %v", st, err)
			}
			continue
		}
		st, err = m.Submit(st.ID, "the-code#st")
		if err != nil || st.State != "done" || st.Email != "cl@example.com" {
			t.Fatalf("submit = %+v, %v", st, err)
		}
		s, _ := store.SignInOf(context.Background(), st.Account)
		if !strings.Contains(string(s.Credentials[".claude/.credentials.json"]), "sk-ant-ort01-r") ||
			!strings.Contains(string(s.Credentials[".claude/oauth-account.json"]), "uuid-1") {
			t.Fatalf("stored = %v", s.Credentials)
		}
	}
	// the scratch config dirs, tokens and all, are gone
	deadline := time.Now().Add(5 * time.Second)
	for {
		left, _ := os.ReadDir(m.ScratchDir)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scratch left behind: %v", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func errorsAs(err error, target any) bool { return errors.As(err, target) }

// A vendor API key may be spent at a custom endpoint. It travels with the
// account in the vendor's own base-URL variable, the same way the key does,
// so every session of that account reaches the relay instead of the vendor.
func TestVendorAPIKeyTakesACustomEndpoint(t *testing.T) {
	codexKey := "sk-proj-" + strings.Repeat("A", 45)
	claudeKey := "sk-ant-api03-" + strings.Repeat("B", 45)

	codex, err := apiKeySignIn("codex", codexKey, "https://relay.example/v1/")
	if err != nil {
		t.Fatalf("codex: %v", err)
	}
	if codex.Env["OPENAI_BASE_URL"] != "https://relay.example/v1" {
		t.Fatalf("codex endpoint = %v", codex.Env)
	}
	if len(codex.Credentials[CodexAuthFile]) == 0 || codex.Env["OPENAI_API_KEY"] != "" {
		t.Fatalf("a custom endpoint changed how codex keeps its key: %v", codex)
	}

	claude, err := apiKeySignIn("claude", claudeKey, "http://127.0.0.1:4000/v1")
	if err != nil {
		t.Fatalf("claude: %v", err)
	}
	if claude.Env["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:4000/v1" || claude.Env["ANTHROPIC_API_KEY"] != claudeKey {
		t.Fatalf("claude env = %v", claude.Env)
	}

	plain, err := apiKeySignIn("codex", codexKey, "")
	if err != nil || len(plain.Env) != 0 {
		t.Fatalf("no endpoint should keep the vendor's own: %v, %v", plain.Env, err)
	}

	// The endpoint carries the key, so a plain-http one anywhere but this
	// machine is refused before anything is stored.
	if _, err := apiKeySignIn("claude", claudeKey, "http://relay.example/v1"); err == nil {
		t.Fatal("a plain-http endpoint on another host was taken")
	}
	if _, err := apiKeySignIn("codex", codexKey, "https://user:pass@relay.example"); err == nil {
		t.Fatal("an endpoint with credentials in it was taken")
	}
}

// The endpoint belongs to API key accounts; a subscription sign-in that
// names one is refused rather than having it silently ignored.
func TestCustomEndpointGoesWithAnAPIKeySignInOnly(t *testing.T) {
	m := testManager(t, openStore(t), DefaultEndpoints)
	_, err := m.Start("claude", MethodSetupToken, Options{
		Text:     "sk-ant-oat01-" + strings.Repeat("C", 40),
		Endpoint: "https://relay.example/v1",
	})
	if err == nil || !strings.Contains(err.Error(), "API key") {
		t.Fatalf("setup-token with an endpoint = %v", err)
	}
}
