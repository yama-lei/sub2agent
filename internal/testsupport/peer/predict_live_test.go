//go:build live

package peer

import (
	"context"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
)

// TestLivePredictionCutsKeyLatency types into a real Claude Code session on
// a real sub2agentd, once with prediction off and once on, and measures how
// long each key takes to show on the terminal.
//
//	SUB2AGENT_LIVE_SERVER=wss://... SUB2AGENT_LIVE_TOKEN=... go test -tags live -run TestLivePrediction -v ./internal/testsupport/peer/
//
// Without the variables it uses the local client config.toml.
func TestLivePredictionCutsKeyLatency(t *testing.T) {
	cfg, err := config.LoadClient(config.DefaultClientPath())
	if err != nil {
		t.Fatalf("client config: %v", err)
	}
	if v := os.Getenv("SUB2AGENT_LIVE_SERVER"); v != "" {
		cfg.Server = v
	}
	if v := os.Getenv("SUB2AGENT_LIVE_TOKEN"); v != "" {
		cfg.Token = v
	}
	if cfg.Token == "" {
		t.Skip("no SUB2AGENT_LIVE_TOKEN and no token in config.toml")
	}
	off := liveKeyLatencies(t, cfg, config.PredictNever)
	on := liveKeyLatencies(t, cfg, config.PredictAdaptive)
	t.Logf("prediction off: p50 %v p90 %v  %v", pct(off, 50), pct(off, 90), off)
	t.Logf("prediction on:  p50 %v p90 %v  %v", pct(on, 50), pct(on, 90), on)
	if pct(on, 50) >= pct(off, 50) {
		t.Fatalf("prediction did not cut median key latency: on %v off %v", pct(on, 50), pct(off, 50))
	}
}

func pct(d []time.Duration, p int) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[(len(s)-1)*p/100]
}

func liveKeyLatencies(t *testing.T, cfg config.ClientConfig, mode string) []time.Duration {
	cfg.Terminal.Predict = mode
	term := &screenWriter{scr: newVTScreen(120, 40)}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inW.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := Run(context.Background(), cfg, RunOptions{Agent: "claude", Cwd: t.TempDir(), In: inR, Out: term, Notices: &strings.Builder{}})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	state := func() (int, int, bool, string) {
		term.mu.Lock()
		defer term.mu.Unlock()
		s := term.scr
		row := ""
		if s.certain {
			row = rowText(s, s.cy)
		}
		return s.cy, s.cx, s.certain && s.cursorVisible, row
	}
	// Wait for the input box: the cursor parked and still for two seconds.
	deadline := time.Now().Add(60 * time.Second)
	var lastY, lastX int
	still := time.Now()
	for {
		if time.Now().After(deadline) {
			t.Fatalf("%s: Claude Code input never settled", mode)
		}
		y, x, ok, _ := state()
		if !ok || y != lastY || x != lastX {
			lastY, lastX, still = y, x, time.Now()
		} else if time.Since(still) > 2*time.Second {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	var lat []time.Duration
	for i, r := range "the quick brown fox" {
		y, x, _, _ := state()
		at := time.Now()
		_, _ = inW.WriteString(string(r))
		for {
			term.mu.Lock()
			c := term.scr.cell(y, x)
			term.mu.Unlock()
			if c.known && c.s == string(r) {
				break
			}
			if time.Since(at) > 10*time.Second {
				t.Fatalf("%s: key %d %q never shown", mode, i, r)
			}
			time.Sleep(time.Millisecond)
		}
		if i > 0 && r != ' ' { // the first key of an epoch is never shown early; a space is already "shown"
			lat = append(lat, time.Since(at))
		}
		// Let the echo land so every key starts from the server's screen.
		time.Sleep(1500 * time.Millisecond)
	}
	_, _ = inW.WriteString("\x15") // clear the line
	time.Sleep(time.Second)
	_, _ = inW.WriteString("\x03")
	time.Sleep(300 * time.Millisecond)
	_, _ = inW.WriteString("\x03")
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Logf("%s: session did not exit after Ctrl-C twice", mode)
	}
	return lat
}
