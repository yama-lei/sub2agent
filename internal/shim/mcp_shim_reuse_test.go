package shim

import (
	"bufio"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// The shim answered first and forgot the request afterwards, so an agent
// that numbers every request 1 was now and then told that its next one was
// a duplicate.
func TestRequestIDIsFreeOnceItsAnswerArrives(t *testing.T) {
	br, err := NewBridge([]proto.MCPToolDef{}, func(Call) {}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close()
	helper := exec.Command("/proc/self/exe", "-test.run=^TestMCPHelperChild$")
	helper.Env = append(helper.Environ(),
		"SUB2AGENT_TEST_MCP_CHILD=1",
		"SUB2AGENT_TEST_CB="+br.CallbackFile(),
		"SUB2AGENT_TEST_TOOLS="+br.ToolsFile(),
		"SUB2AGENT_TEST_LISTED="+br.ListedFile(),
	)
	stdin, err := helper.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer helper.Wait()
	defer stdin.Close()
	replies := bufio.NewScanner(stdout)
	for i := 0; i < 20000; i++ {
		if _, err := fmt.Fprintln(stdin, `{"jsonrpc":"2.0","id":1,"method":"ping"}`); err != nil {
			t.Fatal(err)
		}
		if !replies.Scan() {
			t.Fatalf("no answer to request %d: %v", i, replies.Err())
		}
		if !strings.Contains(replies.Text(), `"result"`) {
			t.Fatalf("request %d was refused: %s", i, replies.Text())
		}
	}
}
