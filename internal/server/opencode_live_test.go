//go:build linux && live

package server_test

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

// The installed opencode opens a session in the server's own sandbox. It
// calls no model.
func TestOpencodeOpensASessionInTheSandbox(t *testing.T) {
	if err := sandbox.ProbeBwrap(""); err != nil {
		t.Skip(err)
	}
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip(err)
	}
	srv := startTestServer(t, map[string]string{"opencode": bin}, func(c *config.ServerConfig) {
		c.Sandbox.Engine = "bwrap"
		c.ACPBinaries = map[string]string{"opencode": bin}
	})
	h := validHello("opencode", "/work/project")
	h.Mode = proto.ModeACP
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, h)
	rc.waitFor(proto.FrameWelcome, 5*time.Second)
	sendPrelude(rc, nil)
	call := func(id int, method, params string) (answer, updates string) {
		t.Helper()
		line := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params)
		rc.send(proto.FrameACPMsg, proto.ACPMsgPayload{JSONRPCRaw: json.RawMessage(line)})
		for {
			got := string(rc.waitFor(proto.FrameACPMsg, 30*time.Second).Payload)
			if !strings.Contains(got, `"method"`) {
				if strings.Contains(got, `"error"`) {
					t.Fatalf("%s: %s", method, got)
				}
				return got, updates
			}
			updates += got
		}
	}
	call(1, "initialize", `{"protocolVersion":1}`)
	answer, _ := call(2, "session/new", `{"cwd":"/etc","mcpServers":[]}`)
	var opened struct {
		Raw struct {
			Result struct{ SessionID string }
		} `json:"jsonrpc_raw"`
	}
	if err := json.Unmarshal([]byte(answer), &opened); err != nil || opened.Raw.Result.SessionID == "" {
		t.Fatalf("%v: %.500s", err, answer)
	}
	commands := string(rc.waitFor(proto.FrameACPMsg, 10*time.Second).Payload)
	if !strings.Contains(commands, `"review"`) || !strings.Contains(commands, `"compact"`) {
		t.Fatal(commands)
	}
	call(3, "session/set_config_option", `{"sessionId":"`+opened.Raw.Result.SessionID+`","configId":"mode","value":"plan"}`)
}
