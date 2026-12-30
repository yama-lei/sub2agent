package mcphub

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
)

const (
	helloWait   = 15 * time.Second
	writeWait   = 15 * time.Second
	maxFrame    = 32 << 20
	lostMidCall = problem("the connection to the machine was lost; the action may or may not have happened")
)

// machine is a connected "sub mcp serve": one folder on one computer.
type machine struct {
	id, userID, name, folder, level string
	token                           string // its API key, checked on each call
	conn                            *websocket.Conn

	writing sync.Mutex
	mu      sync.Mutex
	calls   map[string]chan proto.MCPResultPayload
	gone    chan struct{}
	once    sync.Once
}

func (m *machine) send(kind proto.FrameType, payload any) error {
	env, err := proto.NewEnvelope(kind, 0, 0, "", payload)
	if err != nil {
		return err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	m.writing.Lock()
	defer m.writing.Unlock()
	_ = m.conn.SetWriteDeadline(time.Now().Add(writeWait))
	return m.conn.WriteMessage(websocket.TextMessage, b)
}

// close ends the connection; with a code the client learns why and does not
// come back.
func (m *machine) close(code, why string) {
	m.once.Do(func() {
		close(m.gone)
		if code != "" {
			_ = m.send(proto.FrameError, map[string]string{"code": code, "message": why})
		}
		_ = m.conn.Close()
	})
}

var (
	upgrader         = websocket.Upgrader{ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10}
	machineIDPattern = regexp.MustCompile(`^[0-9a-f]{32,64}$`)
)

// ServeMachine takes a machine's connection, GET /v1/machine.
func (h *Hub) ServeMachine(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	p, err := h.Store.Authenticate(r.Context(), token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(maxFrame)
	m := &machine{userID: p.UserID, token: token, conn: conn, calls: map[string]chan proto.MCPResultPayload{}, gone: make(chan struct{})}
	defer m.close("", "")

	_ = conn.SetReadDeadline(time.Now().Add(helloWait))
	var env proto.Envelope
	var hello proto.MachineHelloPayload
	if conn.ReadJSON(&env) != nil {
		return
	}
	if env.Type != proto.FrameMachineHello || json.Unmarshal(env.Payload, &hello) != nil ||
		!machineIDPattern.MatchString(hello.MachineID) || hello.Folder == "" || len(hello.Folder) > 2000 || rank(machineLevels, hello.Level) == 0 {
		m.close("bad_request", "invalid machine_hello")
		return
	}
	sum := sha256.Sum256([]byte(p.UserID + "\x00" + hello.MachineID + "\x00" + hello.Folder))
	m.id = hex.EncodeToString(sum[:12])
	m.name, m.folder, m.level = plain(hello.Name, 60), plain(hello.Folder, 500), hello.Level
	if m.name == "" {
		m.name = "machine"
	}
	err = h.Store.SaveMCPMachine(r.Context(), controlplane.MCPMachine{ID: m.id, UserID: m.userID, Name: m.name, OS: plain(hello.OS, 30), Folder: m.folder})
	if errors.Is(err, controlplane.ErrMCPTooManyMachines) {
		m.close("bad_request", "you serve too many folders; remove some on the portal's Connections page")
		return
	}
	if err != nil {
		log.Printf("mcp: saving a machine: %v", err)
		return
	}
	if m.send(proto.FrameMachineReady, proto.MachineReadyPayload{ID: m.id}) != nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	old := h.machines[m.id]
	h.machines[m.id] = m
	h.mu.Unlock()
	if old != nil {
		old.close("replaced", "this folder is now served by another sub mcp serve")
	}
	log.Printf("mcp: user %s serves machine %s (%s)", m.userID, m.id, m.level)
	defer func() {
		h.mu.Lock()
		if h.machines[m.id] == m {
			delete(h.machines, m.id)
		}
		h.mu.Unlock()
		// Last seen.
		_ = h.Store.SaveMCPMachine(context.Background(), controlplane.MCPMachine{ID: m.id, UserID: m.userID, Name: m.name, OS: plain(hello.OS, 30), Folder: m.folder})
	}()

	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(3 * h.Keepalive)) }
	alive()
	conn.SetPongHandler(func(string) error { alive(); return nil })
	go func() {
		t := time.NewTicker(h.Keepalive)
		defer t.Stop()
		for {
			select {
			case <-m.gone:
				return
			case <-t.C:
				if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)) != nil {
					m.close("", "")
					return
				}
			}
		}
	}()
	for {
		var env proto.Envelope
		if err := conn.ReadJSON(&env); err != nil {
			return
		}
		alive()
		if env.Type != proto.FrameMCPResult {
			continue
		}
		var res proto.MCPResultPayload
		if json.Unmarshal(env.Payload, &res) != nil {
			continue
		}
		m.mu.Lock()
		c := m.calls[res.CallID]
		delete(m.calls, res.CallID)
		m.mu.Unlock()
		if c != nil {
			c <- res // buffered
		}
	}
}

// ask runs a tool on the machine.
func (m *machine) ask(ctx context.Context, from, name string, args map[string]json.RawMessage) (proto.MCPResultPayload, error) {
	var none proto.MCPResultPayload
	id, err := crypto.RandomHex(12)
	if err != nil {
		return none, err
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return none, err
	}
	answer := make(chan proto.MCPResultPayload, 1)
	m.mu.Lock()
	m.calls[id] = answer
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.calls, id)
		m.mu.Unlock()
	}()
	if err := m.send(proto.FrameMCPCall, proto.MCPCallPayload{CallID: id, Name: name, Arguments: raw, From: from}); err != nil {
		m.close("", "")
		return none, lostMidCall
	}
	select {
	case res := <-answer:
		return res, nil
	case <-m.gone:
		return none, lostMidCall
	case <-ctx.Done():
		_ = m.send(proto.FrameMCPCancel, map[string]string{"call_id": id})
		return none, ctx.Err()
	}
}

// machineView is a machine as the portal and the tools show it. Level is
// what it offers now.
type machineView struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	OS         string    `json:"os"`
	Folder     string    `json:"folder"`
	Online     bool      `json:"online"`
	Level      string    `json:"level"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

func (h *Hub) machineList(ctx context.Context, userID string) ([]machineView, error) {
	list, err := h.Store.MCPMachines(ctx, userID)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []machineView{}
	for _, m := range list {
		v := machineView{ID: m.ID, Name: m.Name, OS: m.OS, Folder: m.Folder, LastSeenAt: m.LastSeenAt}
		if on := h.machines[m.ID]; on != nil && on.userID == userID {
			v.Online, v.Level = true, on.level
		}
		out = append(out, v)
	}
	return out, nil
}

// onMachine finds the machine, checks both sides' levels and runs the tool.
func (c *call) onMachine(which, name, remote string, level int, args map[string]json.RawMessage) (toolResult, error) {
	none := toolResult{}
	list, err := c.h.machineList(c.ctx, c.grant.UserID)
	if err != nil {
		return none, err
	}
	var found []machineView
	for _, m := range list {
		if rank(machineLevels, c.grant.Access.Machines[m.ID]) > 0 && (which == "" || which == m.ID || strings.EqualFold(which, m.Name)) {
			found = append(found, m)
		}
	}
	switch {
	case len(found) == 0:
		return none, problem("there is no such machine among those the user allowed; see list_machines")
	case len(found) > 1:
		return none, problem("say which machine: pass its id from list_machines")
	}
	v := found[0]
	detail := ""
	for _, k := range []string{"command", "file_path", "pattern", "job_id"} {
		if json.Unmarshal(args[k], &detail) == nil && detail != "" {
			break
		}
	}
	*c.target = v.Name + ": " + detail
	if rank(machineLevels, c.grant.Access.Machines[v.ID]) < level {
		return none, problem(fmt.Sprintf("the user has not allowed %s on %s; they can change that at %s/#connections", name, v.Name, c.h.PublicURL))
	}
	c.h.mu.Lock()
	m := c.h.machines[v.ID]
	c.h.mu.Unlock()
	if m == nil || m.userID != c.grant.UserID {
		return none, problem(fmt.Sprintf("%s is offline; the user starts it with \"sub mcp serve\" in %s", v.Name, v.Folder))
	}
	if rank(machineLevels, m.level) < level {
		return none, problem(fmt.Sprintf("%s does not offer %s: it was started without --allow-%s", v.Name, name, machineLevels[level]))
	}
	p, err := c.h.Store.Authenticate(c.ctx, m.token)
	if errors.Is(err, controlplane.ErrUnauthorized) || (err == nil && p.UserID != m.userID) {
		m.close("auth", "the API key is no longer valid")
		return none, problem(v.Name + " is offline: its API key is no longer valid")
	}
	if err != nil {
		return none, err
	}
	res, err := m.ask(c.ctx, c.grant.ClientName, remote, args)
	if err != nil {
		return none, err
	}
	var blocks []content
	if err := json.Unmarshal(res.Content, &blocks); err != nil {
		return none, problem("the machine sent an answer that cannot be read")
	}
	out := toolResult{failed: res.IsError, content: []content{}}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if len(b.Text) > maxText {
				b.Text = strings.ToValidUTF8(b.Text[:maxText], "") + "\n… the rest was left out"
			}
			out.content = append(out.content, content{Type: "text", Text: b.Text})
		case "image":
			out.content = append(out.content, content{Type: "image", Data: b.Data, MimeType: b.MimeType})
		}
	}
	return out, nil
}
