package server

import (
	"context"
	"log"
	"sort"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

// SessionRecorder keeps the session history the portal shows
// (dev-docs/spec.md §3.8); controlplane's SQLiteProvider is one. A control
// plane without it still runs sessions.
type SessionRecorder interface {
	RecordSessionStart(ctx context.Context, in controlplane.SessionStart) error
	RecordSessionEnd(ctx context.Context, id, reason string, exitCode *int) error
}

func (g *Gateway) recordStart(s *Session, cwd string) {
	rec, ok := g.cp.(SessionRecorder)
	if !ok {
		return
	}
	accountID := ""
	if s.lease != nil {
		accountID = s.lease.AccountID
	}
	if err := rec.RecordSessionStart(context.Background(), controlplane.SessionStart{
		ID: s.id, UserID: s.userID, AccountID: accountID, Agent: s.agent, Model: s.model,
		Mode: string(s.mode), Cwd: cwd, StartedAt: s.startedAt,
	}); err != nil {
		log.Printf("session %s: recording its start: %v", s.id, err)
	}
}

// recordEnd notes why the session ended; Shutdown calls it once.
func (s *Session) recordEnd(reason controlplane.ReleaseReason, exited bool, exitCode int, note string) {
	rec, ok := s.gw.cp.(SessionRecorder)
	if !ok {
		return
	}
	why := note
	var code *int
	switch {
	case why != "":
	case exited:
		why, code = controlplane.EndExited, &exitCode
	case reason == controlplane.ReleaseNormal:
		why = controlplane.EndClosed
	default:
		why = controlplane.EndError
	}
	if exited && code == nil {
		code = &exitCode
	}
	if err := rec.RecordSessionEnd(context.Background(), s.id, why, code); err != nil {
		log.Printf("session %s: recording its end: %v", s.id, err)
	}
}

// LiveSession is what the portal sees of a running session.
type LiveSession struct {
	ID        string
	UserID    string
	AccountID string
	Agent     string
	Model     string
	Mode      string
	StartedAt time.Time
	Attached  bool // a client is connected now
}

// LiveSessions lists the sessions running in this process, newest first.
func (g *Gateway) LiveSessions() []LiveSession {
	g.mu.Lock()
	list := make([]*Session, 0, len(g.sessions))
	for _, s := range g.sessions {
		list = append(list, s)
	}
	g.mu.Unlock()
	out := make([]LiveSession, 0, len(list))
	for _, s := range list {
		s.mu.Lock()
		ls := LiveSession{ID: s.id, UserID: s.userID, Agent: s.agent, Model: s.model, Mode: string(s.mode),
			StartedAt: s.startedAt, Attached: s.conn != nil}
		closed := s.closed
		s.mu.Unlock()
		if closed {
			continue
		}
		if s.lease != nil {
			ls.AccountID = s.lease.AccountID
		}
		out = append(out, ls)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out
}

// TerminateSession stops a running session: the client is told why, the
// CLI is stopped and the account's lease released. reason is
// controlplane.EndTerminated (an admin), EndStopped (its own user, from the
// portal) or EndBudget. False: no such live session here.
func (g *Gateway) TerminateSession(id, reason string) bool {
	g.mu.Lock()
	s := g.sessions[id]
	g.mu.Unlock()
	if s == nil {
		return false
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.endNote = reason
	s.mu.Unlock()
	msg := "an admin ended this session"
	switch reason {
	case controlplane.EndStopped:
		msg = "you ended this session from the portal"
	case controlplane.EndBudget:
		msg = "your daily budget is used up; it starts again at 00:00 UTC, and the conversation can be resumed then"
	}
	s.sendControl(proto.FrameError, "", map[string]string{"code": "terminated", "message": msg})
	env, _ := proto.NewEnvelope(proto.FrameClose, 0, 0, "", map[string]any{"reason": "terminated", "exit_code": 1})
	s.emit(env)
	s.hold()
	s.Shutdown(controlplane.ReleaseNormal)
	return true
}

// Agents are the agents this server has a binary for, sorted.
func (g *Gateway) Agents() []string { return g.configuredAgents() }
