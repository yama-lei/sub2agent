package github

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const testToken = "ghp_SECRETtoken123"

type seen struct {
	method, path, query, auth, encoding, body string
	chunked                                   bool
	header                                    http.Header
}

type recorder struct {
	mu   sync.Mutex
	reqs []seen
}

func (rec *recorder) add(r *http.Request, body []byte) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	rec.reqs = append(rec.reqs, seen{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization"),
		r.Header.Get("Content-Encoding"), string(body), len(r.TransferEncoding) > 0, r.Header.Clone()})
}

func (rec *recorder) all() []seen {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]seen(nil), rec.reqs...)
}

func newProxy(t *testing.T, upstream http.HandlerFunc) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec.add(r, body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if upstream != nil {
			upstream(w, r)
		}
	}))
	t.Cleanup(up.Close)
	px := httptest.NewServer(&Proxy{
		Client: &Client{API: up.URL, Web: up.URL}, Owner: "Octo", Repo: "Hello", PushBranch: "sub2agent/work",
		Token: func(context.Context) (string, error) { return testToken, nil },
	})
	t.Cleanup(px.Close)
	return px, rec
}

func send(t *testing.T, method, u, body string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, u, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func TestProxyRefusesPaths(t *testing.T) {
	px, rec := newProxy(t, nil)
	for _, c := range []struct{ method, path string }{
		{"GET", "/"},
		{"GET", "/other"},
		{"GET", "/api/user"},
		{"GET", "/api/user/repos"},
		{"GET", "/api/repos/Octo"},
		{"GET", "/api/repos/Octo/Other"},
		{"GET", "/api/repos/Evil/Hello/pulls"},
		{"GET", "/api/repos/Octo/Hello/../Other"},
		{"GET", "/api/repos/Octo/Hello/%2e%2e/Other"},
		{"GET", "/api/repos/Octo/Hello/%2E%2E%2F%2E%2E%2Fuser"},
		{"GET", "/api/repos/Octo/Hello/contents/a%2Fb"},
		{"GET", "/api/repos/Octo/Hello/contents/%252e%252e"},
		{"GET", "/api/repos/Octo/Hello/contents/a%5C..%5Cb"},
		{"GET", "/api/repos/Octo/Hello//pulls"},
		{"GET", "/api/repos/Octo/Hello/hooks"},
		{"GET", "/api/repos/Octo/Hello/secret-scanning/alerts"},
		{"GET", "/api/repos/Octo/Hello/compare/main...evil:main"},
		{"GET", "/api/repos/Octo/Hello/dependency-graph/compare/main...evil%3Amain"},
		{"DELETE", "/api/repos/Octo/Hello"},
		{"PATCH", "/api/repos/Octo/Hello/pulls/1"},
		{"PUT", "/api/repos/Octo/Hello/pulls/1/merge"},
		{"HEAD", "/api/repos/Octo/Hello"},
		{"POST", "/api/repos/Octo/Hello/git/refs"},
		{"POST", "/api/repos/Octo/Hello/merges"},
		{"POST", "/api/repos/Octo/Hello/issues"},
		{"POST", "/api/repos/Octo/Hello/issues/x/comments"},
		{"POST", "/api/repos/Octo/Hello/pulls/1/reviews"},
		{"POST", "/api/graphql"},
		{"GET", "/git/Octo/Other.git/info/refs?service=git-upload-pack"},
		{"GET", "/git/Evil/Hello/info/refs?service=git-upload-pack"},
		{"GET", "/git/Octo/Hello.git/info/refs"},
		{"GET", "/git/Octo/Hello.git/info/refs?service=git-upload-pack&service=x"},
		{"GET", "/git/Octo/Hello.git/HEAD"},
		{"GET", "/git/Octo/Hello.git/info/lfs/objects"},
		{"GET", "/git/Octo/Hello.git/git-upload-pack"},
		{"POST", "/git/Octo/Hello.git/git-upload-pack"}, // no content type
		{"GET", "/git/Octo/Hello%2F..%2FOther.git/info/refs?service=git-upload-pack"},
	} {
		code, body, _ := send(t, c.method, px.URL+c.path, "", nil)
		if code != http.StatusForbidden {
			t.Errorf("%s %s = %d %s, want 403", c.method, c.path, code, body)
		}
	}
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("refused requests reached upstream: %+v", got)
	}
}

func TestProxyAPI(t *testing.T) {
	px, rec := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "a=b")
		io.WriteString(w, `{"ok":true}`)
	})
	code, body, hdr := send(t, "GET", px.URL+"/api/repos/octo/HELLO/contents/a%20b.txt?ref=x", "", map[string]string{
		"Authorization": "Bearer sandbox", "Cookie": "s=1", "X-HTTP-Method-Override": "DELETE"})
	if code != 200 || body != `{"ok":true}` || hdr.Get("Set-Cookie") != "" {
		t.Fatal(code, body, hdr)
	}
	got := rec.all()[0]
	if got.path != "/repos/Octo/Hello/contents/a%20b.txt" || got.query != "ref=x" || got.auth != "Bearer "+testToken ||
		got.header.Get("Cookie") != "" || got.header.Get("X-HTTP-Method-Override") != "" {
		t.Fatalf("upstream saw %+v", got)
	}

	base := px.URL + "/api/repos/Octo/Hello"
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/pulls", `{"title":"t","head":"sub2agent/work","base":"main"}`, 200},
		{"/pulls", `{"title":"t","head":"octo:sub2agent/work","base":"main","draft":true}`, 200},
		{"/pulls", `{"title":"t","head":"main","base":"x"}`, 403},
		{"/pulls", `{"title":"t","head":"evil:sub2agent/work","base":"main"}`, 403},
		{"/pulls", `{"title":"t","head":"sub2agent/work","head_repo":"evil/x","base":"main"}`, 403},
		{"/pulls", `{"title":"t","issue":3,"head":"sub2agent/work","base":"main"}`, 403},
		{"/pulls", `{"title":"t","base":"main"}`, 403},
		{"/pulls", `[]`, 403},
		{"/issues/3/comments", `{"body":"hi"}`, 200},
		{"/pulls/3/comments/9/replies", `{"body":"hi"}`, 200},
		{"/issues/3/comments", `{"body":"hi","x":1}`, 403},
	} {
		if code, body, _ := send(t, "POST", base+c.path, c.body, nil); code != c.want {
			t.Errorf("POST %s %s = %d %s, want %d", c.path, c.body, code, body, c.want)
		}
	}
	// A duplicate key must not smuggle a head past the check.
	before := len(rec.all())
	send(t, "POST", base+"/pulls", `{"head":"main","head":"sub2agent/work","base":"main","title":"t"}`, nil)
	if got := rec.all(); len(got) != before+1 || strings.Contains(got[before].body, `"head":"main"`) {
		t.Fatalf("duplicate head forwarded: %+v", got[before:])
	}
}

func TestProxyNeverRelaysRedirectsOrToken(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	px, _ := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/redirect"), strings.HasSuffix(r.URL.Path, "/info/refs"):
			http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
		default:
			w.Header().Set("Link", "<"+r.Header.Get("Authorization")+">")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintf(w, "you sent %s", r.Header.Get("Authorization"))
		}
	})
	for _, p := range []string{"/api/repos/Octo/Hello/redirect", "/git/Octo/Hello.git/info/refs?service=git-upload-pack"} {
		code, _, hdr := send(t, "GET", px.URL+p, "", nil)
		if code != http.StatusBadGateway || hdr.Get("Location") != "" || leaked {
			t.Errorf("%s: code %d location %q leaked %v", p, code, hdr.Get("Location"), leaked)
		}
	}
	code, body, hdr := send(t, "GET", px.URL+"/api/repos/Octo/Hello/x", "", nil)
	if code != http.StatusForbidden || strings.Contains(body+fmt.Sprint(hdr), testToken) {
		t.Errorf("token echoed or 401 relayed: %d %s %v", code, body, hdr)
	}
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func gz(s string) string {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	io.WriteString(w, s)
	w.Close()
	return b.String()
}

func TestProxyReceivePackCommands(t *testing.T) {
	px, rec := newProxy(t, nil)
	a, b, zero := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("0", 40)
	ok := "refs/heads/sub2agent/work"
	caps := "\x00report-status side-band-64k agent=git/2.43"
	cmd := func(old, new, ref string) string { return pkt(old + " " + new + " " + ref + caps) }
	good := cmd(a, b, ok) + "0000PACKdata"

	for name, body := range map[string]string{
		"main":              cmd(a, b, "refs/heads/main") + "0000",
		"tag":               cmd(zero, b, "refs/tags/v1") + "0000",
		"prefix":            cmd(a, b, ok+"x") + "0000",
		"case":              cmd(a, b, "refs/heads/Sub2agent/work") + "0000",
		"delete":            cmd(a, zero, ok) + "0000",
		"second command":    cmd(a, b, ok) + pkt(a+" "+b+" refs/heads/main") + "0000",
		"same ref twice":    cmd(a, b, ok) + pkt(a+" "+b+" "+ok) + "0000",
		"push options":      pkt(a+" "+b+" "+ok+"\x00report-status push-options") + "0000" + pkt("x") + "0000",
		"signed push":       pkt("push-cert\x00report-status") + pkt("certificate version 0.1\n") + "0000",
		"unknown line":      pkt("hello") + "0000",
		"short oid":         pkt("aa bb "+ok) + "0000",
		"extra field":       pkt(a+" "+b+" "+ok+" refs/heads/main") + "0000",
		"no flush":          cmd(a, b, ok),
		"bad length":        "zzzz",
		"delim":             "0001" + good,
		"data after empty":  "0000" + good,
		"empty body":        "",
		"shallow then none": pkt("shallow "+a) + "0000",
		"gzip main":         "GZ" + cmd(a, b, "refs/heads/main") + "0000",
		"gzip after empty":  "GZ0000" + good,
	} {
		hdr := map[string]string{"Content-Type": "application/x-git-receive-pack-request"}
		if rest, isGz := strings.CutPrefix(body, "GZ"); isGz {
			body, hdr["Content-Encoding"] = gz(rest), "gzip"
		}
		if code, msg, _ := send(t, "POST", px.URL+"/git/Octo/Hello.git/git-receive-pack", body, hdr); code != 403 {
			t.Errorf("%s: %d %s, want 403", name, code, msg)
		}
	}
	for _, enc := range []string{"br", "deflate", "gzip, gzip"} {
		code, _, _ := send(t, "POST", px.URL+"/git/Octo/Hello.git/git-receive-pack", good, map[string]string{
			"Content-Type": "application/x-git-receive-pack-request", "Content-Encoding": enc})
		if code != 403 {
			t.Errorf("encoding %q accepted: %d", enc, code)
		}
	}
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("refused pushes reached upstream: %+v", got)
	}

	for _, body := range []string{good, "0000", pkt("shallow "+a) + good, "GZ" + good} {
		hdr := map[string]string{"Content-Type": "application/x-git-receive-pack-request"}
		want := body
		if rest, isGz := strings.CutPrefix(body, "GZ"); isGz {
			want, body, hdr["Content-Encoding"] = rest, gz(rest), "gzip"
		}
		before := len(rec.all())
		if code, msg, _ := send(t, "POST", px.URL+"/git/octo/hello/git-receive-pack", body, hdr); code != 200 {
			t.Fatalf("%q: %d %s", want, code, msg)
		}
		got := rec.all()[before]
		auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testToken))
		if got.body != want || got.encoding != "" || got.auth != auth || got.path != "/Octo/Hello.git/git-receive-pack" {
			t.Fatalf("upstream saw %+v", got)
		}
	}
}

// TestProxyWithRealGit drives the real git client through the proxy against
// git http-backend.
func TestProxyWithRealGit(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	execPath, err := exec.Command(gitBin, "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skip("git-http-backend not installed")
	}

	root, home := t.TempDir(), t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "NO_PROXY=127.0.0.1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
	run := func(dir string, args ...string) (string, error) {
		cmd := exec.Command(gitBin, args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := run(dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return out
	}

	seed := t.TempDir()
	git(seed, "init", "-q", "-b", "main")
	git(seed, "commit", "-q", "--allow-empty", "-m", "one")
	for _, name := range []string{"Octo/Hello.git", "Octo/Other.git"} {
		bare := filepath.Join(root, name)
		git(seed, "clone", "-q", "--bare", seed, bare)
		git(bare, "config", "http.receivepack", "true")
	}
	bare := filepath.Join(root, "Octo/Hello.git")
	mainBefore := git(bare, "rev-parse", "main")

	h := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + home}}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+testToken))
	px, rec := newProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "no auth", http.StatusUnauthorized)
			return
		}
		// net/http/cgi cannot take chunked bodies; the recorder already buffered it.
		body, _ := io.ReadAll(r.Body)
		r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
		h.ServeHTTP(w, r)
	})

	work := filepath.Join(t.TempDir(), "work")
	git(root, "clone", "-q", px.URL+"/git/Octo/Hello.git", work)
	git(work, "checkout", "-q", "-b", "sub2agent/work")

	// Larger than http.postBuffer: git probes first, then streams chunked.
	big := make([]byte, 3<<20)
	rand.Read(big)
	if err := os.WriteFile(filepath.Join(work, "big.bin"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "big.bin")
	git(work, "commit", "-q", "-m", "big")
	before := len(rec.all())
	git(work, "-c", "http.postBuffer=65536", "push", "origin", "sub2agent/work")
	if got, want := git(bare, "rev-parse", "sub2agent/work"), git(work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("branch at %s, want %s", got, want)
	}
	var probe, chunked bool
	for _, s := range rec.all()[before:] {
		probe = probe || s.body == "0000"
		chunked = chunked || (s.chunked && len(s.body) > 3<<20)
	}
	if !probe || !chunked {
		t.Fatalf("large push did not probe (%v) and stream chunked (%v)", probe, chunked)
	}

	// A second, small push updates the same branch.
	git(work, "commit", "-q", "--allow-empty", "-m", "small")
	git(work, "push", "origin", "sub2agent/work")

	for _, args := range [][]string{
		{"push", "origin", "HEAD:main"},
		{"-c", "http.postBuffer=65536", "push", "-f", "origin", "HEAD:refs/heads/main"},
		{"push", "origin", "HEAD:refs/tags/v1"},
		{"push", "origin", "HEAD:refs/heads/elsewhere"},
		{"push", "origin", ":sub2agent/work"},
		{"push", "origin", "sub2agent/work", "HEAD:main"},
		{"push", "-o", "ci.skip", "origin", "HEAD:sub2agent/work"},
		{"fetch", px.URL + "/git/Octo/Other.git"},
	} {
		if args[0] == "push" { // make sure every push has something to send
			git(work, "commit", "-q", "--allow-empty", "-m", "again")
		}
		if out, err := run(work, args...); err == nil {
			t.Errorf("git %v succeeded:\n%s", args, out)
		} else if strings.Contains(out, testToken) {
			t.Errorf("git %v echoed the token", args)
		}
	}
	if got := git(bare, "rev-parse", "main"); got != mainBefore {
		t.Fatalf("main moved to %s", got)
	}
	if got := git(bare, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main\nrefs/heads/sub2agent/work" {
		t.Fatalf("refs: %s", got)
	}

	// Fetch works, and so does a push from a shallow clone.
	git(work, "fetch", "-q", "origin")
	shallow := filepath.Join(t.TempDir(), "shallow")
	git(root, "clone", "-q", "--depth=1", "--branch=sub2agent/work", px.URL+"/git/octo/hello", shallow)
	git(shallow, "commit", "-q", "--allow-empty", "-m", "from shallow")
	git(shallow, "push", "origin", "sub2agent/work")
}
