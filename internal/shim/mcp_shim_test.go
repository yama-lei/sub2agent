package shim

import (
	"bufio"
	"context"
	"encoding/json"
	"os/exec"
	"testing"
	"time"

	"github.com/bayma888/sub2agent/internal/proto"
)

func TestMCPHelperSubprocessRoundTrip(t *testing.T) {
	// Build a tiny test harness using `go test` itself is awkward; instead
	// verify Bridge + RunMCP directly by running the current test binary as helper?
	// Even cleaner: spawn a real subprocess running `go run` or test-binary re-exec!
	tools := []proto.MCPToolDef{
		{
			Name:        "Read",
			Description: "Read a file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"}}}`),
		},
	}

	gotCalls := make(chan Call, 1)
	br, err := NewBridge(tools,
		func(c Call) { gotCalls <- c },
		nil,
		func(ctx context.Context, mimes []string) (ClipResult, error) {
			return ClipResult{MimeType: "image/png", Data: []byte("PNGDATA")}, nil
		},
	)
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}
	defer br.Close()

	// Build sub2agentd to test real _mcp-shim? We can test RunMCP via test-binary re-exec!
	cmd := exec.Command(t.TempDir()) // replaced below
	_ = cmd
	// Re-exec this test binary in helper mode (standard Go pattern, 0 build latency).
	helper := exec.Command("/proc/self/exe", "-test.run=^TestMCPHelperChild$")
	helper.Env = append(helper.Environ(),
		"SUB2AGENT_TEST_MCP_CHILD=1",
		"SUB2AGENT_TEST_CB="+br.CallbackFile(),
		"SUB2AGENT_TEST_TOOLS="+br.ToolsFile(),
		"SUB2AGENT_TEST_LISTED="+br.ListedFile(),
		// Poison proxy env to prove Proxy: nil works!
		"HTTP_PROXY=http://127.0.0.1:1",
		"HTTPS_PROXY=http://127.0.0.1:1",
	)
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer helper.Wait()

	sc := bufio.NewScanner(stdout)
	send := func(line string) {
		if _, err := stdin.Write([]byte(line + "\n")); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
	}

	// 1. initialize
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	if !sc.Scan() {
		t.Fatal("expected initialize response")
	}
	// 2. tools/list -> triggers Listed() sentinel
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if !sc.Scan() {
		t.Fatal("expected tools/list response")
	}
	select {
	case <-br.Listed():
	case <-time.After(2 * time.Second):
		t.Fatal("expected listed sentinel to trigger")
	}

	// 3. tools/call -> blocks until Bridge.Answer
	send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"Read","arguments":{"file_path":"main.go"}}}`)
	var call Call
	select {
	case call = <-gotCalls:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MCP call on bridge")
	}
	if call.Name != "Read" {
		t.Fatalf("unexpected call: %+v", call)
	}
	if err := br.Answer(Result{
		ID:      call.ID,
		Content: json.RawMessage(`[{"type":"text","text":"package main"}]`),
	}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if !sc.Scan() {
		t.Fatal("expected tools/call response")
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, sc.Text())
	}
	if len(resp.Result.Content) != 1 || resp.Result.Content[0].Text != "package main" {
		t.Fatalf("unexpected tool result: %s", sc.Text())
	}
	stdin.Close()
}

func TestMCPHelperChild(t *testing.T) {
	if t.TempDir() == "" {
		return
	}
	// Only active when re-executed by TestMCPHelperSubprocessRoundTrip.
	if v := lookupEnv("SUB2AGENT_TEST_MCP_CHILD"); v != "1" {
		return
	}
	_ = RunMCP([]string{
		lookupEnv("SUB2AGENT_TEST_CB"),
		lookupEnv("SUB2AGENT_TEST_TOOLS"),
		lookupEnv("SUB2AGENT_TEST_LISTED"),
	})
}

func lookupEnv(k string) string {
	v, _ := syscallGetenv(k)
	return v
}
