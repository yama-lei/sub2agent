package workspace

// The agent process of a workspace: `sub2agent acp <agent>` in the box,
// driven over ACP on its stdio. The client runs the agent's tool calls in
// the box; the agent itself runs on the gateway.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/sandbox"
)

type agentProc struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	session string
	done    chan struct{} // closed when the process is gone

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int
	waiting map[string]chan *acp.Msg
	loading bool // session/load is replaying history: not news
	stderr  tail
}

func (a *agentProc) send(raw []byte) error {
	a.writeMu.Lock()
	defer a.writeMu.Unlock()
	// An agent that stops reading is ended, not waited for.
	if d, ok := a.stdin.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = d.SetWriteDeadline(time.Now().Add(20 * time.Second))
	}
	_, err := a.stdin.Write(append(raw, '\n'))
	if errors.Is(err, os.ErrDeadlineExceeded) && a.cmd != nil {
		killGroup(a.cmd)
	}
	return err
}

// call sends a request and waits for its answer.
func (a *agentProc) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	a.mu.Lock()
	a.nextID++
	id := json.RawMessage(strconv.Itoa(a.nextID))
	c := make(chan *acp.Msg, 1)
	a.waiting[acp.IDKey(id)] = c
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.waiting, acp.IDKey(id))
		a.mu.Unlock()
	}()
	if err := a.send(acp.Encode(acp.Request(id, method, params))); err != nil {
		return nil, a.gone()
	}
	var m *acp.Msg
	select {
	case m = <-c:
	case <-a.done:
		select {
		case m = <-c:
		default:
			return nil, a.gone()
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if m.Error != nil {
		return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
	}
	return m.Result, nil
}

func (a *agentProc) gone() error {
	select {
	case <-a.done:
	case <-time.After(2 * time.Second):
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := lastLines(string(a.stderr.buf), 3); s != "" {
		return errors.New("the agent stopped: " + s)
	}
	return errors.New("the agent stopped")
}

func (a *agentProc) stop() {
	_ = a.stdin.Close()
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		killGroup(a.cmd)
		<-a.done
	}
}

type stderrWriter struct {
	a    *agentProc
	each func(string)
}

func (w stderrWriter) Write(p []byte) (int, error) {
	w.a.mu.Lock()
	w.a.stderr.Write(p)
	w.a.mu.Unlock()
	w.each(string(p))
	return len(p), nil
}

// startAgent launches the agent and opens its ACP session, resuming the
// workspace's earlier one when it can.
func (l *live) startAgent(ctx context.Context) (*agentProc, error) {
	ws := l.snapshot()
	l.mu.Lock()
	b := l.box
	l.mu.Unlock()
	if b == nil {
		return nil, errors.New("the workspace was closed; send the message again")
	}
	bin, cfg := b.clientPaths()
	argv := []string{bin, "acp", "--config", cfg}
	if ws.Model != "" {
		argv = append(argv, "--model", ws.Model)
	}
	argv = append(argv, ws.Agent)
	cmd, err := b.agentCommand(argv...)
	if err != nil {
		return nil, err
	}
	defer sandbox.Started(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	a := &agentProc{cmd: cmd, stdin: stdin, done: make(chan struct{}), waiting: map[string]chan *acp.Msg{}, stderr: tail{max: 4096}}
	logged := 0
	cmd.Stderr = stderrWriter{a: a, each: func(s string) {
		if logged < 16<<10 {
			logged += len(s)
			l.log.add("log", map[string]string{"stream": "agent", "text": s})
		}
	}}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the agent: %w", err)
	}
	read := make(chan struct{})
	go func() {
		defer close(read)
		r := bufio.NewReaderSize(stdout, 64<<10)
		for {
			line, err := acp.ReadLine(r, acp.MaxMessageBytes)
			if len(line) > 0 {
				l.fromAgent(a, line)
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					log.Printf("workspace %s: agent output: %v", ws.ID, err)
					killGroup(cmd)
				}
				return
			}
		}
	}()
	go func() {
		<-read
		_ = cmd.Wait()
		killGroup(cmd)
		close(a.done)
		l.agentGone(a)
	}()

	if err := l.openSession(ctx, a, ws, b.viewRepo()); err != nil {
		a.stop()
		return nil, err
	}
	return a, nil
}

func (l *live) openSession(ctx context.Context, a *agentProc, ws Workspace, cwd string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	res, err := a.call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		return err
	}
	var init struct {
		AgentCapabilities struct {
			LoadSession        bool `json:"loadSession"`
			PromptCapabilities struct {
				Image bool `json:"image"`
			} `json:"promptCapabilities"`
		} `json:"agentCapabilities"`
	}
	_ = json.Unmarshal(res, &init)

	type sessionResult struct {
		SessionID     string          `json:"sessionId"`
		ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
		Modes         json.RawMessage `json:"modes,omitempty"`
	}
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	var out sessionResult
	resumed := false
	if ws.AgentSession != "" && init.AgentCapabilities.LoadSession {
		a.mu.Lock()
		a.loading = true
		a.mu.Unlock()
		load := map[string]any{"cwd": params["cwd"], "mcpServers": params["mcpServers"], "sessionId": ws.AgentSession}
		res, err = a.call(ctx, "session/load", load)
		a.mu.Lock()
		a.loading = false
		a.mu.Unlock()
		if err == nil {
			_ = json.Unmarshal(res, &out)
			out.SessionID = ws.AgentSession
			resumed = true
		}
	}
	if !resumed {
		if res, err = a.call(ctx, "session/new", params); err != nil {
			return err
		}
		if err := json.Unmarshal(res, &out); err != nil || out.SessionID == "" {
			return errors.New("the agent opened no session")
		}
		if ws.AgentSession != "" {
			l.log.add("log", map[string]string{"stream": "agent", "text": "The earlier conversation could not be resumed; the agent starts fresh with the same files.\n"})
		}
	}
	a.session = out.SessionID
	l.update(func(w *Workspace) { w.AgentSession = out.SessionID })
	if out.ConfigOptions != nil || out.Modes != nil {
		l.log.add("session", map[string]json.RawMessage{"configOptions": out.ConfigOptions, "modes": out.Modes})
	}
	return nil
}

// fromAgent handles one message of the agent. The agent is not trusted:
// everything it sends is data for the timeline.
func (l *live) fromAgent(a *agentProc, line []byte) {
	m, err := acp.Parse(line)
	if err != nil {
		return
	}
	switch {
	case m.IsResponse():
		a.mu.Lock()
		c := a.waiting[acp.IDKey(m.ID)]
		delete(a.waiting, acp.IDKey(m.ID))
		a.mu.Unlock()
		if c != nil {
			c <- m
		}
	case m.Method == "session/update":
		var p struct {
			Update json.RawMessage `json:"update"`
		}
		a.mu.Lock()
		loading := a.loading
		a.mu.Unlock()
		if !loading && json.Unmarshal(m.Params, &p) == nil && len(p.Update) > 0 {
			l.log.add("acp", p.Update)
		}
	case m.Method == "session/request_permission" && m.IsRequest():
		l.askPermission(a, m)
	case m.Method == "elicitation/create" && m.IsRequest():
		_ = a.send(acp.Encode(acp.Response(m.ID, map[string]string{"action": "cancel"})))
	case m.IsRequest():
		_ = a.send(acp.Encode(acp.ErrorResponse(m.ID, acp.CodeMethodNotFound, "not available in a cloud workspace")))
	}
}
