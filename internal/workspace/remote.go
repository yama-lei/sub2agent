package workspace

// What an external agent may do with a user's sessions over the public MCP
// endpoint (dev-docs/spec.md §13.20): read, talk, stop and answer single
// questions. The permission mode, files, git and the terminal are not here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"
)

// Refusal is the text of an error that the user may read; "" for others.
func Refusal(err error) string {
	var u userError
	if errors.As(err, &u) {
		return u.msg
	}
	return ""
}

// Message is one readable piece of a conversation.
type Message struct {
	Seq  uint64 `json:"seq"`
	Time int64  `json:"-"`
	Role string `json:"role"` // "user", "agent", "tool" or "note"
	Text string `json:"text"`
	// Source says who wrote a user message, when not the user.
	Source string `json:"source,omitempty"`
}

// Question is a permission question that waits for an answer.
type Question struct {
	ID      string           `json:"id"`
	Title   string           `json:"title"`
	Input   string           `json:"input,omitempty"`
	Options []QuestionOption `json:"options"`
}

// QuestionOption is one answer. Only the once kinds can be chosen remotely.
type QuestionOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Reading is a part of a conversation. Next is the cursor to go on from.
type Reading struct {
	Session   Workspace  `json:"-"`
	Messages  []Message  `json:"messages"`
	Next      uint64     `json:"next"`
	More      bool       `json:"more"`
	Skipped   bool       `json:"skipped,omitempty"`
	Questions []Question `json:"questions,omitempty"`
}

const (
	readMessages  = 40
	readChars     = 24000
	readPerText   = 6000
	readQuestion  = 4000
	remoteSource  = "via "
	maxRemoteWait = 2 * time.Minute
)

// AgentsFor names the agents the user may start a session with.
func (m *Manager) AgentsFor(ctx context.Context, userID string) ([]string, error) {
	p, err := m.store.PrincipalFor(ctx, userID)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, a := range m.gateway.ACPAgents() {
		if len(p.AllowedAgents) == 0 || slices.Contains(p.AllowedAgents, a) {
			out = append(out, a)
		}
	}
	return out, nil
}

// StartRemote makes a session that asks before each action, with a first
// message from an external agent.
func (m *Manager) StartRemote(ctx context.Context, userID, from string, p NewParams) (Workspace, error) {
	if err := checkPrompt(p.Prompt, nil); err != nil {
		return Workspace{}, err
	}
	p.PermissionMode, p.EnvironmentID, p.source = PermissionAsk, "", remoteSource+from
	return m.Create(ctx, userID, p)
}

// SendRemote sends a message from an external agent. The answer says
// whether it waits behind a running turn.
func (m *Manager) SendRemote(_ context.Context, userID, id, from, text string) (queued bool, err error) {
	l, err := m.get(userID, id)
	if err != nil {
		return false, err
	}
	if err := checkPrompt(text, nil); err != nil {
		return false, err
	}
	if l.snapshot().Archived {
		return false, refuse("this session is archived; the user can unarchive it in the portal")
	}
	if l.queueFull() {
		return false, refuse("too many messages are waiting")
	}
	return l.enqueue(prompt{text: text, source: remoteSource + from}), nil
}

// CancelRemote stops the turn and drops waiting messages.
func (m *Manager) CancelRemote(_ context.Context, userID, id string) error {
	l, err := m.get(userID, id)
	if err != nil {
		return err
	}
	l.Cancel()
	return nil
}

// AnswerRemote answers one question with an option that holds once.
func (m *Manager) AnswerRemote(_ context.Context, userID, id, question, option string) error {
	l, err := m.get(userID, id)
	if err != nil {
		return err
	}
	for _, q := range l.questions(l.log.after(0)) {
		if q.ID != question {
			continue
		}
		for _, o := range q.Options {
			if o.ID == option && o.Kind != "allow_once" && o.Kind != "reject_once" {
				return refuse("only the user can choose %q: it holds for more than this one action", o.Name)
			}
		}
	}
	return l.Answer(question, option)
}

// DiffRemote is the session's changes against its base branch.
func (m *Manager) DiffRemote(ctx context.Context, userID, id string) (Diff, error) {
	l, err := m.get(userID, id)
	if err != nil {
		return Diff{}, err
	}
	return l.Diff(ctx)
}

// ReadRemote reads a conversation: what came after the cursor, or the
// latest part for cursor 0. With wait it first waits, at most that long,
// for the session to stop working or to ask something.
func (m *Manager) ReadRemote(ctx context.Context, userID, id string, after uint64, wait time.Duration) (Reading, error) {
	l, err := m.get(userID, id)
	if err != nil {
		return Reading{}, err
	}
	if wait > 0 {
		if err := l.settle(ctx, min(wait, maxRemoteWait)); err != nil {
			return Reading{}, err
		}
	}
	events := l.log.after(0)
	r := page(fold(events, after), events, after)
	r.Session = l.snapshot().view()
	r.Questions = l.questions(events)
	return r, nil
}

// settle waits until no turn runs or a question is open.
func (l *live) settle(ctx context.Context, limit time.Duration) error {
	news, stop := l.log.subscribe()
	defer stop()
	end := time.NewTimer(limit)
	defer end.Stop()
	// The end of a turn's work is not an event itself.
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		l.mu.Lock()
		settled := !l.busy || len(l.pending) > 0
		l.mu.Unlock()
		if settled {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-end.C:
			return nil
		case <-tick.C:
		case _, open := <-news:
			if !open {
				return nil
			}
		}
	}
}

// questions reads the open questions back from the timeline.
func (l *live) questions(events []Event) []Question {
	l.mu.Lock()
	open := make(map[string]bool, len(l.pending))
	for id := range l.pending {
		open[id] = true
	}
	l.mu.Unlock()
	if len(open) == 0 {
		return nil
	}
	var out []Question
	for _, e := range events {
		if e.Type != "permission" {
			continue
		}
		var d struct {
			RequestID string `json:"request_id"`
			ToolCall  struct {
				Title    string          `json:"title"`
				RawInput json.RawMessage `json:"rawInput"`
			} `json:"toolCall"`
			Options []struct {
				OptionID string `json:"optionId"`
				Name     string `json:"name"`
				Kind     string `json:"kind"`
			} `json:"options"`
		}
		if json.Unmarshal(e.Data, &d) != nil || !open[d.RequestID] {
			continue
		}
		q := Question{ID: d.RequestID, Title: clip(d.ToolCall.Title, 500)}
		if len(d.ToolCall.RawInput) > 0 && string(d.ToolCall.RawInput) != "null" {
			q.Input = clip(string(d.ToolCall.RawInput), readQuestion)
		}
		for _, o := range d.Options {
			q.Options = append(q.Options, QuestionOption{ID: o.OptionID, Name: o.Name, Kind: o.Kind})
		}
		out = append(out, q)
	}
	return out
}

// fold turns the timeline after a cursor into messages: chunks are joined,
// thoughts are left out and each tool call is one line. Older events only
// give tool calls their names.
func fold(events []Event, after uint64) []Message {
	var out []Message
	tools := map[string]int{}
	titles, statuses := map[string]string{}, map[string]string{}
	open := -1 // the agent message that chunks still belong to
	add := func(e Event, role, text, source string) int {
		out = append(out, Message{Seq: e.Seq, Time: e.Time, Role: role, Text: text, Source: source})
		return len(out) - 1
	}
	for _, e := range events {
		old := e.Seq <= after
		switch e.Type {
		case "user":
			open = -1
			var d struct {
				Text   string `json:"text"`
				Source string `json:"source"`
			}
			if old || json.Unmarshal(e.Data, &d) != nil {
				continue
			}
			if d.Source == "user" {
				d.Source = ""
			}
			add(e, "user", d.Text, d.Source)
		case "acp":
			var d struct {
				Kind       string          `json:"sessionUpdate"`
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"toolCallId"`
				Title      string          `json:"title"`
				Status     string          `json:"status"`
			}
			if json.Unmarshal(e.Data, &d) != nil {
				continue
			}
			switch d.Kind {
			case "agent_message_chunk":
				var c struct {
					Text string `json:"text"`
				}
				if old || json.Unmarshal(d.Content, &c) != nil || c.Text == "" {
					continue
				}
				if open < 0 {
					open = add(e, "agent", "", "")
				}
				out[open].Text += c.Text
			case "tool_call", "tool_call_update":
				if d.Title != "" {
					titles[d.ToolCallID] = d.Title
				}
				if old {
					continue
				}
				i, ok := tools[d.ToolCallID]
				if !ok {
					// Updates that say nothing new about the call are noise.
					if d.Kind == "tool_call_update" && d.Status == "" {
						continue
					}
					open = -1
					i = add(e, "tool", "", "")
					tools[d.ToolCallID] = i
				}
				if d.Status != "" {
					statuses[d.ToolCallID] = d.Status
				} else if statuses[d.ToolCallID] == "" {
					statuses[d.ToolCallID] = "pending"
				}
				name := titles[d.ToolCallID]
				if name == "" {
					name = "tool call"
				}
				out[i].Text = "[" + statuses[d.ToolCallID] + "] " + name
			}
		case "turn_end":
			open = -1
			var d struct {
				StopReason string `json:"stop_reason"`
				Error      string `json:"error"`
			}
			if old || json.Unmarshal(e.Data, &d) != nil {
				continue
			}
			text := "turn ended: " + d.StopReason
			if d.Error != "" {
				text += ": " + d.Error
			}
			add(e, "note", text, "")
		}
	}
	for i := range out {
		out[i].Text = clip(out[i].Text, readPerText)
	}
	return out
}

// page keeps what fits in one answer: the latest messages for cursor 0,
// else the first ones after the cursor.
func page(all []Message, events []Event, after uint64) Reading {
	r := Reading{Messages: all, Next: after}
	if n := len(events); n > 0 {
		r.Next = max(after, events[n-1].Seq)
	}
	fits := func(list func(int) Message) int {
		size := 0
		for i := range all {
			if size += len(list(i).Text); i >= readMessages || (i > 0 && size > readChars) {
				return i
			}
		}
		return len(all)
	}
	if after == 0 {
		n := fits(func(i int) Message { return all[len(all)-1-i] })
		r.Skipped = n < len(all)
		r.Messages = all[len(all)-n:]
		return r
	}
	if n := fits(func(i int) Message { return all[i] }); n < len(all) {
		r.Messages, r.More, r.Next = all[:n], true, all[n].Seq-1
	}
	return r
}

// clip shortens a text, keeping its start and end.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head, tail := limit*2/3, len(s)-limit/3
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return fmt.Sprintf("%s\n… %d bytes left out …\n%s", s[:head], tail-head, s[tail:])
}
