package peer

import (
	"encoding/json"
	"testing"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/acp/acpschema"
	"github.com/yama-lei/sub2agent/internal/config"
)

// TestLocalACPRepliesMatchPinnedSchema: what `sub acp` says by itself
// (spec §13.7) is valid ACP v1 at the pinned revision.
func TestLocalACPRepliesMatchPinnedSchema(t *testing.T) {
	s, err := acpschema.Load(1)
	if err != nil {
		t.Fatal(err)
	}
	result := func(raw []byte) []byte {
		m, err := acp.Parse(raw)
		if err != nil || m.Error != nil {
			t.Fatalf("not a result: %s", raw)
		}
		return m.Result
	}
	errObj := func(raw []byte) []byte {
		m, _ := acp.Parse(raw)
		b, _ := json.Marshal(m.Error)
		return b
	}
	for _, terminal := range []bool{true, false} {
		if err := s.Validate("InitializeResponse", result(localInitialize(json.RawMessage("1"), terminal, "dev"))); err != nil {
			t.Errorf("local initialize (terminal=%v): %v", terminal, err)
		}
		vendor := []byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"authMethods":[{"id":"vendor","name":"Vendor"},{"id":"sub2agent-login","name":"spoof"}]}}`)
		merged := result(withLoginMethod(vendor, terminal))
		if err := s.Validate("InitializeResponse", merged); err != nil {
			t.Errorf("merged initialize: %v", err)
		}
		var res struct {
			AuthMethods []map[string]any `json:"authMethods"`
		}
		_ = json.Unmarshal(merged, &res)
		if len(res.AuthMethods) != 2 || res.AuthMethods[1]["name"] == "spoof" {
			t.Errorf("vendor's spoofed sub2agent-login survived: %v", res.AuthMethods)
		}
	}
	m := &acp.Msg{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "authenticate", Params: json.RawMessage(`{"methodId":"sub2agent-login"}`)}
	if err := s.Validate("Error", errObj(authenticateReply(m, configNone(), ""))); err != nil {
		t.Errorf("auth-required error: %v", err)
	}
}

func configNone() (c config.ClientConfig) { return }
