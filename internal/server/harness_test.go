package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/server"
)

// testServer is a real Gateway on a loopback HTTP server, backed by a real
// SQLite control plane, with one user allowed to run the configured agents.
type testServer struct {
	URL    string // ws://.../v1/session
	Key    string
	UserID string
	CP     *controlplane.SQLiteProvider
	GW     *server.Gateway
	Config config.ServerConfig
}

func startTestServer(t *testing.T, binaries map[string]string, mutate func(*config.ServerConfig)) *testServer {
	t.Helper()
	tmp := t.TempDir()
	box, err := crypto.LoadOrCreateMasterKey("", filepath.Join(tmp, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	cp, err := controlplane.OpenSQLite(filepath.Join(tmp, "db.sqlite"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cp.Close() })
	ctx := context.Background()
	var agents []string
	for a := range binaries {
		agents = append(agents, a)
		if _, err := cp.AddAccount(ctx, controlplane.AddAccountParams{Agent: a, Name: a + "-1", MaxConcurrency: 2}); err != nil {
			t.Fatal(err)
		}
	}
	uid, key, err := cp.CreateUser(ctx, "tester", agents, 10.0)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServer()
	cfg.QuotaAfterUse = "off" // a test that wants it turns it on
	cfg.Sandbox.Engine = "none"
	cfg.DataDir = filepath.Join(tmp, "data") // never the developer's own
	for a, b := range binaries {
		cfg.Binaries[a] = b
	}
	if mutate != nil {
		mutate(&cfg)
	}
	gw, err := server.NewGateway(cfg, cp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)
	ts := httptest.NewServer(gw.Handler())
	t.Cleanup(ts.Close)
	return &testServer{
		URL:    "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/session",
		Key:    key,
		UserID: uid,
		CP:     cp,
		GW:     gw,
		Config: cfg,
	}
}

// rawConn is a protocol-level client used to send frames a real client never would.
type rawConn struct {
	t *testing.T
	c *websocket.Conn
}

func (s *testServer) dialRaw(t *testing.T) *rawConn {
	t.Helper()
	h := http.Header{}
	h.Set("Authorization", "Bearer "+s.Key)
	c, _, err := websocket.DefaultDialer.Dial(s.URL, h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &rawConn{t: t, c: c}
}

func (r *rawConn) send(typ proto.FrameType, payload any) {
	r.t.Helper()
	env, err := proto.NewEnvelope(typ, 0, 0, "", payload)
	if err != nil {
		r.t.Fatal(err)
	}
	b, _ := json.Marshal(env)
	if err := r.c.WriteMessage(websocket.TextMessage, b); err != nil {
		r.t.Fatalf("send %s: %v", typ, err)
	}
}

// next reads the next envelope, failing the test on timeout.
func (r *rawConn) next(timeout time.Duration) (proto.Envelope, error) {
	_ = r.c.SetReadDeadline(time.Now().Add(timeout))
	_, raw, err := r.c.ReadMessage()
	if err != nil {
		return proto.Envelope{}, err
	}
	var env proto.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		r.t.Fatalf("bad envelope %q: %v", raw, err)
	}
	return env, nil
}

// waitFor reads envelopes until one of type typ arrives.
func (r *rawConn) waitFor(typ proto.FrameType, timeout time.Duration) proto.Envelope {
	r.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			r.t.Fatalf("no %s frame within %s", typ, timeout)
		}
		env, err := r.next(left)
		if err != nil {
			r.t.Fatalf("waiting for %s: %v", typ, err)
		}
		if env.Type == typ {
			return env
		}
	}
}

func validHello(agent, cwd string) proto.HelloPayload {
	return proto.HelloPayload{Agent: agent, Mode: proto.ModePTY, Cols: 80, Rows: 24, Cwd: cwd, OS: "linux", Shell: "bash"}
}
