package acp

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

type codexRig struct {
	mu       sync.Mutex
	toAgent  []*Msg
	toClient []*Msg
	b        *CodexBridge
}

func newCodexRig() *codexRig {
	r := &codexRig{}
	r.b = &CodexBridge{ShadowDir: "/shadow", Model: "gpt-x", Version: "1",
		ToAgent:  func(raw []byte) { m, _ := Parse(raw); r.mu.Lock(); r.toAgent = append(r.toAgent, m); r.mu.Unlock() },
		ToClient: func(raw []byte) { m, _ := Parse(raw); r.mu.Lock(); r.toClient = append(r.toClient, m); r.mu.Unlock() },
	}
	return r
}

func (r *codexRig) lastAgent(t *testing.T) *Msg {
	t.Helper()
	if len(r.toAgent) == 0 {
		t.Fatal("nothing sent to app-server")
	}
	return r.toAgent[len(r.toAgent)-1]
}

func (r *codexRig) lastClient(t *testing.T) *Msg {
	t.Helper()
	if len(r.toClient) == 0 {
		t.Fatal("nothing sent to the editor")
	}
	return r.toClient[len(r.toClient)-1]
}

func (r *codexRig) answer(req *Msg, result string) {
	r.b.FromAgent([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":` + result + `}`))
}

func TestCodexBridgePromptRoundTrip(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1}}`))
	r.answer(r.lastAgent(t), `{"userAgent":"codex"}`)
	if r.lastAgent(t).Method != "initialized" || r.lastClient(t).Result == nil {
		t.Fatal("initialize not completed")
	}

	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/shadow","mcpServers":[]}}`))
	start := r.lastAgent(t)
	var sp map[string]any
	_ = json.Unmarshal(start.Params, &sp)
	if start.Method != "thread/start" || sp["cwd"] != "/shadow" || sp["sandbox"] != "read-only" || sp["approvalPolicy"] != nil || sp["model"] != "gpt-x" {
		t.Fatalf("thread/start = %s", start.Params)
	}
	r.answer(start, `{"thread":{"id":"th1"}}`)
	if !strings.Contains(string(r.lastClient(t).Result), `"th1"`) {
		t.Fatalf("session/new result %s", r.lastClient(t).Result)
	}

	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"hi"}]}}`))
	turn := r.lastAgent(t)
	if turn.Method != "turn/start" || !strings.Contains(string(turn.Params), `"hi"`) {
		t.Fatalf("turn/start = %s", turn.Params)
	}
	// A second prompt while one runs is refused.
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"again"}]}}`))
	if m := r.lastClient(t); m.Error == nil || string(m.ID) != "3" {
		t.Fatal("concurrent prompt accepted")
	}
	r.answer(turn, `{"turn":{"id":"tu1"}}`)
	r.b.FromAgent([]byte(`{"jsonrpc":"2.0","method":"item/agentMessage/delta","params":{"threadId":"th1","turnId":"tu1","itemId":"i","delta":"PONG"}}`))
	if m := r.lastClient(t); m.Method != "session/update" || !strings.Contains(string(m.Params), "agent_message_chunk") || !strings.Contains(string(m.Params), "PONG") {
		t.Fatalf("delta = %s", m.Params)
	}
	r.b.FromAgent([]byte(`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"th1","turn":{"id":"tu1","status":"completed"}}}`))
	if m := r.lastClient(t); string(m.ID) != "2" || !strings.Contains(string(m.Result), "end_turn") {
		t.Fatalf("prompt result %s", m.Result)
	}
}

func TestCodexBridgeCancelBeforeTurnIDIsKnown(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"hi"}]}}`))
	turn := r.lastAgent(t)
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"th1"}}`))
	if r.lastAgent(t) != turn {
		t.Fatal("interrupt sent before the turn id was known")
	}
	r.answer(turn, `{"turn":{"id":"tu9"}}`)
	if m := r.lastAgent(t); m.Method != "turn/interrupt" || !strings.Contains(string(m.Params), "tu9") {
		t.Fatalf("no deferred interrupt: %v", m)
	}
	r.b.FromAgent([]byte(`{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"th1","turn":{"id":"tu9","status":"interrupted"}}}`))
	if m := r.lastClient(t); !strings.Contains(string(m.Result), "cancelled") {
		t.Fatalf("prompt result %s", m.Result)
	}
}

func TestCodexAppServerRequestsAreDeclined(t *testing.T) {
	r := newCodexRig()
	cases := map[string]string{
		"item/commandExecution/requestApproval": `"decline"`,
		"item/fileChange/requestApproval":       `"decline"`,
		"execCommandApproval":                   `"denied"`,
		"mcpServer/elicitation/request":         `"decline"`,
		"account/chatgptAuthTokens/refresh":     "",
	}
	for method, want := range cases {
		r.b.FromAgent([]byte(`{"jsonrpc":"2.0","id":50,"method":"` + method + `","params":{}}`))
		m := r.lastAgent(t)
		if want == "" {
			if m.Error == nil {
				t.Errorf("%s answered %s", method, m.Result)
			}
		} else if !strings.Contains(string(m.Result), want) {
			t.Errorf("%s: %s", method, m.Result)
		}
	}
	if len(r.toClient) != 0 {
		t.Fatal("app-server requests reached the editor")
	}
}

// codex app-server speaks JSON-RPC without the "jsonrpc" member; found live
// against codex-cli 0.174.0, where initialize was never answered.
func TestCodexAppServerRepliesWithoutJSONRPCField(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1}}`))
	req := r.lastAgent(t)
	r.b.FromAgent([]byte(`{"id":` + string(req.ID) + `,"result":{"userAgent":"codex"}}`))
	if len(r.toClient) != 1 || r.lastClient(t).Result == nil {
		t.Fatal("initialize not answered")
	}
	r.b.FromAgent([]byte(`{"id":51,"method":"item/fileChange/requestApproval","params":{}}`))
	if m := r.lastAgent(t); !strings.Contains(string(m.Result), "decline") {
		t.Fatalf("approval request not declined: %v", m)
	}
}

func remoteApproval(id, thread, tool string) []byte {
	return []byte(`{"id":` + id + `,"method":"mcpServer/elicitation/request","params":{"threadId":"` + thread + `","turnId":"u1","serverName":"remote","mode":"form",` +
		`"_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"` + tool + `","tool_params":{"cmd":"echo hi"}},` +
		`"message":"Allow the remote MCP server to run tool \"` + tool + `\"?","requestedSchema":{"type":"object","properties":{}}}}`)
}

// The client no longer asks before a remote tool runs (dev-docs/spec.md
// §8.1): codex's own approval for it must reach the editor as a permission
// prompt, and the editor's answer must decide the call.
func TestCodexRemoteToolApprovalAsksTheEditor(t *testing.T) {
	for option, want := range map[string]string{"allow_once": "accept", "reject": "decline"} {
		r := newCodexRig()
		r.b.FromAgent(remoteApproval("50", "th1", "exec_command"))
		ask := r.lastClient(t)
		if ask.Method != "session/request_permission" {
			t.Fatalf("editor got %s %s", ask.Method, ask.Params)
		}
		var p struct {
			SessionID string `json:"sessionId"`
			ToolCall  struct {
				Title    string         `json:"title"`
				Kind     string         `json:"kind"`
				RawInput map[string]any `json:"rawInput"`
			} `json:"toolCall"`
			Options []struct {
				OptionID string `json:"optionId"`
			} `json:"options"`
		}
		_ = json.Unmarshal(ask.Params, &p)
		if p.SessionID != "th1" || !strings.Contains(p.ToolCall.Title, "exec_command") || p.ToolCall.Kind != "execute" || p.ToolCall.RawInput["cmd"] != "echo hi" || len(p.Options) != 3 {
			t.Fatalf("permission request %s", ask.Params)
		}
		if len(r.toAgent) != 0 {
			t.Fatal("answered app-server before the editor did")
		}
		r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"outcome":{"outcome":"selected","optionId":"` + option + `"}}}`))
		ans := r.lastAgent(t)
		if string(ans.ID) != "50" || !strings.Contains(string(ans.Result), `"`+want+`"`) {
			t.Fatalf("%s: app-server got %s %s", option, ans.ID, ans.Result)
		}
	}
}

func TestCodexRemoteToolAllowAlwaysIsPerThreadAndTool(t *testing.T) {
	r := newCodexRig()
	r.b.FromAgent(remoteApproval("50", "th1", "exec_command"))
	ask := r.lastClient(t)
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"outcome":{"outcome":"selected","optionId":"allow_always"}}}`))
	asked := len(r.toClient)

	r.b.FromAgent(remoteApproval("51", "th1", "exec_command"))
	if len(r.toClient) != asked || !strings.Contains(string(r.lastAgent(t).Result), `"accept"`) {
		t.Fatal("an always-allowed tool was asked for again")
	}
	r.b.FromAgent(remoteApproval("52", "th1", "apply_patch"))
	r.b.FromAgent(remoteApproval("53", "th2", "exec_command"))
	if len(r.toClient) != asked+2 {
		t.Fatalf("another tool or thread was not asked for: %d requests", len(r.toClient)-asked)
	}
}

// A cancelled or unparsable editor answer, and an elicitation that is not a
// remote tool approval, are declined.
func TestCodexOtherElicitationsAreDeclined(t *testing.T) {
	r := newCodexRig()
	r.b.FromAgent(remoteApproval("50", "th1", "exec_command"))
	ask := r.lastClient(t)
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"outcome":{"outcome":"cancelled"}}}`))
	if !strings.Contains(string(r.lastAgent(t).Result), `"decline"`) {
		t.Fatalf("cancelled: %s", r.lastAgent(t).Result)
	}
	for _, raw := range []string{
		`{"id":60,"method":"mcpServer/elicitation/request","params":{"threadId":"th1","serverName":"other","_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"x"}}}`,
		`{"id":61,"method":"mcpServer/elicitation/request","params":{"threadId":"th1","serverName":"remote","message":"your password?"}}`,
	} {
		n := len(r.toClient)
		r.b.FromAgent([]byte(raw))
		if len(r.toClient) != n || !strings.Contains(string(r.lastAgent(t).Result), `"decline"`) {
			t.Errorf("%s: not declined", raw)
		}
	}
}

func newLocalCodexRig() *codexRig {
	r := newCodexRig()
	r.b.ShadowDir, r.b.Local = "", true
	return r
}

// The user's own codex places threads in the session's cwd and keeps their
// sandbox settings; the server's shadow dir and read-only pin do not apply.
func TestLocalCodexThreadUsesSessionCwd(t *testing.T) {
	r := newLocalCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/home/u/proj","mcpServers":[]}}`))
	start := r.lastAgent(t)
	var sp map[string]any
	_ = json.Unmarshal(start.Params, &sp)
	if start.Method != "thread/start" || sp["cwd"] != "/home/u/proj" || sp["sandbox"] != nil {
		t.Fatalf("thread/start = %s", start.Params)
	}
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/load","params":{"sessionId":"th1","cwd":"/home/u/proj","mcpServers":[]}}`))
	resume := r.lastAgent(t)
	_ = json.Unmarshal(resume.Params, &sp)
	if resume.Method != "thread/resume" || sp["threadId"] != "th1" || sp["cwd"] != "/home/u/proj" || sp["sandbox"] != nil {
		t.Fatalf("thread/resume = %s", resume.Params)
	}
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"rel","mcpServers":[]}}`))
	if m := r.lastClient(t); m.Error == nil || m.Error.Code != CodeInvalidParams {
		t.Fatalf("relative cwd accepted: %+v", m)
	}
}

// Server sessions never take the editor's cwd.
func TestServerCodexThreadIgnoresEditorCwd(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/etc","mcpServers":[]}}`))
	var sp map[string]any
	_ = json.Unmarshal(r.lastAgent(t).Params, &sp)
	if sp["cwd"] != "/shadow" || sp["sandbox"] != "read-only" {
		t.Fatalf("thread/start = %v", sp)
	}
}

// Locally, codex's own command and file approvals reach the editor and its
// choice goes back as codex's decision.
func TestLocalCodexHarnessApprovalAsksTheEditor(t *testing.T) {
	cases := []struct{ method, option, want string }{
		{"item/commandExecution/requestApproval", "allow_once", "accept"},
		{"item/commandExecution/requestApproval", "allow_always", "acceptForSession"},
		{"item/fileChange/requestApproval", "reject", "decline"},
	}
	for _, c := range cases {
		r := newLocalCodexRig()
		r.b.FromAgent([]byte(`{"jsonrpc":"2.0","id":60,"method":"` + c.method + `","params":{"threadId":"th1","turnId":"tu1","itemId":"it9","startedAtMs":1,"command":"make test","cwd":"/p"}}`))
		ask := r.lastClient(t)
		if ask.Method != "session/request_permission" || !strings.Contains(string(ask.Params), `"toolCallId":"it9"`) || !strings.Contains(string(ask.Params), `"sessionId":"th1"`) {
			t.Fatalf("editor got %s %s", ask.Method, ask.Params)
		}
		if len(r.toAgent) != 0 {
			t.Fatal("answered codex before the editor did")
		}
		r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"outcome":{"outcome":"selected","optionId":"` + c.option + `"}}}`))
		if ans := r.lastAgent(t); string(ans.ID) != "60" || !strings.Contains(string(ans.Result), `"`+c.want+`"`) {
			t.Fatalf("%s %s: codex got %s", c.method, c.option, ans.Result)
		}
	}
	// A cancelled prompt declines.
	r := newLocalCodexRig()
	r.b.FromAgent([]byte(`{"jsonrpc":"2.0","id":61,"method":"item/fileChange/requestApproval","params":{"threadId":"th1","turnId":"tu1","itemId":"it1","startedAtMs":1}}`))
	ask := r.lastClient(t)
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"outcome":{"outcome":"cancelled"}}}`))
	if ans := r.lastAgent(t); !strings.Contains(string(ans.Result), `"decline"`) {
		t.Fatalf("cancelled: codex got %s", ans.Result)
	}
}

// Codex can deliver a complete answer as item/completed without a single
// delta. The Rust client then printed an empty answer with a success status.
func TestCodexFinalMessageWithoutDeltasIsEmittedOnce(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"hi"}]}}`))
	r.answer(r.lastAgent(t), `{"turn":{"id":"t1"}}`)
	for _, line := range []string{
		`{"method":"item/agentMessage/delta","params":{"threadId":"th1","turnId":"t1","itemId":"a","delta":"你"}}`,
		`{"method":"item/completed","params":{"threadId":"th1","turnId":"old","item":{"type":"agentMessage","id":"b","text":"stale"}}}`,
		`{"method":"item/started","params":{"threadId":"th1","turnId":"t1","item":{"type":"agentMessage","id":"b","text":"done"}}}`,
		`{"method":"item/completed","params":{"threadId":"th1","turnId":"t1","item":{"type":"agentMessage","id":"a","text":"你好"}}}`,
		`{"method":"item/completed","params":{"threadId":"th1","turnId":"t1","item":{"type":"agentMessage","id":"b","text":"done"}}}`,
		`{"method":"item/completed","params":{"threadId":"th1","turnId":"t1","item":{"type":"agentMessage","id":"b","text":"done"}}}`,
		`{"method":"item/agentMessage/delta","params":{"threadId":"th1","turnId":"t1","itemId":"b","delta":"late"}}`,
		`{"method":"item/agentMessage/delta","params":{"threadId":"th1","turnId":"t1","itemId":"c","delta":"!"}}`,
		`{"method":"item/completed","params":{"threadId":"th1","turnId":"t1","item":{"type":"agentMessage","id":"c","text":"!"}}}`,
		`{"method":"item/agentMessage/delta","params":{"threadId":"th1","turnId":"t1","itemId":"d","delta":"x"}}`,
		`{"method":"item/completed","params":{"threadId":"th1","turnId":"t1","item":{"type":"agentMessage","id":"d","text":"different"}}}`,
	} {
		r.b.FromAgent([]byte(line))
	}
	var got []string
	for _, msg := range r.toClient {
		var p struct {
			Update struct{ Content struct{ Text string } }
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p.Update.Content.Text)
	}
	if !slices.Equal(got, []string{"你", "好", "done", "!", "x"}) {
		t.Fatalf("chunks %q", got)
	}
}

// Like the Rust translation, ignore a delayed turn/start response after a
// terminal notification. The ACP prompt must have exactly one answer.
func TestCodexLateTurnStartDoesNotAnswerAnEndedPrompt(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"hi"}]}}`))
	turn := r.lastAgent(t)
	r.b.FromAgent([]byte(`{"method":"turn/completed","params":{"threadId":"th1","turn":{"id":"t1","status":"failed","error":{"message":"boom"}}}}`))
	r.b.FromAgent([]byte(`{"id":` + string(turn.ID) + `,"error":{"code":-1,"message":"late"}}`))
	if len(r.toClient) != 1 || r.toClient[0].Error == nil || r.toClient[0].Error.Message != "boom" {
		t.Fatalf("expected one terminal answer, got %+v", r.toClient)
	}
}

func TestCompactIsNotSentAsModelPrompt(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"/compact"}]}}`))
	if got := r.lastAgent(t).Method; got != "thread/compact/start" {
		t.Fatal(got)
	}
}

func TestCodexModelSelectionAndPlanReachTurn(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/shadow"}}`))
	r.answer(r.lastAgent(t), `{"thread":{"id":"th1"},"model":"one"}`)
	if r.lastAgent(t).Method != "model/list" || r.toClient[0].Result == nil {
		t.Fatal("missing models or commands before session id")
	}
	r.answer(r.lastAgent(t), `{"data":[{"model":"one","displayName":"One"},{"model":"two","displayName":"Two"}]}`)
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/set_config_option","params":{"sessionId":"th1","configId":"model","value":"two"}}`))
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"/plan inspect"}]}}`))
	turn := string(r.lastAgent(t).Params)
	if !strings.Contains(turn, `"model":"two"`) || !strings.Contains(turn, `"mode":"plan"`) || strings.Contains(turn, "/plan") {
		t.Fatal(turn)
	}
	r.b.FromAgent([]byte(`{"id":22,"method":"item/tool/requestUserInput","params":{"threadId":"th1","questions":[{"id":"q","question":"choose"}]}}`))
	ask := r.lastClient(t)
	if ask.Method != "elicitation/create" {
		t.Fatal(ask)
	}
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"action":"accept","content":{"question_0":"yes"}}}`))
	if !strings.Contains(string(r.lastAgent(t).Result), `"answers":["yes"]`) {
		t.Fatal("answer lost")
	}
}

// The Rust bridge plays the same file in client/crates/host/src/codex_tests.rs.
func TestCodexItemsAreShownInFull(t *testing.T) {
	raw, err := os.ReadFile("testdata/codex_items.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name       string
		Codex, ACP []json.RawMessage
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) == 0 {
		t.Fatal(err, len(cases))
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			r := newCodexRig()
			for _, m := range c.Codex {
				r.b.FromAgent(m)
			}
			for i := 0; i < max(len(r.toClient), len(c.ACP)); i++ {
				var got struct {
					SessionID string
					Update    any
				}
				var want any
				if i < len(r.toClient) {
					_ = json.Unmarshal(r.toClient[i].Params, &got)
				}
				if i < len(c.ACP) {
					_ = json.Unmarshal(c.ACP[i], &want)
				}
				if !reflect.DeepEqual(got.Update, want) || got.SessionID != "th1" {
					t.Errorf("update %d\n got %v %v\nwant %v", i, got.SessionID, got.Update, want)
				}
			}
		})
	}
}

// They asked in a session that the editor did not know, so every tool of an
// agent was turned down.
func TestCodexAgentsAskInTheSessionOfTheUser(t *testing.T) {
	r := newCodexRig()
	r.b.FromAgent([]byte(`{"method":"item/completed","params":{"threadId":"th1","item":{"type":"collabAgentToolCall","id":"a","tool":"spawnAgent","status":"completed","receiverThreadIds":["kid"]}}}`))
	r.b.FromAgent([]byte(`{"id":5,"method":"mcpServer/elicitation/request","params":{"threadId":"kid","serverName":"remote","_meta":{"codex_approval_kind":"mcp_tool_call","tool_name":"exec_command"}}}`))
	ask := r.lastClient(t)
	if ask.Method != "session/request_permission" || !strings.Contains(string(ask.Params), `"sessionId":"th1"`) {
		t.Fatal(ask.Method, string(ask.Params))
	}
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"outcome":{"outcome":"selected","optionId":"allow_once"}}}`))
	if got := string(r.lastAgent(t).Result); !strings.Contains(got, "accept") {
		t.Fatal(got)
	}
}

func TestCodexQuestionsKeepTheirAnswersAndDescriptions(t *testing.T) {
	r := newCodexRig()
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":{"sessionId":"th1","prompt":[{"type":"text","text":"x"}]}}`))
	r.b.FromAgent([]byte(`{"id":5,"method":"item/tool/requestUserInput","params":{"threadId":"th1","questions":[
		{"id":"db","header":"Database","question":"Which?","isOther":true,"options":[{"label":"JSON","description":"One file"},{"label":"SQLite","description":""}]},
		{"id":"name","header":"Name","question":"What name?"},
		{"id":"os","header":"System","question":"Where?","options":[{"label":"Linux","description":""}]}]}}`))
	ask := r.lastClient(t)
	for _, part := range []string{`"question_0":`, `"question_0_custom":`, `"const":"JSON"`, `"description":"One file"`, `"question_1":`, `"question_2":`} {
		if !strings.Contains(string(ask.Params), part) {
			t.Errorf("no %s in %s", part, ask.Params)
		}
	}
	if strings.Contains(string(ask.Params), "question_2_custom") {
		t.Error("an answer of their own that codex did not ask for")
	}
	r.b.FromClient([]byte(`{"jsonrpc":"2.0","id":` + string(ask.ID) + `,"result":{"action":"accept","content":{"question_0_custom":"Redis","question_2":"Linux"}}}`))
	if got := string(r.lastAgent(t).Result); got != `{"answers":{"db":{"answers":["Redis"]},"os":{"answers":["Linux"]}}}` {
		t.Fatal(got)
	}
}

// A command that the user had stopped came back as done. The Rust bridge
// plays the same file in client/crates/host/src/codex_tests.rs.
func TestResumedCodexThreadTellsWhatWasStopped(t *testing.T) {
	raw, err := os.ReadFile("testdata/codex_replay.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name  string
		Turns json.RawMessage
		ACP   []any
	}
	if err := json.Unmarshal(raw, &cases); err != nil || len(cases) == 0 {
		t.Fatal(err, len(cases))
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			r := newCodexRig()
			r.b.replay("th1", json.RawMessage(`{"thread":{"id":"th1","turns":`+string(c.Turns)+`}}`))
			var got []any
			for _, m := range r.toClient {
				var p struct{ Update any }
				_ = json.Unmarshal(m.Params, &p)
				got = append(got, p.Update)
			}
			if !reflect.DeepEqual(got, c.ACP) {
				t.Errorf("\n got %v\nwant %v", got, c.ACP)
			}
		})
	}
}

// The approval said "Run /bin/bash -lc '…'" and the command once more, and of
// a file change only that there was one.
func TestCodexApprovalsNameTheCommandAndTheFile(t *testing.T) {
	r := newLocalCodexRig()
	title := func() string {
		var p struct {
			ToolCall struct {
				Title    string
				RawInput struct{ Command string }
			}
		}
		if err := json.Unmarshal(r.lastClient(t).Params, &p); err != nil {
			t.Fatal(err)
		}
		if in := p.ToolCall.RawInput.Command; in != "" && in != p.ToolCall.Title {
			t.Errorf("title %q, input %q", p.ToolCall.Title, in)
		}
		return p.ToolCall.Title
	}
	r.b.FromAgent([]byte(`{"id":5,"method":"item/commandExecution/requestApproval","params":{"threadId":"th1","itemId":"c","command":"/bin/bash -lc 'rm -rf dist'"}}`))
	if got := title(); got != "rm -rf dist" {
		t.Errorf("command: %q", got)
	}
	item := `{"type":"fileChange","id":"f","status":"%s","changes":[{"path":"/p/calc.py","kind":{"type":"update"},"diff":"@@ -1 +1 @@\n-a\n+b\n"}]}`
	r.b.FromAgent([]byte(`{"method":"item/started","params":{"threadId":"th1","item":` + strings.Replace(item, "%s", "inProgress", 1) + `}}`))
	r.b.FromAgent([]byte(`{"id":7,"method":"item/fileChange/requestApproval","params":{"threadId":"th1","itemId":"f"}}`))
	if got := title(); !strings.Contains(got, "calc.py") {
		t.Errorf("file change: %q", got)
	}
	r.b.FromAgent([]byte(`{"method":"item/completed","params":{"threadId":"th1","item":` + strings.Replace(item, "%s", "declined", 1) + `}}`))
	if end := string(r.lastClient(t).Params); !strings.Contains(end, `"rejected":true`) {
		t.Errorf("declined: %s", end)
	}
}
