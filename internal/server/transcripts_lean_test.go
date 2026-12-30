package server_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	client "github.com/yama-lei/sub2agent/internal/testsupport/peer"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

const sidB = "1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f"

func gz(t *testing.T, b []byte) string {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write(b)
	_ = w.Close()
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

// archiveFirstLine makes a session holding {"n":1} in the archive.
func archiveFirstLine(t *testing.T, srv *testServer, cwd, key string) {
	t.Helper()
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(cwd, key))
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	collectSyncs(t, rc, nil)
}

// archived returns what a fresh machine resuming sid gets back.
func archived(t *testing.T, srv *testServer, cwd, key, sid string) string {
	t.Helper()
	rc := srv.dialRaw(t)
	h := syncHello(cwd, key)
	h.ResumeID = sid
	rc.send(proto.FrameHello, h)
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	return collectSyncs(t, rc, nil)[sid]
}

// The first session after `sub login` sent the project's whole local
// history (79 MB) before the CLI started, over a 3 Mbit/s link: the
// keepalive starved and the session was lost. A local session the archive
// has never seen is now uploaded only when it is the one being resumed.
func TestLocalOnlySessionsNotUploadedAtStart(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, `true`)}, nil)
	key := transcriptKey(t, srv, pw)
	now := time.Now().Unix()
	files := []proto.TranscriptFile{
		{SessionID: sidA, Size: 5 << 20, MTime: now},
		{SessionID: sidB, Size: 100, MTime: now},
	}

	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(tmp, key, files...))
	if w := welcomeOf(t, rc); len(w.Transcripts.Need)+len(w.Transcripts.Later) != 0 {
		t.Fatalf("asked for local-only sessions: need %+v later %+v", w.Transcripts.Need, w.Transcripts.Later)
	}
	rc.c.Close()

	rc = srv.dialRaw(t)
	h := syncHello(tmp, key, files...)
	h.ResumeID = sidB
	rc.send(proto.FrameHello, h)
	w := welcomeOf(t, rc)
	if len(w.Transcripts.Need) != 1 || w.Transcripts.Need[0].SessionID != sidB || len(w.Transcripts.Later) != 0 {
		t.Fatalf("resume target: need %+v later %+v", w.Transcripts.Need, w.Transcripts.Later)
	}
	if !w.Transcripts.Gzip {
		t.Fatal("server does not offer gzip uploads")
	}
}

// An archived session the client has more of starts from the archive's
// copy; the local tail follows while the CLI runs (gzipped), lands in the
// archive and in the mounted file.
func TestArchivedSessionTailUploadsAfterLaunch(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	runs := filepath.Join(tmp, "runs")
	seen := filepath.Join(tmp, "seen")
	fake := fakeClaude(t, tmp, `
echo x >> '`+runs+`'
if [ "$(wc -l < '`+runs+`')" -eq 1 ]; then echo '{"n":1}' >> "$proj/`+sidA+`.jsonl"; exit 0; fi
if [ -z "$sid" ]; then
  i=0; while [ $i -lt 50 ] && ! grep -q local2 "$proj/`+sidA+`.jsonl"; do sleep 0.1; i=$((i+1)); done
  cp "$proj/`+sidA+`.jsonl" '`+seen+`'
fi`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	key := transcriptKey(t, srv, pw)
	cwd := filepath.Join(tmp, "proj")
	archiveFirstLine(t, srv, cwd, key)

	local := []byte("{\"n\":1}\n{\"n\":\"local2\"}\n")
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(cwd, key, proto.TranscriptFile{SessionID: sidA, Size: int64(len(local)), MTime: time.Now().Unix()}))
	w := welcomeOf(t, rc)
	if len(w.Transcripts.Need) != 0 || len(w.Transcripts.Later) != 1 || w.Transcripts.Later[0].Offset != 8 {
		t.Fatalf("need %+v later %+v, want the tail later", w.Transcripts.Need, w.Transcripts.Later)
	}
	sendPrelude(rc, nil)
	rc.send(proto.FrameTranscriptUpload, proto.TranscriptUploadPayload{
		Agent: "claude", SessionID: sidA, Offset: 8, Final: true, SHA256: sha(local),
		Encoding: "gzip", DataB64: gz(t, local[8:]),
	})
	collectSyncs(t, rc, nil)
	if b, _ := os.ReadFile(seen); string(b) != string(local) {
		t.Fatalf("sandbox file %q, want %q", b, local)
	}
	if got := archived(t, srv, cwd, key, sidA); got != string(local) {
		t.Fatalf("archive %q, want %q", got, local)
	}
}

// A client gone before launch must not keep the account leased: two
// dropped starts would otherwise fill the account's two slots.
func TestClientLeavingBeforeLaunchReleasesLease(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, `true`)}, nil)
	key := transcriptKey(t, srv, pw)
	for i := 0; i < 3; i++ {
		rc := srv.dialRaw(t)
		h := syncHello(tmp, key, proto.TranscriptFile{SessionID: sidA, Size: 1 << 20, MTime: time.Now().Unix()})
		h.ResumeID = sidA
		rc.send(proto.FrameHello, h)
		if w := welcomeOf(t, rc); len(w.Transcripts.Need) != 1 {
			t.Fatalf("start %d: need %+v", i, w.Transcripts.Need)
		}
		sendPrelude(rc, nil)
		rc.c.Close()
		time.Sleep(200 * time.Millisecond)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		accts, err := srv.CP.ListAccounts(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, a := range accts {
			n += a.ActiveLeases
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d leases still held after the clients left", n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// `sub sync` uploads a project's local history the sessions did not.
func TestSubSyncUploadsLocalHistory(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, `true`)}, nil)
	key := transcriptKey(t, srv, pw)
	home := filepath.Join(tmp, "home")
	cwd := filepath.Join(tmp, "proj")
	dir := filepath.Join(home, ".claude", "projects", tools.ClaudeProjectKey(cwd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"user","message":{"role":"user","content":"fix the parser"},"cwd":"` + cwd + `"}` + "\n" +
		strings.Repeat(`{"type":"assistant","pad":"`+strings.Repeat("x", 1000)+`"}`+"\n", 6000) // ~6 MB: two chunks
	if err := os.WriteFile(filepath.Join(dir, sidB+".jsonl"), []byte(body+`{"half":`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := client.NewPusher(config.ClientConfig{Server: srv.URL, Token: srv.Key, Transcript: config.TranscriptConfig{Key: key}}, cwd)
	if err != nil {
		t.Fatal(err)
	}
	p.Home = home
	plan, err := p.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || plan[0].ID != sidB || plan[0].Title != "fix the parser" {
		t.Fatalf("plan %+v", plan)
	}
	if err := p.Push(context.Background(), plan[0], nil); err != nil {
		t.Fatal(err)
	}
	if again, err := p.Plan(context.Background()); err != nil || len(again) != 0 {
		t.Fatalf("after push: plan %+v err %v", again, err)
	}

	// A stale offset is refused with the archive's length.
	u := "http" + strings.TrimSuffix(strings.TrimPrefix(srv.URL, "ws"), "/v1/session") + proto.TranscriptsAppendPath
	raw, _ := json.Marshal(proto.TranscriptsAppendRequest{Key: key, Agent: "claude", Project: tools.ClaudeProjectKey(cwd),
		SessionID: sidB, Offset: 0, DataB64: base64.StdEncoding.EncodeToString([]byte("{\"dup\":1}\n"))})
	req, _ := http.NewRequest(http.MethodPost, u, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+srv.Key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("stale offset: status %d, want 409", resp.StatusCode)
	}

	// A machine with nothing resumes the whole session, complete lines only.
	hello := syncHello(cwd, key)
	hello.Transcripts.Project = tools.ClaudeProjectKey(cwd)
	rc := srv.dialRaw(t)
	hello.ResumeID = sidB
	rc.send(proto.FrameHello, hello)
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	if got := collectSyncs(t, rc, nil)[sidB]; got != body {
		t.Fatalf("archive holds %d bytes, want %d", len(got), len(body))
	}
}

// `sub --resume` of a conversation whose transcript was on this machine
// failed with "Resource not found" when `sub login` had never been run (or
// the password had changed since): the server asked for no upload without
// an archive. Resuming needs only the local file, which is then placed in
// this one sandbox and never archived.
func TestLocalSessionResumesWithoutArchive(t *testing.T) {
	stale := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	for _, tc := range []struct{ name, key, status string }{
		{"no key", "", proto.TranscriptsOff},
		{"stale key", stale, proto.TranscriptsKeyStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			seen := filepath.Join(tmp, "seen")
			srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, `
cp "$proj/$sid.jsonl" '`+seen+`'
echo '{"n":2}' >> "$proj/$sid.jsonl"`)}, nil)
			// The archive exists, under another key than the stale one.
			kek, _ := base64.StdEncoding.DecodeString(transcriptKey(t, srv, pw))
			if _, _, err := srv.CP.TranscriptDEK(context.Background(), srv.UserID, kek); err != nil {
				t.Fatal(err)
			}
			local := []byte("{\"n\":1}\n")
			now := time.Now().Unix()
			h := syncHello(tmp, tc.key,
				proto.TranscriptFile{SessionID: sidA, Size: int64(len(local)), MTime: now},
				proto.TranscriptFile{SessionID: sidB, Size: 100, MTime: now})
			h.ResumeID = sidA

			// An older client would not answer: it is not asked.
			rc := srv.dialRaw(t)
			rc.send(proto.FrameHello, h)
			if w := welcomeOf(t, rc); len(w.Transcripts.Need) != 0 {
				t.Fatalf("asked an older client: %+v", w.Transcripts.Need)
			}
			rc.c.Close()

			h.Transcripts.ResumeLocal = true
			rc = srv.dialRaw(t)
			rc.send(proto.FrameHello, h)
			w := welcomeOf(t, rc)
			if w.Transcripts.Status != tc.status || len(w.Transcripts.Later) != 0 ||
				len(w.Transcripts.Need) != 1 || w.Transcripts.Need[0].SessionID != sidA {
				t.Fatalf("welcome %+v, want only the resumed session", w.Transcripts)
			}
			sendPrelude(rc, &proto.TranscriptUploadPayload{
				Agent: "claude", SessionID: sidA, Final: true, SHA256: sha(local),
				Encoding: "gzip", DataB64: gz(t, local),
			})
			got := collectSyncs(t, rc, map[string]int64{sidA: int64(len(local))})
			if b, _ := os.ReadFile(seen); string(b) != string(local) {
				t.Fatalf("sandbox file %q, want %q", b, local)
			}
			if got[sidA] != "{\"n\":2}\n" {
				t.Fatalf("mirrored %q", got[sidA])
			}
			_ = filepath.WalkDir(tmp, func(p string, _ os.DirEntry, _ error) error {
				if strings.HasSuffix(p, ".enc") {
					t.Errorf("archived without a key: %s", p)
				}
				return nil
			})
		})
	}
}
