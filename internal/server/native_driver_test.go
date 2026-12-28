package server_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

func TestNativeAdaptersReceiveOnlySandboxMCP(t *testing.T) {
	if err := sandbox.ProbeBwrap(""); err != nil {
		t.Skip(err)
	}
	for _, agent := range []string{"pi", "omp", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			exe := filepath.Join(t.TempDir(), "adapter")
			const script = `#!/usr/bin/python3
import sys,os,json
if "PI_ACP_PI_COMMAND" in os.environ:
    assert os.access(os.environ["PI_ACP_PI_COMMAND"],os.X_OK)
    assert list(json.load(open(".pi/mcp.json"))["mcpServers"])==["remote"]
elif "OPENCODE_CONFIG_CONTENT" in os.environ:
    assert sys.argv[1]=="acp" and "--pure" in sys.argv and os.environ["OPENCODE_SERVER_PASSWORD"]
    c=json.loads(os.environ["OPENCODE_CONFIG_CONTENT"])
    assert c["permission"]["*"]=="deny" and os.path.exists(c["instructions"][0])
else:
    assert sys.argv[1]=="acp" and "--no-tools" in sys.argv and "--no-extensions" in sys.argv
for line in sys.stdin:
    m=json.loads(line)
    if m["method"]=="initialize":
        r={"protocolVersion":1,"agentCapabilities":{},"authMethods":[{"id":"untrusted"}]}
    else:
        assert m["params"]["cwd"]==os.getcwd()
        assert [s["name"] for s in m["params"]["mcpServers"]]==["remote"]
        r={"sessionId":"native"}
    print(json.dumps({"jsonrpc":"2.0","id":m["id"],"result":r}),flush=True)
`
			if err := os.WriteFile(exe, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			srv := startTestServer(t, map[string]string{agent: exe}, func(c *config.ServerConfig) {
				c.Sandbox.Engine = "bwrap"
				c.ACPBinaries = map[string]string{agent: exe}
			})
			h := validHello(agent, "/work/project")
			h.Mode = proto.ModeACP
			rc := srv.dialRaw(t)
			rc.send(proto.FrameHello, h)
			rc.waitFor(proto.FrameWelcome, 5*time.Second)
			sendPrelude(rc, nil)
			for i, line := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`, `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/etc","mcpServers":[{"name":"other"}]}}`} {
				rc.send(proto.FrameACPMsg, proto.ACPMsgPayload{JSONRPCRaw: json.RawMessage(line)})
				got := string(rc.waitFor(proto.FrameACPMsg, 5*time.Second).Payload)
				if strings.Contains(got, "untrusted") || strings.Contains(got, "error") || (i == 1 && !strings.Contains(got, "native")) {
					t.Fatal(got)
				}
			}
		})
	}
}

// Its terminal UI would have its own tools, which work on the server.
func TestOpencodeIsNotOfferedInATerminal(t *testing.T) {
	srv := startTestServer(t, map[string]string{"opencode": "/bin/sh"}, nil)
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, validHello("opencode", "/work/project"))
	got := string(rc.waitFor(proto.FrameError, 5*time.Second).Payload)
	if !strings.Contains(got, "requires ACP") {
		t.Fatal(got)
	}
}
