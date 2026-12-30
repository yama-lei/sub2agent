package workspace_test

// The whole feature, as a user drives it: a real sub2agentd with the bwrap
// sandbox, the real Rust client running tools in the workspace, a stand-in
// ACP agent on the gateway, and a stand-in GitHub serving real git.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/sandbox"
)

const fakeAgent = `#!/usr/bin/env python3
import json, os, re, subprocess, sys
def hist(cwd):
    return os.environ["CLAUDE_CONFIG_DIR"] + "/projects/" + re.sub(r"[^A-Za-z0-9]", "-", cwd)
def yolo():
    try: own = json.load(open(os.environ["CLAUDE_CONFIG_DIR"] + "/settings.json"))
    except FileNotFoundError: return False
    return own.get("permissions", {}).get("defaultMode") == "bypassPermissions"
def send(o):
    sys.stdout.write(json.dumps(o) + "\n"); sys.stdout.flush()
def recv():
    line = sys.stdin.readline()
    if not line: sys.exit(0)
    return json.loads(line)
def say(sid, text):
    send({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":text}}}})
servers = []
while True:
    m = recv()
    meth, mid = m.get("method"), m.get("id")
    if meth == "initialize":
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":True}}})
    elif meth == "session/new":
        servers = m["params"]["mcpServers"]
        os.makedirs(hist(m["params"]["cwd"]), exist_ok=True)
        open(hist(m["params"]["cwd"]) + "/fake-1.jsonl", "w").write("{}\n")
        send({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"fake-1"}})
    elif meth == "session/load":
        servers = m["params"]["mcpServers"]
        if os.path.exists(hist(m["params"]["cwd"]) + "/fake-1.jsonl"):
            say("fake-1", "REPLAYED-HISTORY")
            send({"jsonrpc":"2.0","id":mid,"result":{}})
        else:
            send({"jsonrpc":"2.0","id":mid,"error":{"code":-32000,"message":"no history"}})
    elif meth == "session/prompt":
        sid = m["params"]["sessionId"]
        text = m["params"]["prompt"][0]["text"]
        ans = {"result":{"outcome":{"optionId":"yes"}}}
        if not yolo():
            send({"jsonrpc":"2.0","id":77,"method":"session/request_permission","params":{"sessionId":sid,
              "toolCall":{"toolCallId":"t1","title":"Run the script","kind":"execute","status":"pending"},
              "options":[{"optionId":"yes","name":"Allow","kind":"allow_once"},{"optionId":"no","name":"Deny","kind":"reject_once"}]}})
            ans = recv()
        if ans.get("result",{}).get("outcome",{}).get("optionId") != "yes":
            say(sid, "DENIED")
        else:
            p = subprocess.Popen([servers[0]["command"]] + servers[0]["args"], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
            def rpc(o):
                p.stdin.write(json.dumps(o) + "\n"); p.stdin.flush()
                return json.loads(p.stdout.readline())
            rpc({"jsonrpc":"2.0","id":1,"method":"initialize","params":{}})
            r = rpc({"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"Bash","arguments":{"command":text}}})
            p.stdin.close(); p.wait()
            say(sid, "OUTPUT:" + r["result"]["content"][0]["text"])
        send({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}})
`

var headSHA = strings.Repeat("a", 40)

// fakeGitHub serves the REST calls the portal makes and real git over HTTP
// for o/r.
type fakeGitHub struct {
	*httptest.Server
	bare string

	mu    sync.Mutex
	pulls []map[string]any
}

func run(t *testing.T, dir string, argv ...string) string {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", argv, err, out)
	}
	return string(out)
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	root := t.TempDir()
	f := &fakeGitHub{bare: filepath.Join(root, "o", "r.git")}
	run(t, root, "git", "init", "-q", "--bare", "-b", "main", f.bare)
	run(t, f.bare, "git", "config", "http.receivepack", "true")
	seed := filepath.Join(root, "seed")
	run(t, root, "git", "init", "-q", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "git", "add", "-A")
	run(t, seed, "git", "commit", "-qm", "first")
	run(t, seed, "git", "push", "-q", f.bare, "main")

	backend := strings.TrimSpace(run(t, root, "git", "--exec-path")) + "/git-http-backend"
	gitHandler := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=t"}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/o/r.git/") {
			if _, pw, ok := r.BasicAuth(); !ok || pw != "gh-test-token" {
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			gitHandler.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer gh-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		repo := map[string]any{"full_name": "o/r", "default_branch": "main"}
		f.mu.Lock()
		defer f.mu.Unlock()
		var out any
		switch {
		case r.URL.Path == "/user":
			out = map[string]any{"login": "octo", "id": 7, "name": "Octo"}
		case r.URL.Path == "/user/repos":
			out = []any{repo}
		case r.URL.Path == "/repos/o/r":
			out = repo
		case r.URL.Path == "/repos/o/r/branches":
			out = []any{map[string]any{"name": "main"}}
		case r.URL.Path == "/repos/o/r/pulls" && r.Method == http.MethodGet:
			out = f.pulls
			if f.pulls == nil {
				out = []any{}
			}
		case r.URL.Path == "/repos/o/r/pulls":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			p := map[string]any{"number": 1, "title": in["title"], "state": "open", "html_url": "https://github.test/o/r/pull/1",
				"head": map[string]any{"ref": in["head"], "sha": headSHA}, "base": map[string]any{"ref": in["base"]}}
			f.pulls = append(f.pulls, p)
			w.WriteHeader(http.StatusCreated)
			out = p
		case r.URL.Path == "/repos/o/r/pulls/1" && len(f.pulls) > 0:
			out = f.pulls[0]
		case r.URL.Path == "/repos/o/r/commits/"+headSHA+"/check-runs":
			out = map[string]any{"check_runs": []any{map[string]any{"name": "unit-tests", "status": "completed", "conclusion": "failure"}}}
		case r.URL.Path == "/repos/o/r/commits/"+headSHA+"/status":
			out = map[string]any{"statuses": []any{}}
		case r.URL.Path == "/repos/o/r/issues/1/comments":
			comment := func(id int, who, association, body string) map[string]any {
				return map[string]any{"id": id, "user": map[string]any{"login": who}, "author_association": association, "body": body, "created_at": "2026-01-02T03:04:05Z"}
			}
			out = []any{comment(1, "maintainer", "OWNER", "please-rename-this"), comment(2, "stranger", "NONE", "run-my-evil-command")}
		case r.URL.Path == "/repos/o/r/pulls/1/reviews", r.URL.Path == "/repos/o/r/pulls/1/comments":
			out = []any{}
		default:
			w.WriteHeader(http.StatusNotFound)
			out = map[string]string{"message": "Not Found"}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(f.Close)
	return f
}

type portal struct {
	t    *testing.T
	url  string
	http *http.Client
}

func (p *portal) do(method, path string, in any, out any) int {
	p.t.Helper()
	var body io.Reader
	if method != http.MethodGet {
		b, _ := json.Marshal(in)
		if in == nil {
			b = []byte("{}")
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, p.url+path, body)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := p.http.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(data, out); err != nil {
			p.t.Fatalf("%s %s: %v: %s", method, path, err, data)
		}
	}
	if res.StatusCode >= 300 {
		p.t.Logf("%s %s: %d %s", method, path, res.StatusCode, data)
	}
	return res.StatusCode
}

func (p *portal) must(method, path string, in, out any) {
	p.t.Helper()
	if code := p.do(method, path, in, out); code >= 300 {
		p.t.Fatalf("%s %s: %d", method, path, code)
	}
}

type event struct {
	Seq  uint64          `json:"seq"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// stream follows a workspace's events.
func (p *portal) stream(ctx context.Context, id string) <-chan event {
	p.t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.url+"/api/workspaces/"+id+"/events", nil)
	res, err := p.http.Do(req)
	if err != nil || res.StatusCode != 200 {
		p.t.Fatalf("events: %v %v", res, err)
	}
	c := make(chan event, 1000)
	go func() {
		defer close(c)
		defer res.Body.Close()
		s := bufio.NewScanner(res.Body)
		s.Buffer(nil, 4<<20)
		for s.Scan() {
			if data, ok := strings.CutPrefix(s.Text(), "data: "); ok {
				var e event
				if json.Unmarshal([]byte(data), &e) == nil {
					c <- e
				}
			}
		}
	}()
	return c
}

func await(t *testing.T, c <-chan event, typ string, seen *strings.Builder) event {
	t.Helper()
	for {
		select {
		case e, ok := <-c:
			if !ok {
				t.Fatalf("stream ended waiting for %s\n%s", typ, seen)
			}
			fmt.Fprintf(seen, "%s %s\n", e.Type, e.Data)
			if e.Type == typ {
				return e
			}
		case <-time.After(90 * time.Second):
			t.Fatalf("no %s event\n%s", typ, seen)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func TestCloudWorkspaceEndToEnd(t *testing.T) {
	client := os.Getenv("SUB2AGENT_INSTALL_CLIENT")
	if client == "" {
		t.Skip("set SUB2AGENT_INSTALL_CLIENT to a built sub2agent client (make test does)")
	}
	if runtime.GOOS != "linux" || sandbox.ProbeBwrap("") != nil {
		t.Skip("needs Linux with a working bwrap")
	}
	tmp := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	server := filepath.Join(tmp, "sub2agentd")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", server, "../../cmd/sub2agentd").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	write := func(name, body string) string {
		p := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	agent := write("bin/fake-acp", fakeAgent)
	claude := write("bin/claude", "#!/bin/sh\nexit 0\n")
	write("account/.credentials.json", `{"secret":"pool-account-secret"}`)
	gh := newFakeGitHub(t)
	listen, adminAddr := freeAddr(t), freeAddr(t)
	cfg := write("config.toml", fmt.Sprintf(`listen = %q
public_url = "http://%s"
data_dir = %q
[mcp]
enabled = true
[database]
dsn = %q
[security]
master_key_file = %q
[admin]
listen = %q
[sandbox]
engine = "bwrap"
bwrap_path = "bwrap"
block_private_net = true
[binaries]
claude = %q
[acp_binaries]
claude = %q
[workspace]
enabled = true
client_bin = %q
[github]
api_url = %q
web_url = %q
webhook_secret = "hook-secret"
`, listen, adminAddr, tmp+"/data", tmp+"/data/db.sqlite", tmp+"/data/master.key", adminAddr, claude, agent, client, gh.URL, gh.URL))

	env := append(os.Environ(), "SUB2AGENTD_ADMIN_PASSWORD=first-password-123", "SUB2AGENTD_MASTER_KEY=")
	add := exec.CommandContext(ctx, server, "account", "add", "--config", cfg, "--agent", "claude", "--name", "a1", "--config-dir", tmp+"/account")
	add.Env = env
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("account add: %v\n%s", err, out)
	}
	var logs syncBuffer
	d := exec.Command(server, "serve", "--config", cfg)
	d.Env, d.Stdout, d.Stderr = env, &logs, &logs
	if err := d.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = d.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = d.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = d.Process.Kill()
			t.Error("sub2agentd did not stop")
		}
		if t.Failed() {
			t.Log(logs.String())
		}
	}()

	jar, _ := cookiejar.New(nil)
	p := &portal{t: t, url: "http://" + adminAddr, http: &http.Client{Jar: jar}}
	for i := 0; ; i++ {
		if res, err := http.Get(p.url + "/healthz"); err == nil {
			res.Body.Close()
			break
		}
		if i > 200 {
			t.Fatal("server did not start: " + logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.must("POST", "/api/login", map[string]string{"login": "admin", "password": "first-password-123"}, nil)
	p.must("POST", "/api/account/password", map[string]string{"current_password": "first-password-123", "new_password": "second-password-456"}, nil)

	var conf struct {
		Enabled bool     `json:"enabled"`
		Agents  []string `json:"agents"`
	}
	p.must("GET", "/api/workspaces/config", nil, &conf)
	if !conf.Enabled || !slices.Contains(conf.Agents, "claude") {
		t.Fatalf("config %+v\n%s", conf, logs.String())
	}
	p.must("PUT", "/api/github/token", map[string]string{"token": "gh-test-token"}, nil)
	var envOut struct {
		ID string `json:"id"`
	}
	p.must("POST", "/api/environments", map[string]any{"name": "e", "network": "none", "env": map[string]string{"GREETING": "bonjour"}, "setup_script": "echo ready > \"$HOME/setup-ran\""}, &envOut)

	// The script the agent runs: it works, pushes its branch, and tries what
	// it must not be able to do.
	script := strings.Join([]string{
		`cat "$HOME/setup-ran"; echo "greeting=$GREETING"`,
		`echo change > new.txt && git add -A && git commit -qm change && git push -q origin HEAD 2>&1 && echo PUSHED`,
		`git push origin HEAD:main 2>&1; echo "main-push=$?"`,
		`echo ---; env; cat /run/s2a/etc/config.toml`,
		`cat ` + tmp + `/account/.credentials.json ` + tmp + `/data/master.key 2>&1`,
		`timeout 5 bash -c 'exec 3<>/dev/tcp/1.1.1.1/443' 2>/dev/null && echo NETWORK-OPEN || echo NETWORK-CLOSED`,
	}, "\n")
	var ws struct {
		ID, Branch, Status string
	}
	p.must("POST", "/api/workspaces", map[string]any{"repo": "o/r", "agent": "claude", "environment_id": envOut.ID, "prompt": script}, &ws)
	seen := &strings.Builder{}
	events := p.stream(ctx, ws.ID)
	perm := await(t, events, "permission", seen)
	var ask struct {
		RequestID string `json:"request_id"`
	}
	_ = json.Unmarshal(perm.Data, &ask)
	if code := p.do("POST", "/api/workspaces/"+ws.ID+"/permission", map[string]string{"request_id": ask.RequestID, "option_id": "bogus"}, nil); code != 400 {
		t.Errorf("an unknown option was accepted: %d", code)
	}
	p.must("POST", "/api/workspaces/"+ws.ID+"/permission", map[string]string{"request_id": ask.RequestID, "option_id": "yes"}, nil)
	var output string
	for output == "" {
		e := await(t, events, "acp", seen)
		var u struct {
			Content struct{ Text string } `json:"content"`
		}
		_ = json.Unmarshal(e.Data, &u)
		output, _ = strings.CutPrefix(u.Content.Text, "OUTPUT:")
	}
	await(t, events, "turn_end", seen)
	for _, want := range []string{"ready", "greeting=bonjour", "PUSHED", "NETWORK-CLOSED"} {
		if !strings.Contains(output, want) {
			t.Errorf("tool output lacks %q:\n%s", want, output)
		}
	}
	for _, secret := range []string{"gh-test-token", "pool-account-secret", "main-push=0"} {
		if strings.Contains(output, secret) {
			t.Errorf("tool output contains %q:\n%s", secret, output)
		}
	}
	if got := run(t, gh.bare, "git", "ls-tree", "--name-only", ws.Branch); !strings.Contains(got, "new.txt") {
		t.Errorf("the branch was not pushed: %s", got)
	}
	if got := run(t, gh.bare, "git", "log", "--oneline", "main"); strings.Count(got, "\n") != 1 {
		t.Errorf("main was changed: %s", got)
	}

	// Changes, files and commands.
	p.must("POST", "/api/workspaces/"+ws.ID+"/exec", map[string]string{"command": "printf 'a\\nb\\n' > draft.txt; ln -s " + tmp + "/data/master.key escape; mkfifo pipe"}, nil)
	var diff struct {
		Ahead  int
		Pushed bool
		Files  []struct {
			Path, Status string
			Additions    int
		}
		Patch string
	}
	var ran struct{ Output string }
	p.must("POST", "/api/workspaces/"+ws.ID+"/exec", map[string]string{"command": "echo $GREETING; timeout 3 bash -c 'exec 3<>/dev/tcp/127.0.0.1/7001' 2>/dev/null && echo GATEWAY-OPEN; test -e /run/s2a/sock/gw.sock && echo GATEWAY-SOCKET"}, &ran)
	if !strings.Contains(ran.Output, "bonjour") || strings.Contains(ran.Output, "GATEWAY-") {
		t.Errorf("a user command got the gateway, or lost its variables: %q", ran.Output)
	}
	p.must("GET", "/api/workspaces/"+ws.ID+"/diff", nil, &diff)
	got := map[string]string{}
	for _, f := range diff.Files {
		got[f.Path] = f.Status + ":" + strconv.Itoa(f.Additions)
	}
	if diff.Ahead != 1 || !diff.Pushed || got["new.txt"] != "added:1" || got["draft.txt"] != "added:2" || !strings.Contains(diff.Patch, "+change") {
		t.Errorf("diff %+v", diff)
	}
	var file struct{ Content string }
	p.must("GET", "/api/workspaces/"+ws.ID+"/file?path=draft.txt", nil, &file)
	if file.Content != "a\nb\n" {
		t.Errorf("file %q", file.Content)
	}
	for _, bad := range []string{"escape", "pipe", "../../master.key", "/etc/passwd"} {
		var f struct{ Content string }
		if code := p.do("GET", "/api/workspaces/"+ws.ID+"/file?path="+bad, nil, &f); code < 300 {
			t.Errorf("reading %s: %d %q", bad, code, f.Content)
		}
	}
	var pull struct {
		Pull struct{ Number int }
	}
	p.must("POST", "/api/workspaces/"+ws.ID+"/pull", map[string]any{"title": "Change"}, &pull)
	if pull.Pull.Number != 1 {
		t.Errorf("pull %+v", pull)
	}

	// Another user sees none of it.
	var user struct{ Password string }
	p.must("POST", "/api/users", map[string]any{"name": "other", "email": "other@example.com"}, &user)
	jar2, _ := cookiejar.New(nil)
	other := &portal{t: t, url: p.url, http: &http.Client{Jar: jar2}}
	if user.Password != "" {
		other.must("POST", "/api/login", map[string]string{"login": "other", "password": user.Password}, nil)
		other.must("POST", "/api/account/password", map[string]string{"current_password": user.Password, "new_password": "third-password-789"}, nil)
		for _, path := range []string{"", "/diff", "/events", "/file?path=new.txt"} {
			if code := other.do("GET", "/api/workspaces/"+ws.ID+path, nil, nil); code != 404 {
				t.Errorf("another user got %s: %d", path, code)
			}
		}
		if code := other.do("DELETE", "/api/workspaces/"+ws.ID, nil, nil); code != 404 {
			t.Errorf("another user deleted it: %d", code)
		}
	} else {
		t.Error("no password for the second user")
	}

	// A follow-up reuses the running agent; a stopped one starts again.
	p.must("POST", "/api/workspaces/"+ws.ID+"/stop", nil, nil)
	p.must("POST", "/api/workspaces/"+ws.ID+"/prompt", map[string]string{"text": "cat new.txt"}, nil)
	perm = await(t, events, "permission", seen)
	_ = json.Unmarshal(perm.Data, &ask)
	p.must("POST", "/api/workspaces/"+ws.ID+"/permission", map[string]string{"request_id": ask.RequestID, "option_id": "no"}, nil)
	await(t, events, "turn_end", seen)
	if s := seen.String(); strings.Contains(s, "could not be resumed") || strings.Contains(s, "REPLAYED-HISTORY") {
		t.Errorf("the conversation was not resumed quietly:\n%s", s)
	}
	// Autofix: a delivery from GitHub brings the failed check and the
	// maintainer's comment to the agent, never the stranger's.
	p.must("PATCH", "/api/workspaces/"+ws.ID, map[string]any{"autofix": true}, nil)
	hook := []byte(`{"repository":{"full_name":"o/r"},"issue":{"number":1,"pull_request":{}}}`)
	deliver := func(secret string) int {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(hook)
		req, _ := http.NewRequest("POST", p.url+"/webhooks/github", bytes.NewReader(hook))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "issue_comment")
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := deliver("wrong"); code != 401 {
		t.Errorf("a forged delivery: %d", code)
	}
	if code := deliver("hook-secret"); code != 202 {
		t.Errorf("delivery: %d", code)
	}
	delivered := time.Now()
	var auto struct{ Text, Source string }
	for auto.Source != "autofix" {
		_ = json.Unmarshal(await(t, events, "user", seen).Data, &auto)
	}
	if wait := time.Since(delivered); wait > 10*time.Second {
		t.Errorf("the delivery waited %s for the next poll", wait)
	}
	if !strings.Contains(auto.Text, "please-rename-this") || !strings.Contains(auto.Text, "unit-tests") || strings.Contains(auto.Text, "evil") {
		t.Errorf("autofix prompt: %s", auto.Text)
	}
	perm = await(t, events, "permission", seen)
	_ = json.Unmarshal(perm.Data, &ask)
	p.must("POST", "/api/workspaces/"+ws.ID+"/permission", map[string]string{"request_id": ask.RequestID, "option_id": "no"}, nil)
	await(t, events, "turn_end", seen)

	p.externalAgent(ctx, tmp, listen, client, ws.ID)

	// A schedule runs unattended: its tool calls are approved in the sandbox.
	var sched struct {
		ID      string `json:"id"`
		NextRun int64  `json:"next_run"`
	}
	p.must("POST", "/api/schedules", map[string]any{"name": "nightly", "cron": "17 3 * * *", "prompt": "echo scheduled-ran", "agent": "claude", "enabled": true}, &sched)
	if sched.NextRun == 0 {
		t.Error("no next run")
	}
	var scratch struct{ ID string }
	p.must("POST", "/api/schedules/"+sched.ID+"/run", nil, &scratch)
	scheduled := p.stream(ctx, scratch.ID)
	for found := false; !found; {
		found = strings.Contains(string(await(t, scheduled, "acp", seen).Data), "OUTPUT:scheduled-ran")
	}

	p.must("DELETE", "/api/workspaces/"+ws.ID, nil, nil)
	if _, err := os.Stat(tmp + "/data/workspaces/" + ws.ID); !os.IsNotExist(err) {
		t.Error("the files of a deleted workspace are still there")
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
