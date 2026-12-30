package workspace

// A live workspace: its turns, one at a time, and the questions its agent
// asks.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/acp"
	"github.com/yama-lei/sub2agent/internal/server"
)

type image struct {
	MimeType string `json:"mime_type"`
	Data     string `json:"data"`
}

type prompt struct {
	text   string
	images []image
	source string // "user", "autofix", "schedule", "via <external agent>"
	// prepareOnly clones and sets up without a turn.
	prepareOnly bool
}

type permission struct {
	agent   *agentProc
	id      json.RawMessage
	options []string
}

type live struct {
	m      *Manager
	userID string
	log    *eventLog
	ctx    context.Context // ends with the workspace
	cancel context.CancelFunc

	// setup serializes clone, setup and box creation.
	setup sync.Mutex

	mu         sync.Mutex
	ws         Workspace
	box        *box
	agent      *agentProc
	queue      []prompt
	busy       bool // a worker is running the queue
	turnCancel context.CancelFunc
	cancelled  bool
	pending    map[string]*permission
	nextAsk    int
	lastActive time.Time
	deleted    bool
	autoRounds int        // autofix turns since a person last spoke
	recheck    bool       // PR activity arrived during a turn
	feedbackMu sync.Mutex // one look at the pull request at a time
	wg         sync.WaitGroup
}

func (l *live) snapshot() Workspace {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ws
}

// update changes the record and stores it.
func (l *live) update(f func(*Workspace)) Workspace {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(&l.ws)
	l.ws.UpdatedAt = time.Now().Unix()
	if !l.deleted {
		if err := l.m.save(l.ws); err != nil {
			l.log.add("log", map[string]string{"stream": "agent", "text": "saving the workspace: " + err.Error() + "\n"})
		}
	}
	return l.ws
}

func (l *live) status(s, detail string) {
	changed := false
	l.update(func(w *Workspace) {
		changed = w.Status != s || w.StatusDetail != detail
		w.Status, w.StatusDetail = s, detail
	})
	if changed {
		l.log.add("status", map[string]string{"status": s, "detail": detail})
	}
}

// enqueue adds a prompt and starts the worker if none runs. It reports
// whether the prompt waits behind another turn.
func (l *live) enqueue(p prompt) (queued bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.deleted || l.ctx.Err() != nil {
		return false
	}
	l.queue = append(l.queue, p)
	if p.source == "user" {
		l.autoRounds = 0
	}
	l.lastActive = time.Now()
	if l.busy {
		return true
	}
	l.busy = true
	l.wg.Add(1)
	go l.work()
	return false
}

func (l *live) work() {
	defer l.wg.Done()
	for {
		l.mu.Lock()
		if len(l.queue) == 0 || l.ctx.Err() != nil {
			l.busy = false
			l.lastActive = time.Now()
			recheck := l.recheck && l.ctx.Err() == nil
			l.recheck = false
			l.mu.Unlock()
			if recheck {
				l.autofix(l.ctx)
			}
			return
		}
		p := l.queue[0]
		l.queue = l.queue[1:]
		ctx, cancel := context.WithCancel(l.ctx)
		l.turnCancel, l.cancelled = cancel, false
		l.mu.Unlock()
		l.turn(ctx, p)
		cancel()
	}
}

// turn runs one prompt, preparing the workspace and its agent first.
func (l *live) turn(ctx context.Context, p prompt) {
	if !p.prepareOnly {
		l.log.add("user", map[string]any{"text": p.text, "images": len(p.images), "source": p.source})
	}
	fail := func(err error) {
		msg := err.Error()
		l.mu.Lock()
		cancelled := l.cancelled
		l.mu.Unlock()
		if cancelled {
			l.log.add("turn_end", map[string]string{"stop_reason": "cancelled"})
			l.status(StatusStopped, "stopped")
			return
		}
		l.log.add("turn_end", map[string]string{"stop_reason": "error", "error": msg})
		l.status(StatusError, msg)
	}
	release, err := l.m.preparing.acquire(ctx, l.userID, l.m.maxRunning)
	if err != nil {
		fail(err)
		return
	}
	err = l.prepare(ctx)
	release()
	if err != nil {
		fail(err)
		return
	}
	if p.prepareOnly {
		l.status(StatusStopped, "ready")
		return
	}
	a, err := l.ensureAgent(ctx)
	if err != nil {
		fail(err)
		return
	}
	l.status(StatusRunning, "")
	started := time.Now()
	blocks := []any{}
	if p.text != "" {
		blocks = append(blocks, map[string]string{"type": "text", "text": p.text})
	}
	for _, i := range p.images {
		blocks = append(blocks, map[string]string{"type": "image", "mimeType": i.MimeType, "data": i.Data})
	}
	// The turn ends when the agent answers: a cancel asks it to, and the
	// stop button can still take the process away.
	res, err := a.call(l.ctx, "session/prompt", map[string]any{"sessionId": a.session, "prompt": blocks})
	l.dropPermissions(a)
	if err != nil {
		fail(err)
		return
	}
	var out struct {
		StopReason string `json:"stopReason"`
	}
	_ = json.Unmarshal(res, &out)
	l.log.add("turn_end", map[string]string{"stop_reason": out.StopReason})
	l.mu.Lock()
	l.lastActive = time.Now()
	l.mu.Unlock()
	l.status(StatusIdle, "")
	l.findPull(l.ctx)
	l.seeOwnComments(l.ctx, started)
}

// ensureAgent starts the agent process unless it runs.
func (l *live) ensureAgent(ctx context.Context) (*agentProc, error) {
	l.mu.Lock()
	a := l.agent
	l.mu.Unlock()
	if a != nil {
		select {
		case <-a.done:
		default:
			return a, nil
		}
	}
	if err := l.m.makeRoom(l.userID, l); err != nil {
		return nil, err
	}
	a, err := l.startAgent(ctx)
	// Idle agents keep their account slot. When none is free, give up the
	// longest idle one (its conversation is kept) and try once more.
	noAccount := server.NoFreeAccount(l.snapshot().Agent)
	if err != nil && strings.Contains(err.Error(), noAccount) && l.m.reclaim(l) {
		// The slot frees once the other agent's session has wound down.
		for tries := 0; tries < 20; tries++ {
			if a, err = l.startAgent(ctx); err == nil || !strings.Contains(err.Error(), noAccount) {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil {
		go a.stop()
		return nil, ctx.Err()
	}
	l.agent = a
	return a, nil
}

func (l *live) agentGone(a *agentProc) {
	l.dropPermissions(a)
	l.mu.Lock()
	idle := l.agent == a && !l.busy && !l.deleted
	if l.agent == a {
		l.agent = nil
	}
	l.mu.Unlock()
	if idle && l.ctx.Err() == nil {
		l.status(StatusStopped, "the agent process ended")
	}
}

// stopAgent ends the agent process of an idle workspace.
func (l *live) stopAgent(why string) {
	l.mu.Lock()
	var a *agentProc
	if !l.busy {
		a, l.agent = l.agent, nil
	}
	l.mu.Unlock()
	if a != nil {
		a.stop()
		l.status(StatusStopped, why)
	}
}

// Cancel stops the current turn and drops the queue.
func (l *live) Cancel() {
	l.mu.Lock()
	l.queue = nil
	a, cancel, busy := l.agent, l.turnCancel, l.busy
	l.cancelled = busy
	l.mu.Unlock()
	if !busy {
		return
	}
	// Clone and setup stop by their context; a turn by the agent's cancel.
	if cancel != nil {
		cancel()
	}
	if a != nil && a.session != "" {
		l.dropPermissions(a)
		_ = a.send(acp.Encode(acp.Notification("session/cancel", map[string]string{"sessionId": a.session})))
	}
}

// Stop ends the turn and the agent process.
func (l *live) Stop() {
	l.Cancel()
	l.mu.Lock()
	a := l.agent
	l.agent = nil
	l.mu.Unlock()
	if a != nil {
		a.stop()
	}
	l.status(StatusStopped, "stopped")
}

// shutdown releases everything a live workspace holds.
func (l *live) shutdown() {
	l.mu.Lock()
	l.queue = nil
	a := l.agent
	l.agent = nil
	l.mu.Unlock()
	l.cancel()
	if a != nil {
		a.stop()
	}
	l.wg.Wait()
	l.setup.Lock()
	l.mu.Lock()
	b := l.box
	l.box = nil
	l.mu.Unlock()
	l.setup.Unlock()
	if b != nil {
		b.close()
	}
	l.log.close()
}

// askPermission records the agent's question and waits for the user, or
// answers it when the workspace approves everything.
func (l *live) askPermission(a *agentProc, m *acp.Msg) {
	var p struct {
		ToolCall json.RawMessage `json:"toolCall"`
		Options  []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if len(m.ID) > 256 || len(m.Params) > maxPermissionBytes ||
		json.Unmarshal(m.Params, &p) != nil || len(p.Options) == 0 || len(p.Options) > 32 {
		_ = a.send(acp.Encode(acp.ErrorResponse(m.ID, acp.CodeInvalidParams, "invalid permission request")))
		return
	}
	if l.snapshot().PermissionMode == PermissionAuto {
		for _, kind := range []string{"allow_once", "allow_always"} {
			for _, o := range p.Options {
				if o.Kind == kind {
					_ = a.send(permissionAnswer(m.ID, o.OptionID))
					return
				}
			}
		}
	}
	l.mu.Lock()
	if len(l.pending) >= maxPending {
		l.mu.Unlock()
		_ = a.send(permissionAnswer(m.ID, ""))
		return
	}
	l.nextAsk++
	id := strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(l.nextAsk)
	perm := &permission{agent: a, id: m.ID}
	for _, o := range p.Options {
		perm.options = append(perm.options, o.OptionID)
	}
	l.pending[id] = perm
	l.mu.Unlock()
	l.log.add("permission", map[string]any{"request_id": id, "toolCall": p.ToolCall, "options": p.Options})
	l.status(StatusWaiting, "")
}

func permissionAnswer(id json.RawMessage, option string) []byte {
	outcome := map[string]string{"outcome": "cancelled"}
	if option != "" {
		outcome = map[string]string{"outcome": "selected", "optionId": option}
	}
	return acp.Encode(acp.Response(id, map[string]any{"outcome": outcome}))
}

// Answer resolves a permission question; option "" cancels it.
func (l *live) Answer(requestID, option string) error {
	l.mu.Lock()
	p := l.pending[requestID]
	if p != nil && option != "" && !slices.Contains(p.options, option) {
		l.mu.Unlock()
		return refuse("that is not one of the options")
	}
	delete(l.pending, requestID)
	left := len(l.pending)
	l.mu.Unlock()
	if p == nil {
		return refuse("that question is no longer open")
	}
	_ = p.agent.send(permissionAnswer(p.id, option))
	l.log.add("permission_resolved", map[string]string{"request_id": requestID, "option_id": option})
	if left == 0 {
		l.status(StatusRunning, "")
	}
	return nil
}

// dropPermissions cancels the questions of an agent that no longer waits.
func (l *live) dropPermissions(a *agentProc) {
	l.mu.Lock()
	var gone []string
	var answers [][]byte
	for id, p := range l.pending {
		if p.agent == a {
			gone = append(gone, id)
			delete(l.pending, id)
			answers = append(answers, permissionAnswer(p.id, ""))
		}
	}
	l.mu.Unlock()
	// Written without the lock: the agent may have stopped reading.
	for _, b := range answers {
		_ = a.send(b)
	}
	for _, id := range gone {
		l.log.add("permission_resolved", map[string]string{"request_id": id, "option_id": ""})
	}
}

// Configure changes a session option or mode of the running agent.
func (l *live) Configure(ctx context.Context, method string, params map[string]any) error {
	l.mu.Lock()
	a := l.agent
	l.mu.Unlock()
	if a == nil || a.session == "" {
		return refuse("the agent is not running; send a message first")
	}
	params["sessionId"] = a.session
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := a.call(ctx, method, params)
	if err != nil {
		return refuse("%v", err)
	}
	var out struct {
		ConfigOptions json.RawMessage `json:"configOptions"`
	}
	if json.Unmarshal(res, &out) == nil && out.ConfigOptions != nil {
		l.log.add("session", map[string]json.RawMessage{"configOptions": out.ConfigOptions})
	}
	return nil
}

const (
	maxPromptBytes = 200 << 10
	maxImages      = 8
	maxImageBytes  = 5 << 20

	maxQueued          = 20
	maxPending         = 32
	maxPermissionBytes = 256 << 10
)

func (l *live) queueFull() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.queue) >= maxQueued
}

func checkPrompt(text string, images []image) error {
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return refuse("write a message")
	}
	if len(text) > maxPromptBytes {
		return refuse("the message is too long")
	}
	if len(images) > maxImages {
		return refuse("at most %d images", maxImages)
	}
	for _, i := range images {
		if !slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, i.MimeType) {
			return refuse("images are PNG, JPEG, GIF or WebP")
		}
		b, err := base64.StdEncoding.DecodeString(i.Data)
		if err != nil || len(b) > maxImageBytes {
			return refuse("an image is not valid or larger than 5 MB")
		}
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " · ")
}
