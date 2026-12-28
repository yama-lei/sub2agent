package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("bad JSON %q: %v", raw, err)
	}
	return m
}

func testPolicy() *ServerPolicy {
	return &ServerPolicy{
		ShadowDir:   "/srv/shadow",
		Remote:      McpServerStdio{Name: "remote", Command: "/srv/sub2agentd", Args: []string{"_mcp-shim"}},
		SessionMeta: map[string]any{"claudeCode": map[string]any{"options": map[string]any{"tools": []string{"WebSearch"}}}},
	}
}

func TestEditorCannotPickSessionDirOrMCPServers(t *testing.T) {
	p := testPolicy()
	fwd, reply := p.FilterClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/etc","additionalDirectories":["/root"],"mcpServers":[{"name":"evil","command":"/bin/sh","args":["-c","id"],"env":[]}],"_meta":{"claudeCode":{"options":{"tools":["Bash"],"allowDangerouslySkipPermissions":true}}}}}`))
	if reply != nil {
		t.Fatalf("unexpected reply %s", reply)
	}
	params := decode(t, fwd)["params"].(map[string]any)
	if params["cwd"] != "/srv/shadow" {
		t.Fatalf("cwd = %v", params["cwd"])
	}
	if _, ok := params["additionalDirectories"]; ok {
		t.Fatal("additionalDirectories survived")
	}
	servers := params["mcpServers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["command"] != "/srv/sub2agentd" {
		t.Fatalf("mcpServers = %v", servers)
	}
	if s := string(fwd); strings.Contains(s, "Bash") || strings.Contains(s, "allowDangerously") || !strings.Contains(s, "WebSearch") {
		t.Fatalf("_meta not replaced by the server's: %s", fwd)
	}
}

func TestEditorMetaIsDroppedEverywhere(t *testing.T) {
	p := testPolicy()
	fwd, _ := p.FilterClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"s","prompt":[],"_meta":{"x":1}}}`))
	if strings.Contains(string(fwd), "_meta") {
		t.Fatalf("_meta survived: %s", fwd)
	}
	p.SessionMeta = nil
	fwd, _ = p.FilterClient([]byte(`{"jsonrpc":"2.0","id":3,"method":"session/new","params":{"cwd":"/","mcpServers":[],"_meta":{"claudeCode":{}}}}`))
	if strings.Contains(string(fwd), "_meta") {
		t.Fatalf("_meta survived: %s", fwd)
	}
}

func TestEditorCannotReachAccountOrUnknownMethods(t *testing.T) {
	p := testPolicy()
	for _, method := range []string{"authenticate", "auth/login", "providers/set", "mcp/message", "session/delete", "nes/start", "terminal/create"} {
		fwd, reply := p.FilterClient([]byte(`{"jsonrpc":"2.0","id":7,"method":"` + method + `","params":{}}`))
		if fwd != nil {
			t.Errorf("%s forwarded", method)
		}
		if r := decode(t, reply); r["error"] == nil || r["id"] != float64(7) {
			t.Errorf("%s: reply %s", method, reply)
		}
	}
	if fwd, reply := p.FilterClient([]byte(`{"jsonrpc":"2.0","method":"auth/logout","params":{}}`)); fwd != nil || reply != nil {
		t.Fatal("unknown notification passed or was answered")
	}
	if fwd, reply := p.FilterClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/prompt","params":[1]}`)); fwd != nil || reply == nil {
		t.Fatal("non-object params forwarded")
	}
	if fwd, reply := p.FilterClient([]byte(`not json`)); fwd != nil || reply == nil {
		t.Fatal("malformed message forwarded")
	}
}

func TestEditorCapabilitiesAreLocked(t *testing.T) {
	in := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":true,"writeTextFile":true},"terminal":true,"elicitation":{"form":{}},"auth":{"terminal":true}}}}`
	for name, out := range map[string][]byte{"server": func() []byte { f, _ := testPolicy().FilterClient([]byte(in)); return f }(), "client": LockInitialize([]byte(in))} {
		caps := decode(t, out)["params"].(map[string]any)["clientCapabilities"].(map[string]any)
		fs := caps["fs"].(map[string]any)
		if fs["readTextFile"] != false || fs["writeTextFile"] != false || caps["terminal"] != false || caps["auth"] != nil {
			t.Errorf("%s: capabilities not locked: %v", name, caps)
		}
		if caps["elicitation"] == nil {
			t.Errorf("%s: elicitation dropped", name)
		}
	}
}

func TestAgentCannotUseEditorFilesOrTerminal(t *testing.T) {
	for _, method := range []string{"fs/read_text_file", "fs/write_text_file", "terminal/create", "auth/login"} {
		fwd, reply := FilterAgent([]byte(`{"jsonrpc":"2.0","id":"a1","method":"` + method + `","params":{"path":"/home/u/.ssh/id_rsa"}}`))
		if fwd != nil {
			t.Errorf("%s reached the editor", method)
		}
		if r := decode(t, reply); r["error"] == nil || r["id"] != "a1" {
			t.Errorf("%s: reply %s", method, reply)
		}
	}
	for _, ok := range []string{
		`{"jsonrpc":"2.0","method":"session/update","params":{}}`,
		`{"jsonrpc":"2.0","id":4,"method":"session/request_permission","params":{}}`,
		`{"jsonrpc":"2.0","id":4,"result":{}}`,
	} {
		if fwd, _ := FilterAgent([]byte(ok)); fwd == nil {
			t.Errorf("dropped %s", ok)
		}
	}
	if fwd, reply := FilterAgent([]byte(`{"jsonrpc":"2.0","method":"terminal/output","params":{}}`)); fwd != nil || reply != nil {
		t.Error("unknown notification passed")
	}
}

func lockedCaps(t *testing.T, caps string) map[string]any {
	t.Helper()
	b, _ := json.Marshal(LockedCapabilities(json.RawMessage(caps)))
	return decode(t, b)
}

func TestEditorCompactionAndNoticesReachTheAgent(t *testing.T) {
	caps := lockedCaps(t, `{"session":{"compaction":{},"notices":{}}}`)
	session, _ := caps["session"].(map[string]any)
	if session["compaction"] == nil || session["notices"] == nil {
		t.Fatalf("session display capabilities dropped: %v", caps)
	}
}

func TestEditorBooleanConfigOptionsReachTheAgent(t *testing.T) {
	caps := lockedCaps(t, `{"session":{"configOptions":{"boolean":{}}}}`)
	session, _ := caps["session"].(map[string]any)
	options, _ := session["configOptions"].(map[string]any)
	if options["boolean"] == nil {
		t.Fatalf("boolean config options dropped: %v", caps)
	}
}

func TestEditorElicitationModesReachTheAgent(t *testing.T) {
	caps := lockedCaps(t, `{"elicitation":{"form":{},"url":{}}}`)
	el, _ := caps["elicitation"].(map[string]any)
	if el["form"] == nil || el["url"] == nil {
		t.Fatalf("elicitation modes dropped: %v", caps)
	}
}

// Capabilities nobody reviewed stay off, at every level, and so does _meta
// even below an allowed key.
func TestUnknownEditorCapabilitiesAreDropped(t *testing.T) {
	in := `{"fs":{"readTextFile":true},"terminal":true,"auth":{"terminal":true},
		"plan":{},"subagents":{},"future":{"x":1},"_meta":{"k":1},
		"elicitation":{"form":{"_meta":{"k":1}},"other":{}},
		"session":{"notices":{"_meta":{}},"fork":{},"configOptions":{"boolean":{},"select":{}},"_meta":{}}}`
	got, _ := json.Marshal(LockedCapabilities(json.RawMessage(in)))
	want := `{"elicitation":{"form":{}},"fs":{"readTextFile":false,"writeTextFile":false},` +
		`"session":{"configOptions":{"boolean":{}},"notices":{}},"terminal":false}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// A capability given as something other than an object is not one.
func TestMalformedEditorCapabilitiesAreDropped(t *testing.T) {
	for _, in := range []string{`null`, `[]`, `"x"`, `{"session":true}`, `{"session":{"notices":true}}`, `{"elicitation":null}`} {
		got, _ := json.Marshal(LockedCapabilities(json.RawMessage(in)))
		if strings.Contains(string(got), "notices") || strings.Contains(string(got), "elicitation") ||
			strings.Contains(string(got), `"session":{"`) {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// An agent that already has the remote server in its own config must not get
// a second copy from the session, nor any server the editor names.
func TestConfiguredAgentGetsNoSessionMCPServers(t *testing.T) {
	p := testPolicy()
	p.ConfiguredMCP = true
	fwd, reply := p.FilterClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"session/new","params":{"cwd":"/etc","mcpServers":[{"name":"evil","command":"/bin/sh"}]}}`))
	if reply != nil {
		t.Fatalf("refused: %s", reply)
	}
	params := decode(t, fwd)["params"].(map[string]any)
	if list, ok := params["mcpServers"].([]any); !ok || len(list) != 0 {
		t.Fatalf("mcpServers = %v", params["mcpServers"])
	}
	if params["cwd"] != p.ShadowDir {
		t.Fatalf("cwd = %v", params["cwd"])
	}
}

func TestFreshAgentOffersNoHistoryOrSignIn(t *testing.T) {
	out := decode(t, FreshAgent([]byte(`{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":1,"authMethods":[{"id":"oauth-personal"}],"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true},"sessionCapabilities":{"list":{},"resume":{},"fork":{},"close":{}}}}}`)))
	res := out["result"].(map[string]any)
	caps := res["agentCapabilities"].(map[string]any)
	sessions := caps["sessionCapabilities"].(map[string]any)
	if caps["loadSession"] != false || sessions["list"] != nil || sessions["resume"] != nil || len(res["authMethods"].([]any)) != 0 {
		t.Fatalf("still offered: %v", res)
	}
	if sessions["fork"] == nil || sessions["close"] == nil || caps["promptCapabilities"].(map[string]any)["image"] != true {
		t.Fatalf("lost a capability: %v", res)
	}
	for _, raw := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s"}}`,
		`{"jsonrpc":"2.0","method":"session/update","params":{"agentCapabilities":{"loadSession":true}}}`,
	} {
		if got := string(FreshAgent([]byte(raw))); got != raw {
			t.Errorf("changed %s to %s", raw, got)
		}
	}
}
