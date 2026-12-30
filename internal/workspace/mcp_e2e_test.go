package workspace_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// externalAgent signs an MCP client in to the running server, as the user
// allows it, and has it work with a session and with a machine that the
// real client serves.
func (p *portal) externalAgent(ctx context.Context, tmp, listen, client, wsID string) {
	t := p.t
	t.Helper()
	const verifier, callback = "0123456789-0123456789-0123456789-0123456789", "http://127.0.0.1:9/cb"
	var reg struct {
		ID string `json:"client_id"`
	}
	p.must("POST", "/oauth/register", map[string]any{"client_name": "Outside", "redirect_uris": []string{callback}}, &reg)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {reg.ID}, "redirect_uri": {callback}, "response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}

	// The machine must be known before the user can allow it.
	var key struct {
		APIKey string `json:"api_key"`
	}
	p.must("POST", "/api/keys", map[string]string{"name": "laptop"}, &key)
	proj := filepath.Join(tmp, "served")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(tmp, "client", "config.toml")
	_ = os.MkdirAll(filepath.Dir(cfg), 0o700)
	if err := os.WriteFile(cfg, []byte("server = \"ws://"+listen+"\"\ntoken = \""+key.APIKey+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(proj, "a.txt"), []byte("ON-THE-MACHINE\n"), 0o644)
	var out syncBuffer
	serve := exec.CommandContext(ctx, client, "mcp", "serve", "--config", cfg, "--cwd", proj, "--name", "box")
	serve.Env = append(os.Environ(), "HOME="+tmp)
	serve.Stdout, serve.Stderr = &out, &out
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = serve.Process.Kill(); _ = serve.Wait() }()
	for i := 0; !strings.Contains(out.String(), "Serving "); i++ {
		if i > 300 {
			t.Fatalf("not online: %s", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	var asked struct {
		Machines []struct{ ID, Name string } `json:"machines"`
	}
	p.must("GET", "/api/mcp/authorize?"+q.Encode(), nil, &asked)
	if len(asked.Machines) != 1 || asked.Machines[0].Name != "box" {
		t.Fatalf("machines on the consent page: %+v", asked)
	}
	var answer struct{ Redirect string }
	p.must("POST", "/api/mcp/authorize", map[string]any{"query": "?" + q.Encode(), "allow": true,
		"access": map[string]any{"agents": "approve", "machines": map[string]string{asked.Machines[0].ID: "read"}}}, &answer)
	back, err := url.Parse(answer.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.PostForm(p.url+"/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")},
		"client_id": {reg.ID}, "redirect_uri": {callback}, "code_verifier": {verifier}})
	if err != nil {
		t.Fatal(err)
	}
	var token struct {
		Access string `json:"access_token"`
	}
	_ = json.NewDecoder(res.Body).Decode(&token)
	res.Body.Close()
	if token.Access == "" {
		t.Fatalf("no token: %d", res.StatusCode)
	}

	call := func(name string, args map[string]any, into any) string {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		req, _ := http.NewRequestWithContext(ctx, "POST", p.url+"/mcp", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token.Access)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body bytes.Buffer
		_, _ = body.ReadFrom(res.Body)
		raw := body.Bytes()
		// A slow answer comes as an event stream.
		if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
			for _, line := range strings.Split(body.String(), "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					raw = []byte(data)
				}
			}
		}
		var r struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		if json.Unmarshal(raw, &r) != nil || len(r.Result.Content) == 0 || r.Result.IsError {
			t.Fatalf("%s: %d %s", name, res.StatusCode, body.String())
		}
		if into != nil {
			if err := json.Unmarshal([]byte(r.Result.Content[0].Text), into); err != nil {
				t.Fatalf("%s: %v %s", name, err, r.Result.Content[0].Text)
			}
		}
		return r.Result.Content[0].Text
	}

	if got := call("read_file", map[string]any{"file_path": "a.txt"}, nil); !strings.Contains(got, "ON-THE-MACHINE") {
		t.Errorf("read_file: %s", got)
	}
	if got := call("list_sessions", nil, nil); !strings.Contains(got, wsID) {
		t.Errorf("list_sessions: %s", got)
	}
	if got := call("session_diff", map[string]any{"session_id": wsID}, nil); !strings.Contains(got, "+change") {
		t.Errorf("session_diff: %s", got)
	}

	type reading struct {
		Session   struct{ ID, Status string }
		Messages  []struct{ Role, Text, Source string }
		Next      uint64
		Questions []struct {
			ID      string
			Options []struct{ ID, Kind string }
		}
	}
	// follow reads on until the agent asks or a turn is over.
	follow := func(id string, after uint64) (r reading) {
		t.Helper()
		var all reading
		for i := 0; i < 20; i++ {
			r = reading{}
			call("read_session", map[string]any{"session_id": id, "after": after, "wait_seconds": 30}, &r)
			after = r.Next
			all.Messages = append(all.Messages, r.Messages...)
			all.Next, all.Session, all.Questions = r.Next, r.Session, r.Questions
			ended := len(r.Messages) > 0 && strings.HasPrefix(r.Messages[len(r.Messages)-1].Text, "turn ended")
			if len(r.Questions) > 0 || ended {
				return all
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("nothing happened: %+v", all)
		return
	}
	var now reading
	call("read_session", map[string]any{"session_id": wsID}, &now)
	call("send_message", map[string]any{"session_id": wsID, "text": "echo from-outside"}, nil)
	r := follow(wsID, now.Next)
	if len(r.Messages) == 0 || r.Messages[0].Source != "via Outside" || len(r.Questions) != 1 {
		t.Fatalf("after a message: %+v", r)
	}
	call("answer_question", map[string]any{"session_id": wsID, "question_id": r.Questions[0].ID, "option_id": "yes"}, nil)
	if r = follow(wsID, r.Next); !strings.Contains(r.Messages[0].Text, "OUTPUT:from-outside") {
		t.Errorf("after the answer: %+v", r)
	}

	// A session of its own asks first, whatever the user's default is.
	var made struct{ ID string }
	call("start_session", map[string]any{"agent": "claude", "prompt": "echo hi"}, &made)
	if r = follow(made.ID, 0); len(r.Questions) != 1 {
		t.Errorf("the new session did not ask: %+v", r)
	}
	call("stop_turn", map[string]any{"session_id": made.ID}, nil)
	p.must("DELETE", "/api/workspaces/"+made.ID, nil, nil)

	// The user's YOLO setting is for the user's own sessions. The consent page
	// says that one an external agent starts always asks.
	p.must("PUT", "/api/home/file", map[string]string{"path": ".claude/settings.json",
		"content": `{"permissions": {"defaultMode": "bypassPermissions"}}`}, nil)
	p.must("POST", "/api/workspaces", map[string]any{"agent": "claude", "prompt": "echo own"}, &made)
	if r = follow(made.ID, 0); len(r.Questions) != 0 {
		t.Errorf("the user's own session asked in YOLO: %+v", r)
	}
	p.must("DELETE", "/api/workspaces/"+made.ID, nil, nil)
	call("start_session", map[string]any{"agent": "claude", "prompt": "echo hi"}, &made)
	if r = follow(made.ID, 0); len(r.Questions) != 1 {
		t.Errorf("an external agent's session did not ask because of the user's YOLO: %+v", r)
	}
	call("stop_turn", map[string]any{"session_id": made.ID}, nil)
	p.must("DELETE", "/api/workspaces/"+made.ID, nil, nil)
	p.must("DELETE", "/api/home/file?path=.claude/settings.json", nil, nil)
}
