package client

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
	"golang.org/x/term"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

const editorEnv = "SUB2AGENT_PREDICT_EDITOR"

// TestPredictHelperEditor is not a test: it is the remote PTY child of the
// e2e tests below, a line editor that draws like Claude Code does, with
// absolute cursor moves and the real cursor at the caret. With
// SUB2AGENT_PREDICT_EDITOR=upper it echoes letters uppercased.
func TestPredictHelperEditor(t *testing.T) {
	mode := os.Getenv(editorEnv)
	if mode == "" {
		t.Skip("helper process")
	}
	old, err := term.MakeRaw(0)
	if err == nil {
		defer term.Restore(0, old)
	}
	out := bufio.NewWriter(os.Stdout)
	in := bufio.NewReader(os.Stdin)
	row := 1
	var line []rune
	caret := func() int {
		c := 3
		for _, r := range line {
			w, _ := runeWidth(r)
			c += w
		}
		return c
	}
	prompt := func() {
		fmt.Fprintf(out, "\x1b[%d;1H> ", row)
	}
	fmt.Fprint(out, "\x1b[2J")
	prompt()
	out.Flush()
	for {
		r, _, err := in.ReadRune()
		if err != nil {
			os.Exit(0)
		}
		switch {
		case r == 0x04:
			os.Exit(0)
		case r == '\r' || r == 0x03:
			tag := "got:"
			if r == 0x03 {
				tag = "^C:"
			}
			fmt.Fprintf(out, "\x1b[%d;1H%s%s", row+1, tag, string(line))
			row, line = row+2, nil
			prompt()
		case r == 0x7f:
			if len(line) > 0 {
				line = line[:len(line)-1]
				fmt.Fprintf(out, "\x1b[?25l\x1b[%d;%dH\x1b[K\x1b[%d;%dH\x1b[?25h", row, caret(), row, caret())
			}
		case r == 0x1b: // CSI: skip to its final byte (bracketed paste markers)
			for {
				b, err := in.ReadByte()
				if err != nil || b >= 0x40 && b <= 0x7e && b != '[' {
					break
				}
			}
		case r >= 0x20:
			if mode == "upper" {
				r = unicode.ToUpper(r)
			}
			col := caret()
			line = append(line, r)
			fmt.Fprintf(out, "\x1b[?25l\x1b[%d;%dH%c\x1b[%d;%dH", row, col, r, row, caret())
			if mode == "split-redraw" && r == 'c' {
				// The ARM runner caught up to the displayed text before the
				// editor restored its cursor. Exercise that split explicitly.
				out.Flush()
				time.Sleep(100 * time.Millisecond)
			}
			fmt.Fprint(out, "\x1b[?25h")
		}
		out.Flush()
	}
}

// delayLine runs functions in order, each no sooner than d after it was queued.
type delayLine chan delayed

type delayed struct {
	at time.Time
	f  func()
}

func newDelayLine(d time.Duration) func(func()) {
	ch := make(delayLine, 4096)
	go func() {
		for it := range ch {
			time.Sleep(time.Until(it.at))
			it.f()
		}
	}()
	return func(f func()) { ch <- delayed{time.Now().Add(d), f} }
}

// screenWriter is the user's terminal: a VT model of every byte the client writes.
type screenWriter struct {
	mu  sync.Mutex
	scr *vtScreen
}

func (w *screenWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.scr.feed(b)
	return len(b), nil
}

type snapshot struct {
	rows    []string
	cy, cx  int
	pen     string
	visible bool
}

func snap(mu *sync.Mutex, s *vtScreen) snapshot {
	mu.Lock()
	defer mu.Unlock()
	sn := snapshot{cy: s.cy, cx: s.cx, pen: s.pen.sgr(), visible: s.cursorVisible}
	for r := 0; r < 8; r++ {
		sn.rows = append(sn.rows, strings.TrimRight(rowText(s, r), " "))
	}
	return sn
}

func (a snapshot) equal(b snapshot) bool {
	return fmt.Sprint(a) == fmt.Sprint(b)
}

type predictRig struct {
	t      *testing.T
	stdin  *os.File
	term   *screenWriter
	srvMu  sync.Mutex
	srvScr *vtScreen // what the server sent, in order
	done   chan struct{}
}

// startPredictRig runs a real client against a loopback WSS server that
// holds each frame for oneWay in both directions and drives a child editor.
func startPredictRig(t *testing.T, editorMode string, oneWay time.Duration) *predictRig {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	rig := &predictRig{t: t, term: &screenWriter{scr: newVTScreen(120, 40)},
		srvScr: newVTScreen(120, 40), done: make(chan struct{})}

	up := websocket.Upgrader{}
	stopSrv := make(chan struct{})
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil { // hello
			return
		}
		welcome, _ := proto.NewEnvelope(proto.FrameWelcome, 1, 0, "", proto.WelcomePayload{SessionID: "s1", Agent: "claude", Mode: "pty"})
		_ = c.WriteJSON(welcome)

		cmd := exec.Command(os.Args[0], "-test.run=^TestPredictHelperEditor$")
		cmd.Env = append(os.Environ(), editorEnv+"="+editorMode)
		ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 120, Rows: 40})
		var editorIn io.Writer
		var editorOut io.Reader
		switch {
		case errors.Is(err, pty.ErrUnsupported):
			// The stand-in already speaks raw bytes and emits its own VT
			// sequences, so real process pipes also work on Windows.
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Errorf("editor stdin: %v", err)
				return
			}
			defer stdin.Close()
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Errorf("editor stdout: %v", err)
				return
			}
			defer stdout.Close()
			if err := cmd.Start(); err != nil {
				t.Errorf("start editor: %v", err)
				return
			}
			editorIn, editorOut = stdin, stdout
		case err != nil:
			t.Errorf("pty: %v", err)
			return
		default:
			defer ptmx.Close()
			editorIn, editorOut = ptmx, ptmx
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

		toPTY := newDelayLine(oneWay)
		toClient := newDelayLine(oneWay)
		var seq uint64 = 1
		send := func(typ proto.FrameType, payload any) {
			seq++
			env, _ := proto.NewEnvelope(typ, seq, 0, "", payload)
			_ = c.WriteJSON(env)
		}
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := editorOut.Read(buf)
				if n > 0 {
					data := append([]byte(nil), buf[:n]...)
					toClient(func() {
						rig.srvMu.Lock()
						rig.srvScr.feed(data)
						rig.srvMu.Unlock()
						send(proto.FramePTYOut, map[string]string{"data_b64": base64.StdEncoding.EncodeToString(data)})
					})
				}
				if err != nil {
					return
				}
			}
		}()
		go func() {
			<-stopSrv
			toClient(func() { send(proto.FrameClose, map[string]int{"exit_code": 0}) })
		}()
		for {
			_, raw, err := c.ReadMessage()
			if err != nil {
				return
			}
			var env proto.Envelope
			if json.Unmarshal(raw, &env) != nil || env.Type != proto.FramePTYIn {
				continue
			}
			var p struct {
				DataB64 string `json:"data_b64"`
			}
			_ = json.Unmarshal(env.Payload, &p)
			data, _ := base64.StdEncoding.DecodeString(p.DataB64)
			toPTY(func() { _, _ = editorIn.Write(data) })
		}
	}))
	t.Cleanup(ts.Close)

	saved := websocket.DefaultDialer
	websocket.DefaultDialer = &websocket.Dialer{TLSClientConfig: ts.Client().Transport.(*http.Transport).TLSClientConfig}
	t.Cleanup(func() { websocket.DefaultDialer = saved })

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rig.stdin = inW
	cfg := config.DefaultClient()
	cfg.Server = "wss" + strings.TrimPrefix(ts.URL, "https")
	cfg.Token = "sub_k_test" // Run refuses an unconfigured client
	cfg.Terminal.Predict = config.PredictAdaptive
	go func() {
		defer close(rig.done)
		_, err := Run(context.Background(), cfg, RunOptions{Agent: "claude", Cwd: t.TempDir(), In: inR, Out: rig.term, Notices: &strings.Builder{}})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	t.Cleanup(func() {
		close(stopSrv)
		select {
		case <-rig.done:
		case <-time.After(10 * time.Second):
			t.Error("client did not exit")
		}
		inW.Close()
		inR.Close()
	})
	rig.waitRow(0, ">")
	return rig
}

func (r *predictRig) terminal() snapshot { return snap(&r.term.mu, r.term.scr) }
func (r *predictRig) server() snapshot   { return snap(&r.srvMu, r.srvScr) }

func (r *predictRig) typeKeys(s string) time.Time {
	r.t.Helper()
	at := time.Now()
	if _, err := r.stdin.WriteString(s); err != nil {
		r.t.Fatal(err)
	}
	return at
}

func (r *predictRig) waitRow(row int, want string) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if r.terminal().rows[row] == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("row %d never became %q: terminal %q", row, want, r.terminal().rows)
}

// converge also waits for the editor to show its cursor again after a redraw.
func (r *predictRig) converge() snapshot {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		a, b := r.terminal(), r.server()
		if a.visible && a.equal(b) {
			return a
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("terminal never matched server:\nterminal %+v\nserver   %+v", r.terminal(), r.server())
	return snapshot{}
}

// unchangedFor asserts nothing is drawn for a key while its echo is in flight.
func (r *predictRig) unchangedFor(before snapshot, d time.Duration, what string) {
	r.t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if now := r.terminal(); !now.equal(before) {
			r.t.Fatalf("%s was predicted: before %+v now %+v", what, before, now)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

const e2eOneWay = 150 * time.Millisecond // 300 ms round trip

func TestPredictE2ETypedCharsAppearBeforeEcho(t *testing.T) {
	rig := startPredictRig(t, "split-redraw", e2eOneWay)
	rig.typeKeys("1") // first epoch: tentative until this echo confirms it
	rig.waitRow(0, "> 1")
	rig.converge()

	at := rig.typeKeys("abc")
	rig.waitRow(0, "> 1abc")
	shown := time.Since(at)
	if shown >= 2*e2eOneWay {
		t.Fatalf("prediction took %v, no faster than the %v echo", shown, 2*e2eOneWay)
	}
	if got := rig.server().rows[0]; got != "> 1" {
		t.Fatalf("server already echoed (%q): the test proves nothing", got)
	}
	if tc := rig.terminal(); tc.cx != 6 || tc.cy != 0 {
		t.Fatalf("predicted cursor %d,%d", tc.cy, tc.cx)
	}
	t.Logf("predicted echo after %v, server round trip %v", shown, 2*e2eOneWay)
	final := rig.converge()
	if final.rows[0] != "> 1abc" {
		t.Fatalf("final %q", final.rows[0])
	}

	// Backspace is predicted too.
	at = rig.typeKeys("\x7f")
	rig.waitRow(0, "> 1ab")
	if d := time.Since(at); d >= 2*e2eOneWay {
		t.Fatalf("backspace prediction took %v", d)
	}
	rig.converge()
}

func TestPredictE2EMispredictionEndsOnServerScreen(t *testing.T) {
	rig := startPredictRig(t, "upper", e2eOneWay)
	rig.typeKeys("1")
	rig.waitRow(0, "> 1")
	rig.converge()

	rig.typeKeys("ab")
	rig.waitRow(0, "> 1ab") // predicted lowercase ...
	final := rig.converge() // ... the server's uppercase wins
	if final.rows[0] != "> 1AB" {
		t.Fatalf("final %q", final.rows[0])
	}
	rig.typeKeys("xy\x7fz")
	rig.waitServerRow(0, "> 1ABXZ")
	final = rig.converge()
	time.Sleep(3 * e2eOneWay) // and nothing stale is left once the timers have run
	if now := rig.converge(); !now.equal(final) {
		t.Fatalf("changed after convergence: %+v then %+v", final, now)
	}
}

func (r *predictRig) waitServerRow(row int, want string) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if r.server().rows[row] == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.t.Fatalf("server row %d never became %q: %q", row, want, r.server().rows)
}

func TestPredictE2ENeverPredictsEnterCtrlOrPaste(t *testing.T) {
	rig := startPredictRig(t, "plain", e2eOneWay)
	rig.typeKeys("1")
	rig.waitRow(0, "> 1")
	rig.converge()

	for _, k := range []struct {
		what, key, row0 string
		after           int // row the key's echo lands on, relative to the caret's
		afterText       string
	}{
		{"Enter", "\r", "> 1k", 1, "got:1k"},
		{"Ctrl-C", "\x03", "> k", 1, "^C:k"},
		{"paste", "\x1b[200~zz\x1b[201~", "> k", 0, "> kzz"},
		{"arrow key", "\x1b[D", "> kzzk", 0, ""},
	} {
		// Confirm an epoch so that a prediction would be shown at once.
		rig.typeKeys("k")
		before := rig.server()
		row := before.cy
		rig.waitServerRow(row, k.row0)
		before = rig.converge()
		rig.typeKeys(k.key)
		rig.unchangedFor(before, e2eOneWay, k.what)
		if k.afterText != "" {
			rig.waitServerRow(row+k.after, k.afterText)
		} else {
			time.Sleep(2 * e2eOneWay)
		}
		rig.converge()
	}
}
