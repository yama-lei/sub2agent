package shim

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/proto"
)

// Call represents an incoming MCP tools/call waiting for the remote client's answer.
type Call struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

// Result answers a parked Call.
type Result struct {
	ID      string
	Content json.RawMessage
	IsError bool
	Tools   []proto.MCPToolDef
}

// ClipResult carries clipboard bytes fetched from the user's machine.
type ClipResult struct {
	MimeType string
	Data     []byte
	Empty    bool
	Err      string
}

// Bridge exposes a loopback HTTP callback for one session's _mcp-shim and _xclip-shim.
type Bridge struct {
	dir    string
	token  string
	ln     net.Listener
	srv    *http.Server
	onCall func(Call)
	onDrop func(callID string)
	onClip func(ctx context.Context, mimeTypes []string) (ClipResult, error)
	listed chan struct{}
	closed chan struct{}
	once   sync.Once

	mu      sync.Mutex
	waiting map[string]chan callbackResponse
	ended   bool
	edits   func() bool // see AllowEdits
}

// NewBridge creates a per-session loopback callback server and writes its 0600 files.
func NewBridge(
	tools []proto.MCPToolDef,
	onCall func(Call),
	onDrop func(callID string),
	onClip func(ctx context.Context, mimeTypes []string) (ClipResult, error),
) (*Bridge, error) {
	dir, err := os.MkdirTemp("", "sub2agent-shim-")
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	var tok [24]byte
	if _, err := rand.Read(tok[:]); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	b := &Bridge{
		dir:     dir,
		token:   hex.EncodeToString(tok[:]),
		onCall:  onCall,
		onDrop:  onDrop,
		onClip:  onClip,
		listed:  make(chan struct{}),
		closed:  make(chan struct{}),
		waiting: map[string]chan callbackResponse{},
	}
	toolsRaw, err := json.Marshal(tools)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	if err := os.WriteFile(b.ToolsFile(), toolsRaw, 0o600); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	// A unix socket in the session's 0700 dir, which the sandbox binds: the
	// CLI runs in its own network namespace and has no host loopback.
	ln, err := net.Listen("unix", b.SocketFile())
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	b.ln = ln
	mcpURL := fmt.Sprintf("http://%s/%s/mcp", socketHost, b.token)
	clipURL := fmt.Sprintf("http://%s/%s/clip", socketHost, b.token)
	if err := os.WriteFile(b.CallbackFile(), []byte(mcpURL+"\n"), 0o600); err != nil {
		ln.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	if err := os.WriteFile(b.ClipFile(), []byte(clipURL+"\n"), 0o600); err != nil {
		ln.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	b.srv = &http.Server{Handler: http.HandlerFunc(b.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = b.srv.Serve(ln) }()
	go b.watchListed()
	return b, nil
}

func (b *Bridge) Dir() string             { return b.dir }
func (b *Bridge) SocketFile() string      { return filepath.Join(b.dir, SocketName) }
func (b *Bridge) CallbackFile() string    { return filepath.Join(b.dir, "callback") }
func (b *Bridge) ClipFile() string        { return filepath.Join(b.dir, "clip") }
func (b *Bridge) ToolsFile() string       { return filepath.Join(b.dir, "tools.json") }
func (b *Bridge) ListedFile() string      { return filepath.Join(b.dir, "listed") }
func (b *Bridge) Listed() <-chan struct{} { return b.listed }

// MCPArgs returns the subcommand + file arguments to pass to sub2agentd.
func (b *Bridge) MCPArgs() []string {
	return []string{CommandMCP, b.CallbackFile(), b.ToolsFile(), b.ListedFile()}
}

// EditHookArgs returns the subcommand + file argument of the edit hook.
func (b *Bridge) EditHookArgs() []string {
	return []string{CommandEditHook, b.CallbackFile()}
}

// AllowEdits has the edit hook let file changes through while ok says so.
// Without it the hook always asks.
func (b *Bridge) AllowEdits(ok func() bool) {
	b.mu.Lock()
	b.edits = ok
	b.mu.Unlock()
}

// UpdateTools rewrites tools.json (used when tools sync before or during session).
func (b *Bridge) UpdateTools(tools []proto.MCPToolDef) error {
	raw, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	return os.WriteFile(b.ToolsFile(), raw, 0o600)
}

func (b *Bridge) watchListed() {
	t := time.NewTicker(25 * time.Millisecond)
	defer t.Stop()
	for {
		if _, err := os.Stat(b.ListedFile()); err == nil {
			close(b.listed)
			return
		}
		select {
		case <-t.C:
		case <-b.closed:
			return
		}
	}
}

func (b *Bridge) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	mcpPath := "/" + b.token + "/mcp"
	clipPath := "/" + b.token + "/clip"
	editsPath := "/" + b.token + "/edits"
	switch {
	case subtle.ConstantTimeCompare([]byte(r.URL.Path), []byte(mcpPath)) == 1:
		b.serveMCP(w, r)
	case subtle.ConstantTimeCompare([]byte(r.URL.Path), []byte(clipPath)) == 1:
		b.serveClip(w, r)
	case subtle.ConstantTimeCompare([]byte(r.URL.Path), []byte(editsPath)) == 1:
		b.mu.Lock()
		ok, ended := b.edits, b.ended
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(editsResponse{Allow: !ended && ok != nil && ok()})
	default:
		http.NotFound(w, r)
	}
}

func (b *Bridge) serveMCP(w http.ResponseWriter, r *http.Request) {
	var req callbackRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&req); err != nil || req.Name == "" || req.ToolCallID == "" {
		http.Error(w, "invalid mcp callback request", http.StatusBadRequest)
		return
	}
	ch := make(chan callbackResponse, 1)
	b.mu.Lock()
	if b.ended {
		b.mu.Unlock()
		http.Error(w, "session ended", http.StatusGone)
		return
	}
	if _, exists := b.waiting[req.ToolCallID]; exists {
		b.mu.Unlock()
		http.Error(w, "duplicate active tool call", http.StatusConflict)
		return
	}
	if len(b.waiting) >= 64 {
		b.mu.Unlock()
		http.Error(w, "too many active tool calls", http.StatusTooManyRequests)
		return
	}
	b.waiting[req.ToolCallID] = ch
	b.mu.Unlock()

	if b.onCall != nil {
		// The handler is already per call. Finish dispatch before a dropped
		// request can cancel it, so cancellation cannot race ahead of the call.
		b.onCall(Call{ID: req.ToolCallID, Name: req.Name, Arguments: req.Arguments})
	}

	select {
	case res, ok := <-ch:
		if !ok {
			http.Error(w, "session ended", http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	case <-r.Context().Done():
		b.mu.Lock()
		waiting := b.waiting[req.ToolCallID] == ch
		if waiting {
			delete(b.waiting, req.ToolCallID)
		}
		b.mu.Unlock()
		if waiting && b.onDrop != nil {
			b.onDrop(req.ToolCallID)
		}
	}
}

func (b *Bridge) serveClip(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MimeTypes []string `json:"mime_types"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	if b.onClip == nil {
		http.Error(w, "clipboard unavailable", http.StatusNotImplemented)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	res, err := b.onClip(ctx, req.MimeTypes)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"mime_type": res.MimeType,
		"data_b64":  base64.StdEncoding.EncodeToString(res.Data),
		"empty":     res.Empty,
		"err":       res.Err,
	})
}

// Answer unblocks the waiting _mcp-shim callback for res.ID.
func (b *Bridge) Answer(res Result) error {
	b.mu.Lock()
	ch, ok := b.waiting[res.ID]
	if ok {
		delete(b.waiting, res.ID)
	}
	b.mu.Unlock()
	if !ok {
		return errors.New("shim: call not waiting")
	}
	ch <- callbackResponse{Content: res.Content, IsError: res.IsError, Tools: res.Tools}
	close(ch)
	return nil
}

// Close terminates the loopback server, unblocks all waiters, and deletes temp files.
func (b *Bridge) Close() {
	b.once.Do(func() {
		close(b.closed)
		b.mu.Lock()
		b.ended = true
		for id, ch := range b.waiting {
			delete(b.waiting, id)
			close(ch)
		}
		b.mu.Unlock()
		_ = b.srv.Close()
		_ = b.ln.Close()
		_ = os.RemoveAll(b.dir)
	})
}

// SocketName is the bridge's unix socket, next to its callback files.
const SocketName = "bridge.sock"

// socketHost is the placeholder host in callback URLs served over the socket.
const socketHost = "bridge.sock"

// callbackClient returns an HTTP client for a callback URL read from
// urlFile: it dials the bridge socket next to that file and never uses a
// proxy.
func callbackClient(urlFile string) *http.Client {
	sock := filepath.Join(filepath.Dir(urlFile), SocketName)
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}
	return &http.Client{Transport: tr}
}
