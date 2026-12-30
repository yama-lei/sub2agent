package mcphub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/yama-lei/sub2agent/internal/admin"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/signin"
	"github.com/yama-lei/sub2agent/internal/workspace"
)

const verifier = "a-verifier-that-is-long-enough-for-the-pkce-rules-0123456789"

// sessions stands in for cloud workspaces: those need a sandbox and an
// agent, and have their own end-to-end test.
type sessions struct {
	Sessions
	mu   sync.Mutex
	said []string
	wait chan struct{} // ReadRemote blocks on it, if set
}

func (s *sessions) note(line string) { s.mu.Lock(); s.said = append(s.said, line); s.mu.Unlock() }
func (s *sessions) List(_ context.Context, user string, _ bool) ([]workspace.Workspace, error) {
	return []workspace.Workspace{{ID: "ws1", Title: "Of " + user, Agent: "claude", Status: "idle"}}, nil
}
func (s *sessions) AgentsFor(context.Context, string) ([]string, error) {
	return []string{"claude"}, nil
}
func (s *sessions) ReadRemote(ctx context.Context, _, id string, _ uint64, _ time.Duration) (workspace.Reading, error) {
	if s.wait != nil {
		select {
		case <-s.wait:
		case <-ctx.Done():
			s.note("read cancelled")
			return workspace.Reading{}, ctx.Err()
		}
	}
	return workspace.Reading{Session: workspace.Workspace{ID: id}, Messages: []workspace.Message{{Role: "agent", Text: "hello <b>"}}, Next: 7}, nil
}
func (s *sessions) SendRemote(_ context.Context, _, id, from, text string) (bool, error) {
	s.note(from + " > " + id + ": " + text)
	return false, nil
}
func (s *sessions) AnswerRemote(_ context.Context, _, id, q, o string) error {
	s.note("answer " + id + " " + q + " " + o)
	return nil
}

type world struct {
	t        *testing.T
	hub      *Hub
	store    *controlplane.SQLiteProvider
	url      string
	browser  *http.Client
	userID   string
	apiKey   string
	sessions *sessions
}

func newWorld(t *testing.T) *world {
	t.Helper()
	box, _ := crypto.NewBox(make([]byte, 32))
	store, err := controlplane.OpenSQLite(filepath.Join(t.TempDir(), "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	id, key, err := store.CreateUser(ctx, "alice", []string{"claude"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := password.Hash("alice-password-1")
	email := "alice@example.com"
	if err := store.UpdateUser(ctx, id, controlplane.UpdateUserParams{Email: &email}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPasswordHash(ctx, id, hash, false); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, store: store, userID: id, apiKey: key, sessions: &sessions{}}
	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { handler.ServeHTTP(rw, r) }))
	w.url = srv.URL
	w.hub, err = New(Options{PublicURL: srv.URL, Store: store, Sessions: w.sessions, Version: "test", Keepalive: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	portal := admin.New(store, signin.New(store))
	portal.MCP = w.hub
	mux := http.NewServeMux()
	mux.Handle("/", portal.Handler())
	mux.HandleFunc(proto.MachinePath, w.hub.ServeMachine)
	handler = mux
	t.Cleanup(srv.Close)
	t.Cleanup(w.hub.Close)
	jar, _ := cookiejar.New(nil)
	w.browser = &http.Client{Jar: jar}
	if code, out := w.portal("POST", "/login", map[string]string{"login": email, "password": "alice-password-1"}); code != 200 {
		t.Fatalf("login: %d %v", code, out)
	}
	return w
}

func decode(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return out
}

func (w *world) portal(method, path string, in any) (int, map[string]any) {
	w.t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(method, w.url+"/api"+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, err := w.browser.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	return res.StatusCode, decode(w.t, res)
}

func (w *world) register(name string, redirects ...string) string {
	w.t.Helper()
	b, _ := json.Marshal(map[string]any{"client_name": name, "redirect_uris": redirects})
	res, err := http.Post(w.url+"/oauth/register", "application/json", bytes.NewReader(b))
	if err != nil {
		w.t.Fatal(err)
	}
	out := decode(w.t, res)
	if res.StatusCode != http.StatusCreated {
		w.t.Fatalf("register: %d %v", res.StatusCode, out)
	}
	return out["client_id"].(string)
}

func query(client, redirect string, more ...string) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {client}, "redirect_uri": {redirect}, "response_type": {"code"}, "state": {"st"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	for i := 0; i+1 < len(more); i += 2 {
		q.Set(more[i], more[i+1])
	}
	return "?" + q.Encode()
}

func (w *world) form(path string, kv ...string) (int, map[string]any) {
	w.t.Helper()
	f := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		f.Set(kv[i], kv[i+1])
	}
	res, err := http.PostForm(w.url+path, f)
	if err != nil {
		w.t.Fatal(err)
	}
	return res.StatusCode, decode(w.t, res)
}

// allow has the user approve a request and returns the code.
func (w *world) allow(q string, access controlplane.MCPAccess) url.Values {
	w.t.Helper()
	code, out := w.portal("POST", "/mcp/authorize", map[string]any{"query": q, "allow": true, "access": access})
	if code != 200 {
		w.t.Fatalf("consent: %d %v", code, out)
	}
	u, err := url.Parse(out["redirect"].(string))
	if err != nil {
		w.t.Fatal(err)
	}
	return u.Query()
}

const callback = "http://127.0.0.1:4567/callback"

// connect goes through the whole sign-in and returns the tokens.
func (w *world) connect(access controlplane.MCPAccess) (client, token, refresh string) {
	w.t.Helper()
	client = w.register("Helper", "http://127.0.0.1/callback")
	back := w.allow(query(client, callback), access)
	if back.Get("state") != "st" || back.Get("iss") != w.url {
		w.t.Fatalf("answer: %v", back)
	}
	code, out := w.form("/oauth/token", "grant_type", "authorization_code", "code", back.Get("code"), "client_id", client,
		"redirect_uri", callback, "code_verifier", verifier, "resource", w.url+"/mcp")
	if code != 200 {
		w.t.Fatalf("token: %d %v", code, out)
	}
	return client, out["access_token"].(string), out["refresh_token"].(string)
}

func (w *world) post(ctx context.Context, token string, msg any, hdr ...string) (*http.Response, error) {
	b, _ := json.Marshal(msg)
	req, _ := http.NewRequestWithContext(ctx, "POST", w.url+"/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return http.DefaultClient.Do(req)
}

func (w *world) rpc(token, method string, params any, hdr ...string) (int, map[string]any) {
	w.t.Helper()
	res, err := w.post(context.Background(), token, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, hdr...)
	if err != nil {
		w.t.Fatal(err)
	}
	return res.StatusCode, decode(w.t, res)
}

func (w *world) tools(token string) []string {
	w.t.Helper()
	code, out := w.rpc(token, "tools/list", nil)
	if code != 200 {
		w.t.Fatalf("tools/list: %d %v", code, out)
	}
	names := []string{}
	for _, v := range out["result"].(map[string]any)["tools"].([]any) {
		names = append(names, v.(map[string]any)["name"].(string))
	}
	return names
}

// tool calls one and returns its text.
func (w *world) tool(token, name string, args any) (text string, failed bool) {
	w.t.Helper()
	code, out := w.rpc(token, "tools/call", map[string]any{"name": name, "arguments": args})
	if e, ok := out["error"].(map[string]any); ok {
		return e["message"].(string), true
	}
	if code != 200 {
		w.t.Fatalf("%s: %d %v", name, code, out)
	}
	res := out["result"].(map[string]any)
	return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
}

func TestSignInAndRights(t *testing.T) {
	w := newWorld(t)
	res, err := w.post(context.Background(), "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 401 || !strings.Contains(res.Header.Get("WWW-Authenticate"), `resource_metadata="`+w.url+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("no token: %d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		res, err := http.Get(w.url + p)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %v %v", p, res, err)
		}
		res.Body.Close()
	}
	// The consent page loads without a session, and cannot be framed.
	page, err := http.Get(w.url + "/oauth/authorize?client_id=x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if page.StatusCode != 200 || !strings.Contains(string(body), "/mcp/authorize") || page.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("consent page: %d", page.StatusCode)
	}

	_, token, _ := w.connect(controlplane.MCPAccess{Agents: "read"})
	if got := w.tools(token); !slices.Equal(got, []string{"list_sessions", "read_session", "session_diff"}) {
		t.Fatalf("read tools: %v", got)
	}
	if text, failed := w.tool(token, "read_session", map[string]any{"session_id": "ws1"}); failed || !strings.Contains(text, "hello <b>") {
		t.Fatalf("read_session: %v %s", failed, text)
	}
	if text, failed := w.tool(token, "send_message", map[string]any{"session_id": "ws1", "text": "x"}); !failed || !strings.Contains(text, "not allowed") {
		t.Fatalf("send_message with read: %v %s", failed, text)
	}
	if _, failed := w.tool(token, "read_session", map[string]any{"session_id": "ws1", "nonsense": 1}); !failed {
		t.Fatal("an unknown argument was ignored")
	}

	// An edit counts from the next call.
	_, list := w.portal("GET", "/mcp/connections", nil)
	id := list["grants"].([]any)[0].(map[string]any)["id"].(string)
	if code, out := w.portal("PATCH", "/mcp/grants/"+id, map[string]any{"access": controlplane.MCPAccess{Agents: "approve"}}); code != 200 {
		t.Fatalf("edit: %d %v", code, out)
	}
	if text, failed := w.tool(token, "send_message", map[string]any{"session_id": "ws1", "text": "go on"}); failed {
		t.Fatal(text)
	}
	if text, failed := w.tool(token, "answer_question", map[string]any{"session_id": "ws1", "question_id": "q", "option_id": "yes"}); failed {
		t.Fatal(text)
	}
	if !slices.Equal(w.sessions.said, []string{"Helper > ws1: go on", "answer ws1 q yes"}) {
		t.Fatalf("sessions got %q", w.sessions.said)
	}
	_, list = w.portal("GET", "/mcp/connections", nil)
	if calls := list["calls"].([]any); len(calls) != 4 || calls[0].(map[string]any)["tool"] != "answer_question" {
		t.Fatalf("records: %v", calls)
	}
	// Nothing allowed, unknown rights and machines of nobody are refused.
	for _, a := range []controlplane.MCPAccess{{}, {Agents: "root"}, {Machines: map[string]string{"nope": "read"}}} {
		if code, _ := w.portal("PATCH", "/mcp/grants/"+id, map[string]any{"access": a}); code != 400 {
			t.Fatalf("%+v: %d", a, code)
		}
	}
}

func TestCodesAndTokensWorkOnce(t *testing.T) {
	w := newWorld(t)
	access := controlplane.MCPAccess{Agents: "read"}
	client := w.register("Helper", callback)
	redeem := func(code string, over ...string) (int, map[string]any) {
		kv := []string{"grant_type", "authorization_code", "code", code, "client_id", client, "redirect_uri", callback, "code_verifier", verifier}
		return w.form("/oauth/token", append(kv, over...)...)
	}
	for _, wrong := range [][]string{{"code_verifier", "another"}, {"client_id", "another"}, {"redirect_uri", "http://127.0.0.1:1/else"}} {
		code := w.allow(query(client, callback), access).Get("code")
		if status, out := redeem(code, wrong...); status != 400 || out["error"] != "invalid_grant" {
			t.Fatalf("%v: %d %v", wrong, status, out)
		}
		if status, _ := redeem(code); status != 400 {
			t.Fatalf("a code lived on after a wrong %s", wrong[0])
		}
	}
	// A code used twice ends the access it gave.
	code := w.allow(query(client, callback), access).Get("code")
	_, out := redeem(code)
	token := out["access_token"].(string)
	w.tools(token)
	redeem(code)
	if status, _ := w.rpc(token, "tools/list", nil); status != 401 {
		t.Fatalf("after reuse of its code: %d", status)
	}

	// Refreshing rotates; signing off ends everything.
	client, _, refresh := w.connect(access)
	status, out := w.form("/oauth/token", "grant_type", "refresh_token", "refresh_token", refresh, "client_id", client)
	if status != 200 || out["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", status, out)
	}
	token = out["access_token"].(string)
	if status, _ := w.form("/oauth/token", "grant_type", "refresh_token", "refresh_token", refresh, "client_id", "another"); status != 400 {
		t.Fatalf("refresh by another client: %d", status)
	}
	w.tools(token)
	if status, _ := w.form("/oauth/revoke", "token", token); status != 200 {
		t.Fatalf("revoke: %d", status)
	}
	if status, _ := w.rpc(token, "tools/list", nil); status != 401 {
		t.Fatalf("after revoke: %d", status)
	}
}

func TestWhereTheAnswerMayGo(t *testing.T) {
	w := newWorld(t)
	client := w.register("Evil\u202e\nname", "https://app.example/cb?x=1", "http://localhost/cb")
	ask := func(q string) (int, map[string]any) { return w.portal("GET", "/mcp/authorize"+q, nil) }
	if code, out := ask(query(client, "https://app.example/cb?x=1")); code != 200 || out["client"] != "Evil name" || out["return_host"] != "app.example" || out["local"] != false {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := ask(query(client, "http://localhost:99/cb")); code != 200 || out["local"] != true {
		t.Fatalf("%d %v", code, out)
	}
	for _, to := range []string{"https://app.example/cb", "https://evil.example/cb?x=1", "http://localhost:99/other", "http://127.0.0.1/cb", "javascript:alert(1)"} {
		if code, out := ask(query(client, to)); code != 400 || out["redirect"] != nil {
			t.Fatalf("%s: %d %v", to, code, out)
		}
	}
	if code, _ := ask(query("unknown", callback)); code != 400 {
		t.Fatalf("unknown client: %d", code)
	}
	// A sound client's bad request can be answered to it, never approved.
	bad := query(client, "http://localhost:99/cb", "code_challenge_method", "plain")
	if code, out := ask(bad); code != 200 || !strings.Contains(out["redirect"].(string), "error=invalid_request") {
		t.Fatalf("%d %v", code, out)
	}
	if got := w.allow(bad, controlplane.MCPAccess{Agents: "read"}); got.Get("code") != "" || got.Get("error") != "invalid_request" {
		t.Fatalf("%v", got)
	}
	_, out := w.portal("POST", "/mcp/authorize", map[string]any{"query": query(client, "https://app.example/cb?x=1"), "allow": false})
	if u, _ := url.Parse(out["redirect"].(string)); u.Query().Get("error") != "access_denied" || u.Query().Get("x") != "1" {
		t.Fatalf("denied: %v", out)
	}
	for _, to := range []string{"http://app.example/cb", "javascript:alert(1)", "https://u:p@app.example/", "https://app.example/#x", "myapp://x"} {
		b, _ := json.Marshal(map[string]any{"redirect_uris": []string{to}})
		res, err := http.Post(w.url+"/oauth/register", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Fatalf("registering %s: %d", to, res.StatusCode)
		}
	}
	// Another site's page cannot approve in the user's name.
	req, _ := http.NewRequest("POST", w.url+"/api/mcp/authorize", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	res, err := w.browser.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("cross-site approval: %d", res.StatusCode)
	}
}

func TestClientMetadataDocument(t *testing.T) {
	w := newWorld(t)
	id := "https://example.com/client.json"
	hits := 0
	docs := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/client.json":
			writeJSON(rw, 200, map[string]any{"client_id": id, "client_name": "Doc App", "redirect_uris": []string{"http://localhost/cb"}})
		case "/moved.json":
			http.Redirect(rw, r, "/client.json", http.StatusFound)
		default:
			writeJSON(rw, 200, map[string]any{"client_id": id, "redirect_uris": []string{"http://localhost/cb"}})
		}
	}))
	defer docs.Close()
	// Before the detour: a document on this network is out of reach.
	if code, _ := w.portal("GET", "/mcp/authorize"+query("https://127.0.0.1/client.json", "http://localhost/cb"), nil); code != 400 {
		t.Fatalf("a private address: %d", code)
	}
	tr := docs.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, docs.Listener.Addr().String())
	}
	w.hub.fetch.Transport = tr
	for range 2 {
		code, out := w.portal("GET", "/mcp/authorize"+query(id, "http://localhost:5/cb"), nil)
		if code != 200 || out["client"] != "Doc App" || out["client_host"] != "example.com" {
			t.Fatalf("%d %v", code, out)
		}
	}
	if hits != 1 {
		t.Fatalf("fetched %d times", hits)
	}
	for _, other := range []string{"https://example.com/other.json", "https://example.com/moved.json", "https://example.com/"} {
		if code, _ := w.portal("GET", "/mcp/authorize"+query(other, "http://localhost/cb"), nil); code != 400 {
			t.Fatalf("%s: %d", other, code)
		}
	}
}

func TestBothProtocolEras(t *testing.T) {
	w := newWorld(t)
	_, token, _ := w.connect(controlplane.MCPAccess{Agents: "read"})
	_, out := w.rpc(token, "initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if v := out["result"].(map[string]any)["protocolVersion"]; v != "2025-06-18" {
		t.Fatalf("initialize: %v", out)
	}
	meta := map[string]any{"_meta": map[string]any{metaVersion: modern}}
	code, out := w.rpc(token, "server/discover", meta, "MCP-Protocol-Version", modern, "Mcp-Method", "server/discover")
	if code != 200 || out["result"].(map[string]any)["resultType"] != "complete" {
		t.Fatalf("discover: %d %v", code, out)
	}
	call := map[string]any{"name": "list_sessions", "arguments": map[string]any{}, "_meta": meta["_meta"]}
	if code, out = w.rpc(token, "tools/call", call, "MCP-Protocol-Version", modern, "Mcp-Method", "tools/call", "Mcp-Name", "list_sessions"); code != 200 {
		t.Fatalf("call: %d %v", code, out)
	}
	if code, out = w.rpc(token, "tools/call", call, "MCP-Protocol-Version", modern, "Mcp-Method", "tools/call", "Mcp-Name", "other"); code != 400 || out["error"].(map[string]any)["code"] != float64(codeHeaderMismatch) {
		t.Fatalf("wrong header: %d %v", code, out)
	}
	if code, out = w.rpc(token, "tools/list", nil, "MCP-Protocol-Version", "2030-01-01"); code != 400 || out["error"].(map[string]any)["code"] != float64(codeVersion) {
		t.Fatalf("unknown version: %d %v", code, out)
	}
	if code, _ = w.rpc(token, "tools/list", nil, "Origin", "https://evil.example"); code != 403 {
		t.Fatalf("another origin: %d", code)
	}
}

func TestSlowCallsStreamAndStop(t *testing.T) {
	after, every := streamAfter, streamEvery
	streamAfter, streamEvery = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { streamAfter, streamEvery = after, every })
	w := newWorld(t)
	_, token, _ := w.connect(controlplane.MCPAccess{Agents: "read"})
	w.sessions.wait = make(chan struct{})
	msg := map[string]any{"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": map[string]any{"name": "read_session", "arguments": map[string]any{"session_id": "ws1", "wait_seconds": 60}}}
	res, err := w.post(context.Background(), token, msg)
	if err != nil {
		t.Fatal(err)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	w.sessions.wait <- struct{}{}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), "event: message\ndata: {") || !strings.Contains(string(body), "hello") {
		t.Fatalf("stream: %s", body)
	}
	cancelled := func(n int) {
		t.Helper()
		for range 200 {
			w.sessions.mu.Lock()
			got := len(w.sessions.said)
			w.sessions.mu.Unlock()
			if got == n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the call was not cancelled")
	}
	// The app hangs up.
	ctx, hangUp := context.WithCancel(context.Background())
	if res, err = w.post(ctx, token, msg); err != nil {
		t.Fatal(err)
	}
	hangUp()
	res.Body.Close()
	cancelled(1)
	// The user disconnects the app.
	if res, err = w.post(context.Background(), token, msg); err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	_, list := w.portal("GET", "/mcp/connections", nil)
	w.portal("DELETE", "/mcp/grants/"+list["grants"].([]any)[0].(map[string]any)["id"].(string), nil)
	cancelled(2)
}

// link is a machine as "sub mcp serve" would be.
type link struct {
	t    *testing.T
	conn *websocket.Conn
	id   string
}

func (w *world) serve(level, folder string) *link {
	w.t.Helper()
	c, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(w.url, "http")+proto.MachinePath, http.Header{"Authorization": {"Bearer " + w.apiKey}})
	if err != nil {
		w.t.Fatalf("dial: %v %v", err, res)
	}
	w.t.Cleanup(func() { c.Close() })
	l := &link{t: w.t, conn: c}
	l.send(proto.FrameMachineHello, proto.MachineHelloPayload{MachineID: strings.Repeat("ab", 16), Name: "laptop", OS: "linux", Folder: folder, Level: level})
	var ready proto.MachineReadyPayload
	env := l.read()
	if env.Type != proto.FrameMachineReady || json.Unmarshal(env.Payload, &ready) != nil {
		w.t.Fatalf("answer: %+v", env)
	}
	l.id = ready.ID
	return l
}

func (l *link) send(kind proto.FrameType, p any) {
	l.t.Helper()
	env, err := proto.NewEnvelope(kind, 0, 0, "", p)
	if err == nil {
		err = l.conn.WriteJSON(env)
	}
	if err != nil {
		l.t.Error(err)
	}
}

func (l *link) read() (env proto.Envelope) {
	_ = l.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_ = l.conn.ReadJSON(&env)
	return env
}

func TestMachineRights(t *testing.T) {
	w := newWorld(t)
	if _, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(w.url, "http")+proto.MachinePath, nil); err == nil || res.StatusCode != 401 {
		t.Fatalf("no key: %v", err)
	}
	l := w.serve("write", "/work")
	_, token, _ := w.connect(controlplane.MCPAccess{Machines: map[string]string{l.id: "shell"}})
	if got := w.tools(token); slices.Contains(got, "list_sessions") || !slices.Contains(got, "run_command") {
		t.Fatalf("tools: %v", got)
	}
	if text, _ := w.tool(token, "list_machines", nil); !strings.Contains(text, `"level": "write"`) || !strings.Contains(text, l.id) {
		t.Fatal(text)
	}
	if text, failed := w.tool(token, "run_command", map[string]any{"command": "id"}); !failed || !strings.Contains(text, "without --allow-shell") {
		t.Fatalf("more than the machine offers: %v %s", failed, text)
	}
	// Answer one call, then vanish in the middle of the next.
	go func() {
		var c proto.MCPCallPayload
		_ = json.Unmarshal(l.read().Payload, &c)
		if c.Name != "Read" || c.From != "Helper" || strings.Contains(string(c.Arguments), "machine") {
			t.Errorf("call: %+v %s", c, c.Arguments)
		}
		l.send(proto.FrameMCPResult, proto.MCPResultPayload{CallID: c.CallID, Content: json.RawMessage(`[{"type":"text","text":"FILE"},{"type":"resource","uri":"file:///x"}]`)})
		l.read()
		l.conn.Close()
	}()
	if text, failed := w.tool(token, "read_file", map[string]any{"file_path": "a", "machine": l.id}); failed || text != "FILE" {
		t.Fatalf("read: %v %s", failed, text)
	}
	if text, failed := w.tool(token, "write_file", map[string]any{"file_path": "a", "content": "b"}); !failed || !strings.Contains(text, "may or may not have happened") {
		t.Fatalf("lost: %v %s", failed, text)
	}
	if text, failed := w.tool(token, "read_file", map[string]any{"file_path": "a"}); !failed || !strings.Contains(text, "offline") {
		t.Fatalf("offline: %v %s", failed, text)
	}

	// The same folder served again is the same machine; the older link ends.
	first := w.serve("shell", "/work")
	second := w.serve("shell", "/work")
	if first.id != l.id || second.id != l.id {
		t.Fatal("the id changed")
	}
	if env := first.read(); env.Type != proto.FrameError || !strings.Contains(string(env.Payload), "replaced") {
		t.Fatalf("the older link got %+v", env)
	}
	// Another folder is another machine, which this app may not use.
	if other := w.serve("shell", "/secret"); other.id == l.id {
		t.Fatal("two folders share an id")
	} else if text, failed := w.tool(token, "read_file", map[string]any{"file_path": "a", "machine": other.id}); !failed || !strings.Contains(text, "no such machine") {
		t.Fatalf("a machine not granted: %v %s", failed, text)
	}
}

func TestPublicURLMustBeSafe(t *testing.T) {
	for u, ok := range map[string]bool{"": false, "http://example.com": false, "https://example.com": true, "http://127.0.0.1:1": true, "ftp://x": false} {
		if _, err := New(Options{PublicURL: u}); (err == nil) != ok {
			t.Errorf("%q: %v", u, err)
		}
	}
}
