package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/proto"
	client "github.com/yama-lei/sub2agent/internal/testsupport/peer"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

const (
	sidA    = "0b9c4f7e-1d2a-4c55-9a8e-3f1e2d3c4b5a"
	project = "-home-tester-proj"
	pw      = "correct horse battery"
)

// fakeClaude writes a fake claude that runs body with $proj set to its
// session directory (claude's projects/<encoded cwd>) and $sid to the
// --resume argument.
func fakeClaude(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "claude")
	script := `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do
  [ "$1" = "--resume" ] && sid="$2"
  shift
done
proj="$CLAUDE_CONFIG_DIR/projects/$(pwd -P | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$proj"
` + body + "\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// syncOn sets the test user's portal password and turns cloud sync on for
// their key with it, as a client does.
func syncOn(t *testing.T, srv *testServer) {
	t.Helper()
	setPassword(t, srv, pw)
	postSync(t, srv, srv.Key, pw, http.StatusOK)
}

func setPassword(t *testing.T, srv *testServer, pass string) {
	t.Helper()
	hash, err := password.Hash(pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.CP.SetPasswordHash(context.Background(), srv.UserID, hash, false); err != nil {
		t.Fatal(err)
	}
}

// postSync asks for cloud sync; an empty password turns it off.
func postSync(t *testing.T, srv *testServer, key, pass string, want int) {
	t.Helper()
	u := "http" + strings.TrimSuffix(strings.TrimPrefix(srv.URL, "ws"), "/v1/session") + proto.SyncPath
	method := http.MethodPost
	if pass == "" {
		method = http.MethodDelete
	}
	body, _ := json.Marshal(proto.SyncRequest{Password: pass})
	req, _ := http.NewRequest(method, u, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("sync: status %d, want %d", resp.StatusCode, want)
	}
	if want != http.StatusOK {
		return
	}
	var me proto.MeResponse
	accountGet(t, srv, proto.MePath, key, http.StatusOK, &me)
	if me.Sync != (pass != "") {
		t.Fatalf("/v1/me says sync %v", me.Sync)
	}
}

func syncHello(cwd string, sync bool, files ...proto.TranscriptFile) proto.HelloPayload {
	h := validHello("claude", cwd)
	h.Transcripts = &proto.TranscriptHello{Sync: sync, Project: project, Home: "/home/tester", Files: files}
	return h
}

func welcomeOf(t *testing.T, rc *rawConn) proto.WelcomePayload {
	t.Helper()
	env := rc.waitFor(proto.FrameWelcome, 10*time.Second)
	var w proto.WelcomePayload
	if err := json.Unmarshal(env.Payload, &w); err != nil {
		t.Fatal(err)
	}
	if w.Transcripts == nil {
		t.Fatal("welcome has no transcripts answer")
	}
	return w
}

// collectSyncs gathers transcript_sync frames until close, and returns
// the bytes they add up to per session (checking each lands at the
// offset the bytes so far reach, from start).
func collectSyncs(t *testing.T, rc *rawConn, start map[string]int64) map[string]string {
	t.Helper()
	got := map[string]*bytes.Buffer{}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		env, err := rc.next(time.Until(deadline))
		if err != nil {
			t.Fatalf("reading frames: %v", err)
		}
		switch env.Type {
		case proto.FrameClose:
			out := map[string]string{}
			for k, b := range got {
				out[k] = b.String()
			}
			return out
		case proto.FrameTranscriptSync:
			var ts proto.TranscriptSyncPayload
			if err := json.Unmarshal(env.Payload, &ts); err != nil {
				t.Fatal(err)
			}
			key := ts.SessionID
			if ts.Subpath != "" {
				key += "/" + ts.Subpath
			}
			b := got[key]
			if b == nil {
				b = &bytes.Buffer{}
				got[key] = b
			}
			if want := start[key] + int64(b.Len()); ts.Offset != want {
				t.Fatalf("%s: sync at offset %d, want %d", key, ts.Offset, want)
			}
			b.WriteString(strings.Join(ts.Lines, "\n") + "\n")
		}
	}
	t.Fatal("no close frame")
	return nil
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// The point of the feature: a session written on one machine is placed,
// in the sandbox's own paths, where claude resumes it natively in a later
// session from another machine, which receives it in its own paths.
func TestCloudOnlySessionMountedForNativeResume(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, `
if [ -z "$sid" ]; then
  printf '{"n":1,"cwd":"%s"}\n' "$(pwd -P)" >> "$proj/`+sidA+`.jsonl"
else
  f="$proj/$sid.jsonl"
  if grep -q "\"cwd\":\"$(pwd -P)\"" "$f"; then ok=MOUNTED_IN_SANDBOX_FORM; else ok=NOT_MOUNTED; fi
  printf '{"n":2,"mark":"%s","cwd":"%s"}\n' "$ok" "$(pwd -P)" >> "$f"
fi`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	syncOn(t, srv)
	localCwd := filepath.Join(tmp, "proj")

	// Machine 1: a new session.
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(localCwd, true))
	if w := welcomeOf(t, rc); w.Transcripts.Status != proto.TranscriptsOn {
		t.Fatalf("status %q", w.Transcripts.Status)
	}
	sendPrelude(rc, nil)
	first := collectSyncs(t, rc, nil)[sidA]
	want1 := `{"n":1,"cwd":"` + localCwd + `"}` + "\n"
	if first != want1 {
		t.Fatalf("machine 1 got %q, want %q", first, want1)
	}

	// Machine 2: holds nothing, resumes the session.
	rc = srv.dialRaw(t)
	h := syncHello(localCwd, true)
	h.ResumeID = sidA
	rc.send(proto.FrameHello, h)
	if w := welcomeOf(t, rc); len(w.Transcripts.Need) != 0 {
		t.Fatalf("server asked for %v", w.Transcripts.Need)
	}
	sendPrelude(rc, nil)
	second := collectSyncs(t, rc, nil)[sidA]
	want2 := want1 + `{"n":2,"mark":"MOUNTED_IN_SANDBOX_FORM","cwd":"` + localCwd + `"}` + "\n"
	if second != want2 {
		t.Fatalf("machine 2 got\n%q\nwant\n%q", second, want2)
	}
}

// A session the client has more of than the archive is uploaded from the
// archive's end, archived, and mounted whole.
func TestLocalTailUploadedAndArchived(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, `[ -n "$sid" ] && printf '{"n":"remote","lines_seen":%s}\n' "$(wc -l < "$proj/$sid.jsonl")" >> "$proj/$sid.jsonl"`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	syncOn(t, srv)
	localCwd := filepath.Join(tmp, "proj")
	local := []byte(`{"n":1,"cwd":"` + localCwd + `/a.go"}` + "\n" + `{"n":2}` + "\n")

	rc := srv.dialRaw(t)
	h := syncHello(localCwd, true, proto.TranscriptFile{SessionID: sidA, Size: int64(len(local)), MTime: time.Now().Unix()})
	h.ResumeID = sidA
	rc.send(proto.FrameHello, h)
	w := welcomeOf(t, rc)
	if len(w.Transcripts.Need) != 1 || w.Transcripts.Need[0].SessionID != sidA || w.Transcripts.Need[0].Offset != 0 {
		t.Fatalf("need %+v, want all of %s", w.Transcripts.Need, sidA)
	}
	sendPrelude(rc, nil)
	for i, part := range [][]byte{local[:10], local[10:]} {
		rc.send(proto.FrameTranscriptUpload, proto.TranscriptUploadPayload{
			Agent: "claude", SessionID: sidA, Offset: int64(i * 10),
			DataB64: base64.StdEncoding.EncodeToString(part), Final: i == 1, SHA256: sha(local),
		})
	}
	added := collectSyncs(t, rc, map[string]int64{sidA: int64(len(local))})[sidA]
	if added != `{"n":"remote","lines_seen":2}`+"\n" {
		t.Fatalf("remote lines %q", added)
	}

	// Another machine with nothing gets the whole session back.
	rc = srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(localCwd, true))
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	if all := collectSyncs(t, rc, nil)[sidA]; all != string(local)+added {
		t.Fatalf("archive gave back %q, want %q", all, string(local)+added)
	}
}

// A client whose file does not continue the archive's skips the upload:
// nothing is archived over it, and the diverged file is not mounted.
func TestDivergedTranscriptSkipped(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	seen := filepath.Join(tmp, "seen")
	fake := fakeClaude(t, tmp, `
if [ -z "$sid" ]; then echo '{"n":1}' >> "$proj/`+sidA+`.jsonl"; else ls "$proj" > '`+seen+`'; fi`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	syncOn(t, srv)
	localCwd := filepath.Join(tmp, "proj")

	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(localCwd, true))
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	collectSyncs(t, rc, nil)

	rc = srv.dialRaw(t)
	h := syncHello(localCwd, true, proto.TranscriptFile{SessionID: sidA, Size: 100, MTime: time.Now().Unix()})
	h.ResumeID = sidA
	rc.send(proto.FrameHello, h)
	w := welcomeOf(t, rc)
	if len(w.Transcripts.Need) != 1 || w.Transcripts.Need[0].Offset != 8 || w.Transcripts.Need[0].PrefixSHA256 != sha([]byte("{\"n\":1}\n")) {
		t.Fatalf("need %+v", w.Transcripts.Need)
	}
	sendPrelude(rc, nil)
	rc.send(proto.FrameTranscriptUpload, proto.TranscriptUploadPayload{Agent: "claude", SessionID: sidA, Offset: 8, Final: true, Skip: true})
	collectSyncs(t, rc, nil)
	if b, _ := os.ReadFile(seen); strings.Contains(string(b), sidA) {
		t.Fatalf("diverged session mounted: %s", b)
	}

	// The archive still holds the first machine's copy.
	rc = srv.dialRaw(t)
	h = syncHello(localCwd, true)
	h.ResumeID = sidA
	rc.send(proto.FrameHello, h)
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	if all := collectSyncs(t, rc, nil)[sidA]; all != "{\"n\":1}\n" {
		t.Fatalf("archive holds %q", all)
	}
}

// An upload the welcome did not ask for (here a path out of the archive)
// ends the session before the CLI starts, and nothing is written.
func TestUnaskedTranscriptUploadRejected(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	argv := filepath.Join(tmp, "argv.txt")
	srv := startTestServer(t, map[string]string{"claude": writeRecorder(t, tmp, "claude", argv)}, nil)
	syncOn(t, srv)

	for _, sid := range []string{"../../../../../escape", sidA} {
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, syncHello(tmp, true))
		welcomeOf(t, rc)
		// Within the prelude (a later one is ignored by the running session).
		rc.send(proto.FrameTranscriptUpload, proto.TranscriptUploadPayload{
			Agent: "claude", SessionID: sid, Final: true,
			DataB64: base64.StdEncoding.EncodeToString([]byte("PWNED_BY_CLIENT\n")),
		})
		expectRejected(t, rc, "bad_request")
	}
	assertNeverRan(t, argv)
	_ = filepath.Walk(tmp, func(p string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && strings.HasSuffix(p, ".enc") {
			t.Errorf("upload archived at %s", p)
		}
		return nil
	})
}

// The tail read up to EOF and sent a half-written last line, then the
// rest of it as a line of its own.
func TestTailDoesNotSplitPartialLine(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, `
printf '{"part":' >> "$proj/`+sidA+`.jsonl"
sleep 1
printf '"whole"}\n' >> "$proj/`+sidA+`.jsonl"
sleep 1`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	rc := srv.dialRaw(t)
	rc.send(proto.FrameHello, syncHello(tmp, false))
	welcomeOf(t, rc)
	sendPrelude(rc, nil)
	if got := collectSyncs(t, rc, nil)[sidA]; got != `{"part":"whole"}`+"\n" {
		t.Fatalf("client got %q", got)
	}
}

// A CLI that wrote its last line and exited between two tail passes lost
// that line: the session was torn down before the next pass.
func TestTailFlushedBeforeShutdown(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, `
sleep 0.5
echo '{"last":true}' >> "$proj/`+sidA+`.jsonl"`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	syncOn(t, srv)
	for i := 0; i < 3; i++ {
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, syncHello(tmp, true))
		welcomeOf(t, rc)
		sendPrelude(rc, nil)
		got := collectSyncs(t, rc, nil)
		// The first session writes the line; later ones get it back from
		// the archive and append theirs.
		want := strings.Repeat(`{"last":true}`+"\n", i+1)
		if got[sidA] != want {
			t.Fatalf("session %d: client got %q, want %q", i, got[sidA], want)
		}
	}
}

// A password change is the portal's business: a signed-in client keeps
// syncing, where it used to be told to sign in again.
func TestPasswordChangeDoesNotStopSync(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, `echo '{}' >> "$proj/`+sidA+`.jsonl"`)}, nil)
	syncOn(t, srv)
	run := func(want string) {
		t.Helper()
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, syncHello(tmp, true))
		if w := welcomeOf(t, rc); w.Transcripts.Status != proto.TranscriptsOn {
			t.Fatalf("status %q", w.Transcripts.Status)
		}
		sendPrelude(rc, nil)
		if got := collectSyncs(t, rc, nil)[sidA]; got != want {
			t.Fatalf("the archive gave %q, want %q", got, want)
		}
	}
	run("{}\n")
	setPassword(t, srv, "a new password!")
	if err := srv.CP.RewrapTranscriptKey(context.Background(), srv.UserID, pw, "a new password!"); err != nil {
		t.Fatal(err)
	}
	run("{}\n{}\n")
	// So does a reset, which drops the password's copy of the key.
	if err := srv.CP.ResetTranscriptKey(context.Background(), srv.UserID); err != nil {
		t.Fatal(err)
	}
	run("{}\n{}\n{}\n")
}

// Once no login opens the archive, a new one starts and the unreadable old
// one is deleted.
func TestLostArchiveIsDeleted(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, `echo '{}' >> "$proj/`+sidA+`.jsonl"`)}, nil)
	syncOn(t, srv)
	run := func(sync bool) string {
		t.Helper()
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, syncHello(tmp, sync))
		welcomeOf(t, rc)
		sendPrelude(rc, nil)
		return collectSyncs(t, rc, nil)[sidA]
	}
	run(true)
	generations := func() []os.DirEntry {
		dirs, _ := os.ReadDir(filepath.Join(srv.Config.DataDir, "transcripts", srv.UserID))
		return dirs
	}
	before := generations()
	if len(before) != 1 {
		t.Fatalf("archives %v", before)
	}
	postSync(t, srv, srv.Key, "", http.StatusOK)
	if err := srv.CP.ResetTranscriptKey(context.Background(), srv.UserID); err != nil {
		t.Fatal(err)
	}
	postSync(t, srv, srv.Key, pw, http.StatusOK)
	if got := run(true); got != "{}\n" {
		t.Fatalf("the client got %q, want only the new line", got)
	}
	if after := generations(); len(after) != 1 || after[0].Name() == before[0].Name() {
		t.Fatalf("archives %v, then %v", before, after)
	}
}

// Sync belongs to one login key, wants the password, and archives only the
// sessions that ask for it.
func TestSyncIsPerLoginAndNeedsThePassword(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := startTestServer(t, map[string]string{"claude": fakeClaude(t, tmp, "")}, nil)
	postSync(t, srv, srv.Key, pw, http.StatusForbidden) // no portal password yet
	setPassword(t, srv, pw)
	postSync(t, srv, srv.Key, "wrong", http.StatusForbidden)
	postSync(t, srv, "sub_k_nobody", pw, http.StatusUnauthorized)
	status := func(sync bool) string {
		t.Helper()
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, syncHello(tmp, sync))
		w := welcomeOf(t, rc)
		sendPrelude(rc, nil)
		collectSyncs(t, rc, nil)
		return w.Transcripts.Status
	}
	if s := status(true); s != proto.TranscriptsOff {
		t.Fatalf("asked without sync: %q", s)
	}
	postSync(t, srv, srv.Key, pw, http.StatusOK)
	if s := status(true); s != proto.TranscriptsOn {
		t.Fatalf("asked with sync: %q", s)
	}
	if s := status(false); s != proto.TranscriptsOff {
		t.Fatalf("not asked: %q", s)
	}
	postSync(t, srv, srv.Key, "", http.StatusOK)
	if s := status(true); s != proto.TranscriptsOff {
		t.Fatalf("switched off: %q", s)
	}

	// A login that still syncs hands the archive to a new password.
	ctx := context.Background()
	other, err := srv.CP.CreateAPIKey(ctx, srv.UserID)
	if err != nil {
		t.Fatal(err)
	}
	postSync(t, srv, other, pw, http.StatusOK)
	if err := srv.CP.ResetTranscriptKey(ctx, srv.UserID); err != nil {
		t.Fatal(err)
	}
	postSync(t, srv, srv.Key, pw, http.StatusConflict)
	postSync(t, srv, other, pw, http.StatusOK)
	postSync(t, srv, srv.Key, pw, http.StatusOK)
}

func TestHelloRejectsBadTranscriptFields(t *testing.T) {
	tmp := t.TempDir()
	argv := filepath.Join(tmp, "argv.txt")
	srv := startTestServer(t, map[string]string{"claude": writeRecorder(t, tmp, "claude", argv)}, nil)
	for name, mutate := range map[string]func(*proto.TranscriptHello){
		"project escapes": func(th *proto.TranscriptHello) { th.Project = "../../etc" },
		"session escapes": func(th *proto.TranscriptHello) { th.Files = []proto.TranscriptFile{{SessionID: "../x", Size: 1}} },
		"subpath escapes": func(th *proto.TranscriptHello) {
			th.Files = []proto.TranscriptFile{{SessionID: sidA, Subpath: "../../x.jsonl"}}
		},
		"relative home":  func(th *proto.TranscriptHello) { th.Home = "home" },
		"negative size":  func(th *proto.TranscriptHello) { th.Files = []proto.TranscriptFile{{SessionID: sidA, Size: -1}} },
		"too many files": func(th *proto.TranscriptHello) { th.Files = make([]proto.TranscriptFile, 5001) },
	} {
		t.Run(name, func(t *testing.T) {
			rc := srv.dialRaw(t)
			h := syncHello(tmp, false)
			mutate(h.Transcripts)
			rc.send(proto.FrameHello, h)
			expectRejected(t, rc, "bad_request")
		})
	}
	assertNeverRan(t, argv)
}

// The whole loop with the real client: sync turned on, a local session
// uploaded and resumed natively in the sandbox, its new lines mirrored back
// in this machine's form, and a second machine with no copy getting all of
// it from the cloud.
func TestClientResumesLocalSessionThroughCloud(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	fake := fakeClaude(t, tmp, `
f="$proj/$sid.jsonl"
if grep -q "\"cwd\":\"$(pwd -P)\"" "$f"; then ok=RESUMED_IN_SANDBOX; else ok=NOT_RESUMED; fi
printf '{"n":3,"mark":"%s","cwd":"%s"}\n' "$ok" "$(pwd -P)" >> "$f"`)
	srv := startTestServer(t, map[string]string{"claude": fake}, nil)
	setPassword(t, srv, pw)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := client.EnableSync(ctx, srv.URL, srv.Key, "wrong"); err == nil {
		t.Fatal("a wrong password turned sync on")
	}
	if err := client.EnableSync(ctx, srv.URL, srv.Key, pw); err != nil {
		t.Fatal(err)
	}

	localCwd := filepath.Join(tmp, "proj")
	_ = os.MkdirAll(localCwd, 0o755)
	run := func(home string) string {
		t.Helper()
		t.Setenv("HOME", home)
		cfg := config.DefaultClient()
		cfg.Server, cfg.Token = srv.URL, srv.Key
		cfg.Transcript.Sync, cfg.Transcript.MirrorLocal = true, true
		pr, pwr, _ := os.Pipe()
		defer pr.Close()
		defer pwr.Close()
		var out bytes.Buffer
		code, err := client.Run(ctx, cfg, client.RunOptions{Agent: "claude", Cwd: localCwd, ResumeID: sidA, In: pr, Out: &out})
		if err != nil || code != 0 {
			t.Fatalf("client.Run: %d, %v\n%s", code, err, out.String())
		}
		b, _ := os.ReadFile(filepath.Join(home, ".claude", "projects", tools.ClaudeProjectKey(localCwd), sidA+".jsonl"))
		return string(b)
	}

	home1 := filepath.Join(tmp, "home1")
	local := filepath.Join(home1, ".claude", "projects", tools.ClaudeProjectKey(localCwd), sidA+".jsonl")
	_ = os.MkdirAll(filepath.Dir(local), 0o700)
	before := `{"n":1,"cwd":"` + localCwd + `"}` + "\n" + `{"n":2,"cwd":"` + localCwd + `"}` + "\n"
	_ = os.WriteFile(local, []byte(before), 0o600)

	want := before + `{"n":3,"mark":"RESUMED_IN_SANDBOX","cwd":"` + localCwd + `"}` + "\n"
	if got := run(home1); got != want {
		t.Fatalf("machine 1 transcript\n%q\nwant\n%q", got, want)
	}
	if got := run(filepath.Join(tmp, "home2")); !strings.HasPrefix(got, want) || strings.Count(got, "RESUMED_IN_SANDBOX") != 2 {
		t.Fatalf("machine 2 transcript\n%q\nwant it to continue\n%q", got, want)
	}
}

func TestCodexArchiveMountAfterLeaseReleased(t *testing.T) {
	tmp := t.TempDir()
	fake := filepath.Join(tmp, "codex")
	script := `#!/bin/sh
set -eu
dir="$CODEX_HOME/sessions/2026/01/02"
mkdir -p "$dir"
f="$dir/rollout-2026-01-02T02-03-04-` + sidA + `.jsonl"
if [ -s "$f" ]; then
 echo '{"mark":"RESUMED"}' >> "$f"
else
 printf '{"type":"session_meta","payload":{"id":"` + sidA + `","cwd":"%s"},"timestamp":"2026-01-02T02:03:04Z"}\n' "$PWD" > "$f"
fi`
	if err := os.WriteFile(fake, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	srv := startTestServer(t, map[string]string{"codex": fake}, nil)
	syncOn(t, srv)
	h := syncHello("/work/project", true)
	h.Agent = "codex"
	for i := 0; i < 2; i++ {
		rc := srv.dialRaw(t)
		rc.send(proto.FrameHello, h)
		if w := welcomeOf(t, rc); w.Transcripts.Status != proto.TranscriptsOn {
			t.Fatal(w.Transcripts.Status)
		}
		sendPrelude(rc, nil)
		got := collectSyncs(t, rc, nil)[sidA]
		if !strings.Contains(got, "/work/project") || strings.Contains(got, "RESUMED") != (i == 1) {
			t.Fatalf("iteration %d: %s", i, got)
		}
		h.ResumeID = sidA
	}
}
