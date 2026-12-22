package server_test

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/server"
	client "github.com/yama-lei/sub2agent/internal/testsupport/peer"
)

const credRel = ".fakeagent/token.json"

type credRig struct {
	cp    *controlplane.SQLiteProvider
	wsURL string
	key   string
	acct  string
}

// newCredRig starts a gateway whose only account carries one credential
// file and whose CLI is the given shell script.
func newCredRig(t *testing.T, script string, ttl time.Duration, wrap ...func(*controlplane.SQLiteProvider) controlplane.Provider) *credRig {
	t.Helper()
	tmp := t.TempDir()
	cli := filepath.Join(tmp, "fake-agent.sh")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	box, err := crypto.LoadOrCreateMasterKey("", filepath.Join(tmp, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	cp, err := controlplane.OpenSQLite(filepath.Join(tmp, "db"), box)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cp.Close() })
	if ttl > 0 {
		cp.SetLeaseTTL(ttl)
	}
	ctx := context.Background()
	_, key, err := cp.CreateUser(ctx, "u", []string{"fakeagent"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := cp.AddAccount(ctx, controlplane.AddAccountParams{
		Agent: "fakeagent", Name: "a", MaxConcurrency: 1,
		Credentials: map[string][]byte{
			credRel:              []byte(`{"refresh":"r1"}`),
			".fakeagent/id.json": []byte(`{"id":"keep"}`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultServer()
	cfg.QuotaAfterUse = "off" // a test that wants it turns it on
	cfg.Sandbox.Engine = "none"
	cfg.Binaries["fakeagent"] = cli
	var prov controlplane.Provider = cp
	for _, w := range wrap {
		prov = w(cp)
	}
	gw, err := server.NewGateway(cfg, prov)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)
	ts := httptest.NewServer(gw.Handler())
	t.Cleanup(ts.Close)
	return &credRig{cp: cp, wsURL: "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/session", key: key, acct: acct}
}

func (r *credRig) run(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := config.DefaultClient()
	cfg.Server, cfg.Token = r.wsURL, r.key
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	var out bytes.Buffer
	code, err := client.Run(ctx, cfg, client.RunOptions{Agent: "fakeagent", Cwd: t.TempDir(), In: pr, Out: &out})
	if err != nil || code != 0 {
		t.Fatalf("run: code=%d err=%v out=%q", code, err, out.String())
	}
	return out.String()
}

// storedCreds leases the account again and returns what the next session
// would be seeded with.
func (r *credRig) storedCreds(t *testing.T) map[string][]byte {
	t.Helper()
	var l *controlplane.AccountLease
	var err error
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		// The session releases its lease (after writing back) once the CLI exits.
		if l, err = r.cp.AcquireLease(context.Background(), controlplane.LeaseRequest{Agent: "fakeagent"}); err == nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = r.cp.ReleaseLease(context.Background(), l.LeaseID, controlplane.ReleaseNormal)
	return l.Credentials
}

// TestRefreshedTokenSurvivesSession pins a real breakage: a CLI that rotated
// its OAuth refresh token wrote it only into the session's throwaway HOME,
// so the next session started from the revoked token.
func TestRefreshedTokenSurvivesSession(t *testing.T) {
	r := newCredRig(t, `printf '{"refresh":"r2"}' > "$HOME/`+credRel+`"; echo done`, 0)
	r.run(t)
	got := r.storedCreds(t)
	if string(got[credRel]) != `{"refresh":"r2"}` {
		t.Errorf("refreshed token lost: %q", got[credRel])
	}
	if string(got[".fakeagent/id.json"]) != `{"id":"keep"}` {
		t.Errorf("untouched credential file dropped: %q", got[".fakeagent/id.json"])
	}
}

// TestCredentialWriteBackIgnoresSymlinks: the CLI owns its HOME, so it can
// swap the credential (or its directory) for a symlink to a host file. The
// write-back must not follow it, or the host file lands in the account
// store and is handed to the next session.
func TestCredentialWriteBackIgnoresSymlinks(t *testing.T) {
	host := t.TempDir()
	if err := os.WriteFile(filepath.Join(host, "token.json"), []byte(`{"refresh":"HOST_SECRET"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"file": `ln -sf ` + filepath.Join(host, "token.json") + ` "$HOME/` + credRel + `"`,
		"dir":  `rm -rf "$HOME/.fakeagent" && ln -s ` + host + ` "$HOME/.fakeagent"`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newCredRig(t, script+"; echo done", 0)
			r.run(t)
			for k, v := range r.storedCreds(t) {
				if strings.Contains(string(v), "HOST_SECRET") {
					t.Errorf("host file written back as %s", k)
				}
			}
		})
	}
}

// TestTruncatedCredentialIsNotWrittenBack: a CLI killed mid-write leaves a
// half file; storing it would break the account for good.
func TestTruncatedCredentialIsNotWrittenBack(t *testing.T) {
	r := newCredRig(t, `printf '{"refresh":"r' > "$HOME/`+credRel+`"; echo done`, 0)
	r.run(t)
	if got := r.storedCreds(t)[credRel]; string(got) != `{"refresh":"r1"}` {
		t.Errorf("truncated credential stored: %q", got)
	}
}

// TestLongSessionKeepsItsLease pins a real breakage: nothing renewed the
// lease, so after its TTL the account counted as free while the session
// still ran, and a second session overran max_concurrency.
func TestLongSessionKeepsItsLease(t *testing.T) {
	r := newCredRig(t, `sleep 3; echo done`, 900*time.Millisecond)
	done := make(chan struct{})
	go func() { defer close(done); r.run(t) }()
	time.Sleep(2200 * time.Millisecond)
	l, err := r.cp.AcquireLease(context.Background(), controlplane.LeaseRequest{Agent: "fakeagent"})
	if err == nil {
		_ = r.cp.ReleaseLease(context.Background(), l.LeaseID, controlplane.ReleaseNormal)
		t.Error("account leased twice: the running session's lease expired")
	} else if !errors.Is(err, controlplane.ErrNoAccount) {
		t.Errorf("unexpected: %v", err)
	}
	<-done
}

// slowStart delays recording a session's start, which sits between the CLI
// starting and the client being attached.
type slowStart struct{ *controlplane.SQLiteProvider }

func (s slowStart) RecordSessionStart(ctx context.Context, in controlplane.SessionStart) error {
	time.Sleep(300 * time.Millisecond)
	return s.SQLiteProvider.RecordSessionStart(ctx, in)
}

// TestCLIExitingBeforeAttachStillReachesTheClient pins a flaky
// TestRefreshedTokenSurvivesSession: a CLI that exits before the gateway
// attaches the client shut the session down first, so the client lost a
// connection it never saw end, reconnected into "gone", and exited 1
// instead of with the CLI's code and output.
func TestCLIExitingBeforeAttachStillReachesTheClient(t *testing.T) {
	r := newCredRig(t, "echo quick-exit; exit 3", 0, func(p *controlplane.SQLiteProvider) controlplane.Provider { return slowStart{p} })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := config.DefaultClient()
	cfg.Server, cfg.Token = r.wsURL, r.key
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	var out bytes.Buffer
	code, err := client.Run(ctx, cfg, client.RunOptions{Agent: "fakeagent", Cwd: t.TempDir(), In: pr, Out: &out})
	if err != nil || code != 3 || !strings.Contains(out.String(), "quick-exit") {
		t.Fatalf("want exit 3 with the CLI's output, got code=%d err=%v out=%q", code, err, out.String())
	}
}
