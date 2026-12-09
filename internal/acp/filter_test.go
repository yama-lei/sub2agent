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
