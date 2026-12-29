package server

// A worker whose connection drops comes back to its running agent
// (dev-docs/spec.md §13.16). The server keeps the agent running and holds
// what it sends. If the worker stays away too long the turn is cancelled, so
// that no agent works for long with nobody able to reach it.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

const (
	// reattachOffer is the env_meta key of the offer, "1" in the first hello,
	// and the capability in the welcome. In the hello of a worker that comes
	// back it holds the ID of its tool registration.
	reattachOffer = "acp_reattach"
	// cancelGrace is how long a cancelled turn may take to end.
	cancelGrace = 10 * time.Second
	// replaceWait is how long a new session waits for the one it replaces to
	// give back its account.
	replaceWait = 8 * time.Second

	connectionLost = "connection lost, outcome unknown: the tool may have run in part"
)

// reattach is the state of a session whose worker may come back.
type reattach struct {
	// in keeps the client's frames in order. Session.mu guards last.
	in   sync.Mutex
	last uint64 // the last numbered client frame taken

	mu      sync.Mutex
	prompts map[string]string // running prompts, by request: their session
	asks    map[string]ask    // the agent's requests nobody answered yet
	resumes bool              // the agent can load the conversation again
	// away: the turn was cancelled for the missing client. Until one is back
	// nothing may wait for it.
	away bool
	// cancelled is told to the next client to attach.
	cancelled bool
	// ending: the process is being stopped, so no message may reach it.
	ending  bool
	offline *time.Timer
}

type ask struct {
	id     json.RawMessage
	method string
	seq    uint64
}

func newReattach() *reattach {
	return &reattach{prompts: map[string]string{}, asks: map[string]ask{}}
}

// mayReattach reports whether the hello of a returning client comes from the
// worker that owns the session's tools.
func (s *Session) mayReattach(h *proto.HelloPayload) bool {
	return s.re != nil && h.Mode == proto.ModeACP &&
		subtle.ConstantTimeCompare([]byte(h.EnvMeta[reattachOffer]), []byte(s.mcp.serverID)) == 1
}

// take reports whether to handle a frame of conn: not one of a connection
// that was replaced, and none twice. A number left out means a message was
// lost, which nothing can repair: the connection ends.
func (s *Session) take(conn *websocket.Conn, env *proto.Envelope) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != conn || s.exited {
		return false
	}
	if env.Type != proto.FrameACPMsg {
		return true
	}
	if env.Seq != s.re.last+1 {
		if env.Seq == 0 || env.Seq > s.re.last {
			log.Printf("session %s: client frame %d after %d", s.id, env.Seq, s.re.last)
			_ = conn.Close()
		}
		return false
	}
	s.re.last = env.Seq
	return true
}

// ackLoop tells the client which of its frames arrived. The read loop only
// wakes it: were it to write itself, two full pipes could wait for each other.
func (s *Session) ackLoop(conn *websocket.Conn, wake <-chan struct{}) {
	for range wake {
		s.writeMu.Lock()
		s.mu.Lock()
		last, current := s.re.last, s.conn == conn
		s.mu.Unlock()
		if current {
			env, _ := proto.NewEnvelope(proto.FrameAck, 0, last, "", nil)
			raw, _ := json.Marshal(env)
			s.writeLocked(conn, raw)
		}
		s.writeMu.Unlock()
	}
}

// fromClient notes what the client asks for and drops an answer to a
// question that is no longer open, such as an approval given too late.
func (r *reattach) fromClient(raw []byte) bool {
	m, err := acp.Parse(raw)
	if err != nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ending {
		return false
	}
	if m.IsResponse() {
		key := acp.IDKey(m.ID)
		_, open := r.asks[key]
		delete(r.asks, key)
		return open
	}
	if m.IsRequest() && m.Method == "session/prompt" {
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		r.prompts[acp.IDKey(m.ID)] = p.SessionID
		r.cancelled = false
	}
	return true
}

// emitReattach is emitACP for a session that can be reattached.
func (s *Session) emitReattach(env proto.Envelope, raw []byte) {
	r := s.re
	m, err := acp.Parse(raw)
	if err != nil {
		s.emit(env)
		return
	}
	s.writeMu.Lock()
	r.mu.Lock()
	if m.IsRequest() && r.away {
		r.mu.Unlock()
		s.writeMu.Unlock()
		// Not here: the agent may be waiting for this loop to read on.
		go s.refuseAsks([]ask{{id: m.ID, method: m.Method}})
		return
	}
	r.mu.Unlock()
	seq := s.emitLocked(env)
	r.mu.Lock()
	ended := false
	switch {
	case m.IsRequest():
		r.asks[acp.IDKey(m.ID)] = ask{id: m.ID, method: m.Method, seq: seq}
	case m.IsResponse():
		key := acp.IDKey(m.ID)
		_, ended = r.prompts[key]
		delete(r.prompts, key)
		var p struct {
			AgentCapabilities *struct {
				LoadSession bool `json:"loadSession"`
			} `json:"agentCapabilities"`
		}
		if json.Unmarshal(m.Result, &p) == nil && p.AgentCapabilities != nil {
			r.resumes = p.AgentCapabilities.LoadSession
		}
	}
	r.mu.Unlock()
	s.writeMu.Unlock()
	if ended {
		s.endUnattended()
	}
}

// refuseAsks answers requests of the agent as a client that declines.
func (s *Session) refuseAsks(asks []ask) {
	s.re.in.Lock()
	defer s.re.in.Unlock()
	for _, a := range asks {
		var m *acp.Msg
		switch a.method {
		case "session/request_permission":
			m = acp.Response(a.id, map[string]any{"outcome": map[string]string{"outcome": "cancelled"}})
		case "elicitation/create":
			m = acp.Response(a.id, map[string]string{"action": "cancel"})
		default:
			m = acp.ErrorResponse(a.id, acp.CodeInternal, "the client is not connected")
		}
		s.toAgent(acp.Encode(m))
	}
}

// cancelOffline stops the turn of a client that stayed away: running tools
// and open approvals fail, then the agent is told to stop.
func (s *Session) cancelOffline() {
	r := s.re
	s.writeMu.Lock() // no client attaches and nothing is sent meanwhile
	s.mu.Lock()
	skip := s.conn != nil || s.closed || s.exited ||
		time.Since(s.detachedAt) < s.gw.cfg.OfflineCancelDuration() // it was back meanwhile
	s.mu.Unlock()
	if skip {
		s.writeMu.Unlock()
		return
	}
	var asks []ask
	drop := map[uint64]bool{}
	sessions := map[string]bool{}
	r.mu.Lock()
	r.away = true
	for _, a := range r.asks {
		asks = append(asks, a)
		drop[a.seq] = true
	}
	r.asks = map[string]ask{}
	for _, id := range r.prompts {
		sessions[id] = true
	}
	running := len(r.prompts) > 0
	r.cancelled = running
	r.mu.Unlock()
	calls := s.mcp.void(drop)
	// A client that missed these must not see them when it comes back: it
	// would run a tool whose failure the agent already knows.
	s.spool.Drop(drop)
	s.writeMu.Unlock()

	log.Printf("session %s: client away too long: cancelling (%d turns, %d tools, %d approvals)", s.id, len(sessions), len(calls), len(asks))
	if running {
		// Counts from now, even if the agent no longer reads its input.
		time.AfterFunc(cancelGrace, s.killStuck)
	}
	for _, call := range calls {
		_ = s.bridge.Answer(mcpFailure(call, connectionLost))
	}
	s.refuseAsks(asks)
	r.in.Lock()
	for id := range sessions {
		s.toAgent(acp.Encode(acp.Notification("session/cancel", map[string]string{"sessionId": id})))
	}
	r.in.Unlock()
	s.endUnattended()
}

// killStuck ends an agent whose cancelled turn did not end.
func (s *Session) killStuck() {
	s.re.mu.Lock()
	stuck := s.re.cancelled && len(s.re.prompts) > 0
	s.re.mu.Unlock()
	if stuck {
		log.Printf("session %s: %s ignored the cancel: stopping it", s.id, s.agent)
		s.cancelProcess()
	}
}

// endUnattended stops an agent that has nothing left to do for a client that
// is away, which frees the account, if the conversation can be loaded again.
func (s *Session) endUnattended() {
	r := s.re
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	skip := s.conn != nil || s.closed || s.exited
	s.mu.Unlock()
	r.mu.Lock()
	skip = skip || !r.away || r.ending || !r.resumes || len(r.prompts) > 0
	r.ending = r.ending || !skip
	r.mu.Unlock()
	if !skip {
		s.cancelProcess()
	}
}

// hold keeps what an ended session sent, without its process, account or
// files, for a client that was away. Shutdown follows.
func (s *Session) hold() {
	if s.re == nil {
		return
	}
	g := s.gw
	g.mu.Lock()
	defer g.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.held {
		return
	}
	s.held = true
	g.held[s.id] = s
	left := g.cfg.IdleDuration()
	if !s.detachedAt.IsZero() {
		left -= time.Since(s.detachedAt)
	}
	time.AfterFunc(max(left, time.Second), func() { g.drop(s) })
}

// drop forgets a held session.
func (g *Gateway) drop(s *Session) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held[s.id] == s {
		delete(g.held, s.id)
	}
}

// find returns the session id, running or held.
func (g *Gateway) find(id string) *Session {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.sessions[id]; s != nil {
		return s
	}
	return g.held[id]
}

// sendTail sends a client what an ended session still holds.
func (s *Session) sendTail(conn *websocket.Conn, after uint64) {
	replay, ok := s.spool.ReplaySince(after)
	if !ok {
		s.gw.drop(s)
		writeErrAndClose(conn, "gone", "the session ended and part of its output is gone")
		return
	}
	s.mu.Lock()
	w := s.resumedWelcome(true)
	s.mu.Unlock()
	s.writeLocked(conn, w)
	for _, raw := range replay {
		s.writeLocked(conn, raw)
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = conn.Close()
}

// resumedWelcome greets a returning client, with s.mu held. ended says that
// it gets the rest of the output and that nothing it sends reaches the agent.
func (s *Session) resumedWelcome(ended bool) []byte {
	w := proto.WelcomePayload{
		SessionID: s.id,
		Agent:     s.agent,
		Mode:      s.mode,
		ShadowCwd: s.view.Path(s.shadowDir),
		Resumed:   true,
		Ended:     ended,
	}
	if s.re != nil {
		w.Capabilities = []string{"acp", mcpCapability, "transcript_mirror", reattachOffer}
		w.LastClientSeq = s.re.last
		s.re.mu.Lock()
		w.Cancelled = s.re.cancelled
		s.re.mu.Unlock()
	}
	env, _ := proto.NewEnvelope(proto.FrameWelcome, 0, 0, "", w)
	raw, _ := json.Marshal(env)
	return raw
}

// replace ends the session a client starts another one for, so that its
// account and transcripts are free. It waits for that, for a while.
func (g *Gateway) replace(ctx context.Context, id, userID string) {
	old := g.find(id)
	if old == nil {
		return // it ended by itself
	}
	if old.userID != userID || old.keep != "" {
		log.Printf("session %s: user %s may not replace it", id, userID)
		return
	}
	log.Printf("session %s: replaced by its client", id)
	old.Shutdown(controlplane.ReleaseNormal)
	g.drop(old)
	select {
	case <-old.finished:
	case <-ctx.Done():
	case <-time.After(replaceWait):
		log.Printf("session %s: still ending", id)
	}
}
