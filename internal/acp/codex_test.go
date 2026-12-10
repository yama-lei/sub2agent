package acp

import (
	"encoding/json"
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
