// Package shim implements the hidden helper subcommands bundled inside
// sub2agentd (_mcp-shim and _xclip-shim) and the loopback Bridge that
// connects them to an active WSS session.
//
// Design lessons adapted from yetone/magpie (MIT):
//   - Callback URL & 24-byte random token live in a 0600 file inside a 0700
//     directory, never on argv.
//   - Loopback HTTP client explicitly sets Proxy: nil so account HTTPS_PROXY
//     never hijacks local callbacks.
//   - A `listed` sentinel file marks when the CLI has completed tools/list.
package shim

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/bayma888/sub2agent/internal/proto"
)

const (
	CommandMCP   = "_mcp-shim"
	CommandXclip = "_xclip-shim"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type callbackRequest struct {
	ToolCallID string          `json:"tool_call_id"`
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
}

type callbackResponse struct {
	Content json.RawMessage    `json:"content"`
	IsError bool               `json:"is_error,omitempty"`
	Tools   []proto.MCPToolDef `json:"tools,omitempty"`
}

// RunMCP runs the stdio MCP helper spawned by the remote CLI inside its sandbox.
// Args: <callback-file> <tools-file> [listed-file]
func RunMCP(args []string) error {
	if len(args) != 2 && len(args) != 3 {
		return errors.New("usage: sub2agentd _mcp-shim <callback-file> <tools-file> [listed-file]")
	}
	callbackURL := args[0]
	if !strings.HasPrefix(callbackURL, "http://") && !strings.HasPrefix(callbackURL, "https://") {
		b, err := os.ReadFile(callbackURL)
		if err != nil {
			return fmt.Errorf("read callback file: %w", err)
		}
		callbackURL = strings.TrimSpace(string(b))
	}
	b, err := os.ReadFile(args[1])
	if err != nil {
		return fmt.Errorf("read tools file: %w", err)
	}
	var tools []proto.MCPToolDef
	if err := json.Unmarshal(b, &tools); err != nil {
		return fmt.Errorf("parse tools file: %w", err)
	}
	var listedOnce sync.Once
	markListed := func() {}
	if len(args) == 3 && args[2] != "" {
		listedPath := args[2]
		markListed = func() {
			listedOnce.Do(func() { _ = os.WriteFile(listedPath, []byte("ok\n"), 0o600) })
		}
	}

	// Never use inherited HTTP_PROXY / HTTPS_PROXY for loopback callbacks.
	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.Proxy = nil
	client := &http.Client{Transport: direct}

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 16<<20)
	enc := json.NewEncoder(os.Stdout)
	var outMu sync.Mutex
	respond := func(v any) {
		outMu.Lock()
		_ = enc.Encode(v)
		outMu.Unlock()
	}

	var toolsMu sync.Mutex
	var listedWait chan struct{}
	updateTools := func(next []proto.MCPToolDef) {
		toolsMu.Lock()
		if len(next) == 0 || reflect.DeepEqual(next, tools) {
			toolsMu.Unlock()
			return
		}
		tools = next
		ch := make(chan struct{})
		listedWait = ch
		toolsMu.Unlock()
		respond(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
		}
	}

	var wg sync.WaitGroup
	for in.Scan() {
		line := bytes.TrimSpace(in.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		if len(req.ID) == 0 {
			continue // JSON-RPC notification
		}
		wg.Add(1)
		go func(req rpcRequest) {
			defer wg.Done()
			var result any
			var rpcErr any
			switch req.Method {
			case "initialize":
				result = map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
					"serverInfo":      map[string]any{"name": "sub2agent-remote", "version": "0.1.0"},
				}
			case "ping":
				result = map[string]any{}
			case "tools/list":
				toolsMu.Lock()
				list := make([]proto.MCPToolDef, len(tools))
				copy(list, tools)
				ch := listedWait
				listedWait = nil
				toolsMu.Unlock()
				if ch != nil {
					close(ch)
				}
				markListed()
				result = map[string]any{"tools": list}
			case "tools/call":
				var params struct {
					Name      string          `json:"name"`
					Arguments json.RawMessage `json:"arguments"`
				}
				if err := json.Unmarshal(req.Params, &params); err != nil || params.Name == "" {
					rpcErr = map[string]any{"code": -32602, "message": "invalid tools/call params"}
					break
				}
				if len(params.Arguments) == 0 {
					params.Arguments = json.RawMessage(`{}`)
				}
				var idBuf [12]byte
				_, _ = rand.Read(idBuf[:])
				payload, _ := json.Marshal(callbackRequest{
					ToolCallID: "mc_" + hex.EncodeToString(idBuf[:]),
					Name:       params.Name,
					Arguments:  params.Arguments,
				})
				resp, err := client.Post(callbackURL, "application/json", bytes.NewReader(payload))
				if err != nil {
					result = map[string]any{
						"content": []map[string]any{{"type": "text", "text": "sub2agent callback error: " + err.Error()}},
						"isError": true,
					}
					break
				}
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					result = map[string]any{
						"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("sub2agent bridge status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))}},
						"isError": true,
					}
					break
				}
				var cb callbackResponse
				if err := json.Unmarshal(body, &cb); err != nil {
					result = map[string]any{
						"content": []map[string]any{{"type": "text", "text": "invalid bridge response: " + err.Error()}},
						"isError": true,
					}
					break
				}
				if len(cb.Tools) > 0 {
					updateTools(cb.Tools)
				}
				content := cb.Content
				if len(content) == 0 {
					content = json.RawMessage(`[{"type":"text","text":""}]`)
				}
				result = map[string]any{
					"content": content,
					"isError": cb.IsError,
				}
			default:
				rpcErr = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
			}

			msg := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if rpcErr != nil {
				msg["error"] = rpcErr
			} else {
				msg["result"] = result
			}
			respond(msg)
		}(req)
	}
	wg.Wait()
	return in.Err()
}
