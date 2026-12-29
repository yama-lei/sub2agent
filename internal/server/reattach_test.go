package server_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/proto"
)

const reattachCap = "acp_reattach"

// An agent that reads its input while a turn runs. Each word of a prompt is a
// step; DIR/log records what reached it.
const steppingAgent = `#!/usr/bin/env python3
import json, os, subprocess, sys, threading, time
DIR = RECORD_DIR
answers, stop, lock = {}, threading.Event(), threading.Lock()
def send(**o):
    with lock:
        print(json.dumps(dict(o, jsonrpc="2.0")), flush=True)
def log(s):
    with open(os.path.join(DIR, "log"), "a") as f: f.write(s + "\n")
def say(s):
    send(method="session/update", params={"sessionId":"n1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":s}}})
def until(ok):
    while not ok() and not stop.is_set(): time.sleep(0.01)
def tool(name):
    p = subprocess.Popen([SERVER_BIN] + args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    def rpc(i, method, params):
        p.stdin.write(json.dumps({"jsonrpc":"2.0","id":i,"method":method,"params":params}) + "\n"); p.stdin.flush()
        return json.loads(p.stdout.readline())["result"]
    rpc(1, "initialize", {})
    r = rpc(2, "tools/call", {"name":name,"arguments":{}})
    p.stdin.close(); p.wait()
    return r["content"][0]["text"]
def turn(mid, words):
    for w in words:
        if stop.is_set() and w not in ("deaf", "late", "ask"): break
        if w == "late":
            while not stop.is_set(): time.sleep(0.01)
            r = tool("Read"); log("late " + r); continue
        if w == "gate": until(lambda: os.path.exists(os.path.join(DIR, "gate")))
        elif w == "hang": until(lambda: False)
        elif w == "deaf": time.sleep(600)
        elif w == "tool":
            r = tool("Read"); log("tool " + r); say("tool " + r)
        elif w == "ask":
            send(id="ask1", method="session/request_permission", params={"sessionId":"n1","toolCall":{"toolCallId":"t"},"options":[{"optionId":"yes","kind":"allow_once","name":"Yes"}]})
            while "ask1" not in answers: time.sleep(0.01)
            a = answers["ask1"]["outcome"]; log("answer " + a.get("optionId", a["outcome"]))
        else: say(w)
    send(id=mid, result={"stopReason": "cancelled" if stop.is_set() else "end_turn"})
for line in sys.stdin:
    m = json.loads(line)
    method, mid = m.get("method"), m.get("id")
    if method == "initialize":
        send(id=mid, result={"protocolVersion":1,"agentCapabilities":{"loadSession": LOADS}})
    elif method == "session/new":
        args = m["params"]["mcpServers"][0]["args"]
        send(id=mid, result={"sessionId":"n1"})
    elif method == "session/prompt":
        stop.clear()
        text = m["params"]["prompt"][0]["text"]
        log("prompt " + text)
        threading.Thread(target=turn, args=(mid, text.split()), daemon=True).start()
    elif method == "session/cancel":
        log("cancel"); stop.set()
    elif not method: answers[mid] = m.get("result")
`

// worker plays the client's worker: it numbers its frames and remembers the
// last one it got.
type worker struct {
	*rawConn
	srv          *testServer
	hello        proto.HelloPayload
	id           string
	sent, got    uint64
	acked        uint64
	seen         []string
	welcome      proto.WelcomePayload
	answersTools bool
	toolCalls    int
}

func reattachServer(t *testing.T, loads bool, mutate func(*config.ServerConfig)) (*testServer, proto.HelloPayload, string) {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	bin, err := os.Executable() // TestMain runs the tool shim
	if err != nil {
		t.Fatal(err)
	}
	py := "False"
	if loads {
		py = "True"
	}
	agent := filepath.Join(dir, "agent")
	script := strings.NewReplacer("RECORD_DIR", strconv.Quote(dir), "SERVER_BIN", strconv.Quote(bin), "LOADS", py).Replace(steppingAgent)
	if err := os.WriteFile(agent, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"codex": agent, "claude": agent}, func(c *config.ServerConfig) {
		c.ACPBinaries = map[string]string{"claude": agent}
		if mutate != nil {
			mutate(c)
		}
	})
	h := validHello("claude", dir)
	h.Mode = proto.ModeACP
	h.EnvMeta = map[string]string{mcpLane: mcpVersion, reattachCap: "1"}
	h.Transcripts = &proto.TranscriptHello{}
	return srv, h, dir
}

func (w *worker) rpc(lane string, raw string) proto.Envelope {
	env, err := proto.NewEnvelope(proto.FrameACPMsg, w.sent+1, 0, lane, proto.ACPMsgPayload{JSONRPCRaw: json.RawMessage(raw)})
	if err != nil {
		w.t.Fatal(err)
	}
	w.sent++
	return env
}

func (w *worker) acp(raw string) {
	w.t.Helper()
	if err := w.c.WriteJSON(w.rpc("", raw)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *worker) prompt(id int, text string) {
	w.t.Helper()
	w.acp(`{"jsonrpc":"2.0","id":` + strconv.Itoa(id) + `,"method":"session/prompt","params":{"sessionId":"n1","prompt":[{"type":"text","text":"` + text + `"}]}}`)
}

func startWorker(t *testing.T, srv *testServer, h proto.HelloPayload) *worker {
	t.Helper()
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, h)
	w := &worker{rawConn: rc, srv: srv, hello: h, answersTools: true, welcome: welcomeOf(t, rc)}
	w.id = w.welcome.SessionID
	rc.send(proto.FrameSyncBundle, proto.SyncBundlePayload{})
	rc.send(proto.FrameMCPToolsSync, json.RawMessage(`{"mcpServers":[{"type":"acp","name":"remote","serverId":"`+serverID+`"}]}`))
	rc.waitFor(proto.FrameACPMsg, 5*time.Second)
	env, _ := proto.NewEnvelope(proto.FrameACPMsg, 0, 0, mcpLane, json.RawMessage(`{"jsonrpc_raw":{"jsonrpc":"2.0","id":1,"result":{"result":{"tools":[{"name":"Read","inputSchema":{"type":"object"}}]}}}}`))
	if err := rc.c.WriteJSON(env); err != nil {
		t.Fatal(err)
	}
	w.acp(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`)
	w.until(`"protocolVersion"`)
	w.acp(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"` + h.Cwd + `","mcpServers":[]}}`)
	w.until(`"sessionId":"n1"`)
	return w
}

// step reads one frame. Tool calls are answered as the worker would.
func (w *worker) step(timeout time.Duration) (proto.Envelope, error) {
	env, err := w.next(timeout)
	if err != nil {
		return env, err
	}
	if env.Seq > 0 {
		if env.Seq <= w.got {
			w.t.Fatalf("frame %d again after %d", env.Seq, w.got)
		}
		w.got = env.Seq
	}
	switch {
	case env.Type == proto.FrameAck:
		w.acked = env.Ack
	case env.ID == mcpLane && strings.Contains(string(env.Payload), "tools/call"):
		w.toolCalls++
		var p struct {
			RPC struct{ ID int } `json:"jsonrpc_raw"`
		}
		_ = json.Unmarshal(env.Payload, &p)
		if w.answersTools {
			w.answerTool(p.RPC.ID)
		}
	}
	w.seen = append(w.seen, string(env.Type)+" "+string(env.Payload))
	return env, nil
}

func (w *worker) answerTool(id int) {
	env := w.rpc(mcpLane, `{"jsonrpc":"2.0","id":`+strconv.Itoa(id)+`,"result":{"result":{"resultType":"complete","content":[{"type":"text","text":"ran"}]}}}`)
	if err := w.c.WriteJSON(env); err != nil {
		w.t.Fatal(err)
	}
}

// until reads on to a frame that contains text.
func (w *worker) until(text string) {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := w.step(time.Until(deadline)); err != nil {
			w.t.Fatalf("waiting for %s: %v; saw %q", text, err, w.seen)
		}
		if strings.Contains(w.seen[len(w.seen)-1], text) {
			return
		}
	}
	w.t.Fatalf("no %s; saw %q", text, w.seen)
}

func (w *worker) saw(text string) int {
	n := 0
	for _, s := range w.seen {
		if strings.Contains(s, text) {
			n++
		}
	}
	return n
}

// cut drops the connection without a word, as a network does.
func (w *worker) cut() {
	_ = w.c.UnderlyingConn().Close()
}

// back dials again and says which session it wants.
func (w *worker) back(proof string) *rawConn {
	w.t.Helper()
	rc := w.srv.dialRaw(w.t)
	h := validHello("claude", w.hello.Cwd)
	h.Mode = proto.ModeACP
	h.SessionID, h.Steal, h.LastServerSeq = w.id, true, w.got
	h.EnvMeta = map[string]string{reattachCap: proof}
	rc.send(proto.FrameHello, h)
	return rc
}

func (w *worker) reattach() {
	w.t.Helper()
	w.rawConn = w.back(serverID)
	w.welcome = proto.WelcomePayload{}
	if err := json.Unmarshal(w.waitFor(proto.FrameWelcome, 5*time.Second).Payload, &w.welcome); err != nil {
		w.t.Fatal(err)
	}
	if !w.welcome.Resumed || w.welcome.SessionID != w.id {
		w.t.Fatalf("not resumed: %+v", w.welcome)
	}
}

func logged(t *testing.T, dir, line string) int {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, "log"))
	n := 0
	for _, l := range strings.Split(string(raw), "\n") {
		if l == line {
			n++
		}
	}
	return n
}

func waitLogged(t *testing.T, dir, line string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); logged(t, dir, line) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			raw, _ := os.ReadFile(filepath.Join(dir, "log"))
			t.Fatalf("the agent never logged %q, only %q", line, raw)
		}
	}
}

func openGate(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "gate"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func offlineAfter(d string) func(*config.ServerConfig) {
	return func(c *config.ServerConfig) { c.OfflineCancel = d }
}

func TestReattachReplaysWhatTheWorkerMissed(t *testing.T) {
	srv, h, dir := reattachServer(t, true, nil)
	w := startWorker(t, srv, h)
	if !slices.Contains(w.welcome.Capabilities, reattachCap) {
		t.Fatalf("not offered: %v", w.welcome.Capabilities)
	}
	if w.welcome.OfflineCancelMS != 120_000 { // the default, 2m
		t.Fatalf("offline_cancel_ms = %d", w.welcome.OfflineCancelMS)
	}
	w.prompt(3, "before gate after tool done")
	w.until(`"before"`)
	w.cut()
	openGate(t, dir)
	time.Sleep(300 * time.Millisecond) // the agent goes on alone
	w.reattach()
	if w.welcome.LastClientSeq != 3 || w.welcome.Ended || w.welcome.Cancelled {
		t.Fatalf("welcome: %+v", w.welcome)
	}
	w.until(`"end_turn"`)
	if w.saw(`"after"`) != 1 || w.saw(`"tool ran"`) != 1 || w.toolCalls != 1 {
		t.Fatalf("saw %q", w.seen)
	}
	if n := logged(t, dir, "cancel"); n != 0 {
		t.Fatal("a short drop cancelled the turn")
	}
	w.prompt(4, "confirm")
	for w.acked < 5 {
		if _, err := w.step(5 * time.Second); err != nil {
			t.Fatalf("message 5 was never confirmed, only %d: %v", w.acked, err)
		}
	}
}

func TestReattachDropsAFrameSentTwice(t *testing.T) {
	srv, h, dir := reattachServer(t, true, nil)
	w := startWorker(t, srv, h)
	env := w.rpc("", `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"n1","prompt":[{"type":"text","text":"hello"}]}}`)
	if err := w.c.WriteJSON(env); err != nil {
		t.Fatal(err)
	}
	waitLogged(t, dir, "prompt hello")
	w.cut() // the worker never saw the confirmation
	w.reattach()
	if err := w.c.WriteJSON(env); err != nil {
		t.Fatal(err)
	}
	w.until(`"end_turn"`)
	w.prompt(4, "again")
	waitLogged(t, dir, "prompt again")
	if n := logged(t, dir, "prompt hello"); n != 1 {
		t.Fatalf("the prompt ran %d times", n)
	}
	// A hole in the numbers ends the connection.
	w.sent += 5
	w.prompt(5, "lost")
	for {
		if _, err := w.step(5 * time.Second); err != nil {
			break
		}
	}
	if logged(t, dir, "prompt lost") != 0 {
		t.Fatal("a message was taken although earlier ones are missing")
	}
}

func TestAnApprovalOutlivesAShortDrop(t *testing.T) {
	srv, h, dir := reattachServer(t, true, nil)
	w := startWorker(t, srv, h)
	w.prompt(3, "ask")
	w.until("request_permission")
	w.cut()
	w.reattach()
	yes := `{"jsonrpc":"2.0","id":"ask1","result":{"outcome":{"outcome":"selected","optionId":"yes"}}}`
	w.acp(yes)
	w.until(`"end_turn"`)
	if logged(t, dir, "answer yes") != 1 {
		t.Fatal("the approval was lost")
	}
}

func TestOnlyTheSameWorkerReattaches(t *testing.T) {
	srv, h, _ := reattachServer(t, true, nil)
	w := startWorker(t, srv, h)
	expectRejected(t, w.back(strings.Repeat("0", 32)), "gone")
	expectRejected(t, w.back("1"), "bad_request")
	_, key, err := srv.CP.CreateUser(t.Context(), "other", []string{"claude"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	mine := srv.Key
	srv.Key = key
	expectRejected(t, w.back(serverID), "auth")
	srv.Key = mine
	w.prompt(3, "alive")
	w.until(`"alive"`)
}

func TestReattachRefusesASessionWithAHole(t *testing.T) {
	srv, h, dir := reattachServer(t, true, func(c *config.ServerConfig) { c.SpoolBytes = 400 })
	w := startWorker(t, srv, h)
	w.prompt(3, "first gate a b c d e f g h")
	w.until(`"first"`)
	w.cut()
	openGate(t, dir)
	time.Sleep(500 * time.Millisecond)
	expectRejected(t, w.back(serverID), "gone")
	waitRow(t, srv, w.id, func(row controlplane.SessionRow) bool { return row.EndedAt != nil })
}

// A user reported turns that went on, or hung, with nobody connected.
func TestLongDropCancelsTheTurnAndKeepsItsOutput(t *testing.T) {
	srv, h, dir := reattachServer(t, true, offlineAfter("400ms"))
	w := startWorker(t, srv, h)
	w.prompt(3, "before gate offline tool hang")
	w.until(`"before"`)
	w.cut()
	openGate(t, dir)
	waitLogged(t, dir, "tool connection lost, outcome unknown: the tool may have run in part")
	waitLogged(t, dir, "cancel")
	// The conversation can be loaded again: nothing keeps the account.
	waitRow(t, srv, w.id, func(row controlplane.SessionRow) bool { return row.EndedAt != nil })
	if n := len(srv.GW.LiveSessions()); n != 0 {
		t.Fatalf("%d sessions still run", n)
	}
	w.reattach()
	if !w.welcome.Ended || !w.welcome.Cancelled || w.welcome.LastClientSeq != 3 {
		t.Fatalf("welcome: %+v", w.welcome)
	}
	w.until(`"process_exited"`)
	if w.saw(`"offline"`) != 1 || w.saw(`"stopReason":"cancelled"`) != 1 {
		t.Fatalf("saw %q", w.seen)
	}
	if w.toolCalls != 0 {
		t.Fatal("the worker was asked to run a tool the agent was told had failed")
	}
	if _, err := w.step(5 * time.Second); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("not closed cleanly: %v", err)
	}
}

func TestLongDropAnswersAnOpenApprovalAsCancelled(t *testing.T) {
	srv, h, dir := reattachServer(t, false, offlineAfter("300ms"))
	w := startWorker(t, srv, h)
	w.prompt(3, "ask")
	w.until("request_permission")
	w.cut()
	waitLogged(t, dir, "answer cancelled")
	// Without a history to load, the idle agent stays.
	w.reattach()
	if w.welcome.Ended || !w.welcome.Cancelled {
		t.Fatalf("welcome: %+v", w.welcome)
	}
	w.acp(`{"jsonrpc":"2.0","id":"ask1","result":{"outcome":{"outcome":"selected","optionId":"yes"}}}`)
	w.until(`"stopReason"`)
	w.prompt(4, "next")
	w.until(`"next"`)
	if logged(t, dir, "answer yes") != 0 {
		t.Fatal("a late approval counted")
	}
}

// What an agent starts after the cancel must not wait for a client either.
func TestNothingWaitsForAClientThatIsAway(t *testing.T) {
	srv, h, dir := reattachServer(t, false, offlineAfter("300ms"))
	w := startWorker(t, srv, h)
	w.prompt(3, "before late ask")
	w.until(`"before"`)
	w.cut()
	waitLogged(t, dir, "late the user's machine is not connected: the tool did not run")
	waitLogged(t, dir, "answer cancelled")
	w.reattach()
	w.until(`"stopReason"`)
	if w.toolCalls != 0 || w.saw("request_permission") != 0 {
		t.Fatalf("saw %q", w.seen)
	}
}

func TestLongDropStopsAnAgentThatIgnoresTheCancel(t *testing.T) {
	srv, h, dir := reattachServer(t, false, offlineAfter("300ms"))
	w := startWorker(t, srv, h)
	w.prompt(3, "before deaf")
	w.until(`"before"`)
	w.cut()
	waitLogged(t, dir, "cancel")
	waitRow(t, srv, w.id, func(row controlplane.SessionRow) bool { return row.EndedAt != nil })
}

func TestANewSessionReplacesTheOldOne(t *testing.T) {
	srv, h, dir := reattachServer(t, true, nil) // two at a time per account
	old := startWorker(t, srv, h)
	old.prompt(3, "hang")
	waitLogged(t, dir, "prompt hang")
	startWorker(t, srv, h)
	full := srv.dialRaw(t)
	full.send(proto.FrameHello, h)
	expectRejected(t, full, "quota")

	// Someone else's session is none of the caller's business.
	_, key, err := srv.CP.CreateUser(t.Context(), "other", []string{"claude"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	h.Replaces = old.id
	mine := srv.Key
	srv.Key = key
	stranger := srv.dialRaw(t)
	stranger.send(proto.FrameHello, h)
	expectRejected(t, stranger, "quota")
	srv.Key = mine

	fresh := startWorker(t, srv, h)
	fresh.prompt(3, "new")
	fresh.until(`"new"`)
	waitRow(t, srv, old.id, func(row controlplane.SessionRow) bool { return row.EndedAt != nil })
	expectRejected(t, old.back(serverID), "gone")
	h.Replaces = "../x"
	bad := srv.dialRaw(t)
	bad.send(proto.FrameHello, h)
	expectRejected(t, bad, "bad_request")
}
