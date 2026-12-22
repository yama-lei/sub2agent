package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func fake(t *testing.T, routes map[string]string) *Client {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			w.WriteHeader(401)
			io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		key := r.Method + " " + r.URL.Path
		if r.URL.Query().Get("page") == "2" {
			key += " page2"
		}
		body, ok := routes[key]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		if _, two := routes[key+" page2"]; two {
			w.Header().Set("Link", "<"+srv.URL+r.URL.Path+`?page=2>; rel="next"`)
		}
		if msg, forbidden := strings.CutPrefix(body, "403 "); forbidden {
			w.WriteHeader(403)
			body = msg
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{API: srv.URL, Web: srv.URL}
}

func TestClientReadsAndJSONShape(t *testing.T) {
	sha := strings.Repeat("a", 40)
	pullJSON := `{"number":7,"title":"T","state":"open","html_url":"https://x/pr/7","url":"https://api/x","mergeable":true,"head":{"ref":"b","sha":"` + sha + `"},"base":{"ref":"main"}}`
	c := fake(t, map[string]string{
		"GET /user":                                     `{"login":"o","id":5,"avatar_url":"a"}`,
		"GET /user/repos":                               `[{"full_name":"o/Alpha","default_branch":"main","pushed_at":null}]`,
		"GET /user/repos page2":                         `[{"full_name":"o/beta","private":true}]`,
		"GET /repos/o/r":                                `{"full_name":"o/r","default_branch":"trunk"}`,
		"GET /repos/o/r/branches":                       `[{"name":"main"},{"name":"b"}]`,
		"GET /repos/o/r/pulls":                          `[{"number":9,"state":"closed","head":{"ref":"b"}},` + pullJSON + `]`,
		"GET /repos/o/r/pulls/7":                        pullJSON,
		"POST /repos/o/r/pulls":                         pullJSON,
		"GET /repos/o/r/issues/7/comments":              `[{"id":1,"user":{"login":"u"},"author_association":"NONE","body":"c","created_at":"2026-01-03T00:00:00Z","html_url":"h"}]`,
		"GET /repos/o/r/pulls/7/reviews":                `[{"id":2,"state":"APPROVED","author_association":"OWNER","submitted_at":"2026-01-02T00:00:00Z"},{"id":3,"state":"COMMENTED","body":""},{"id":4,"state":"PENDING","body":"x"}]`,
		"GET /repos/o/r/pulls/7/comments":               `[{"id":5,"author_association":"MEMBER","path":"f.go","line":null,"original_line":4,"created_at":"2026-01-01T00:00:00Z"}]`,
		"GET /repos/o/r/commits/" + sha + "/check-runs": `403 {"message":"Resource not accessible by personal access token"}`,
		"GET /repos/o/r/commits/" + sha + "/status":     `{"statuses":[{"context":"ci","state":"error","target_url":"u"},{"context":"l","state":"pending"}]}`,
	})
	ctx := context.Background()
	u, err := c.User(ctx, testToken)
	if err != nil || u.Login != "o" || u.ID != 5 || u.AvatarURL != "a" {
		t.Fatal(u, err)
	}
	repos, err := c.Repos(ctx, testToken, "BET")
	if err != nil || len(repos) != 1 || repos[0].FullName != "o/beta" || !repos[0].Private {
		t.Fatal(repos, err)
	}
	if r, err := c.Repo(ctx, testToken, "o", "r"); err != nil || r.DefaultBranch != "trunk" {
		t.Fatal(r, err)
	}
	if b, err := c.Branches(ctx, testToken, "o", "r"); err != nil || !reflect.DeepEqual(b, []string{"main", "b"}) {
		t.Fatal(b, err)
	}
	p, err := c.PullForBranch(ctx, testToken, "o", "r", "b")
	if err != nil || p == nil || p.Number != 7 || p.URL != "https://x/pr/7" || p.HeadSHA != sha || p.Mergeable == nil || !*p.Mergeable {
		t.Fatal(p, err)
	}
	if none, err := c.PullForBranch(ctx, testToken, "o", "r", "zzz"); err != nil || none != nil {
		t.Fatal(none, err)
	}
	if p, err := c.CreatePull(ctx, testToken, "o", "r", NewPull{Title: "T", Head: "b", Base: "main"}); err != nil || p.Head != "b" || p.Base != "main" {
		t.Fatal(p, err)
	}
	a, err := c.PullActivity(ctx, testToken, "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	wantChecks := []Check{{Name: "ci", Status: "completed", Conclusion: "failure", URL: "u"}, {Name: "l", Status: "in_progress"}}
	if !reflect.DeepEqual(a.Checks, wantChecks) {
		t.Fatal(a.Checks)
	}
	if len(a.Comments) != 3 || a.Comments[0].Kind != "review_comment" || a.Comments[0].Line != 4 ||
		a.Comments[1].Kind != "review" || a.Comments[2].Kind != "comment" || a.Comments[2].Author != "u" {
		t.Fatalf("%+v", a.Comments)
	}
	for i, want := range []string{"MEMBER", "OWNER", "NONE"} {
		if a.Comments[i].AuthorAssociation != want {
			t.Errorf("comment %d association %q, want %q", i, a.Comments[i].AuthorAssociation, want)
		}
	}
	for v, keys := range map[any][]string{
		u:              {"login", "name", "email", "avatar_url", "id"},
		repos[0]:       {"full_name", "private", "default_branch", "description", "pushed_at"},
		p:              {"number", "title", "state", "url", "draft", "merged", "mergeable", "head", "base", "head_sha"},
		&a.Comments[0]: {"id", "author", "author_association", "body", "path", "line", "kind", "state", "created_at", "url"},
		DeviceCode{}:   {"device_code", "user_code", "verification_uri", "interval", "expires_in"},
	} {
		b, _ := json.Marshal(v)
		var m map[string]any
		json.Unmarshal(b, &m)
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Errorf("%T: no key %q", v, k)
			}
		}
		if len(m) != len(keys) {
			t.Errorf("%T: keys %v", v, m)
		}
	}

	var apiErr *Error
	if _, err := c.User(ctx, "wrong"); !errors.As(err, &apiErr) || apiErr.Status != 401 || apiErr.Message != "Bad credentials" {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{{"..", "r"}, {"o", ".."}, {"o/x", "r"}, {"o", "r?x"}, {"", "r"}} {
		if _, err := c.Repo(ctx, testToken, bad[0], bad[1]); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestClientKeepsTokenOnAPIOrigin(t *testing.T) {
	var hits int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			http.Redirect(w, r, other.URL, http.StatusFound)
			return
		}
		w.Header().Set("Link", "<"+other.URL+`/x>; rel="next"`)
		io.WriteString(w, `[]`)
	}))
	defer srv.Close()
	c := &Client{API: srv.URL}
	if _, err := c.User(context.Background(), testToken); err == nil {
		t.Error("cross-origin redirect followed")
	}
	if _, err := c.Repos(context.Background(), testToken, ""); err == nil {
		t.Error("cross-origin next link followed")
	}
	if hits != 0 {
		t.Errorf("other host received %d requests", hits)
	}
}

func TestDeviceFlow(t *testing.T) {
	answers := []string{`{"error":"authorization_pending"}`, `{"error":"slow_down"}`, `{"access_token":"gho_x"}`, `{"error":"expired_token"}`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("client_id") != "cid" {
			t.Error("client_id missing")
		}
		if r.URL.Path == "/login/device/code" {
			io.WriteString(w, `{"device_code":"d","user_code":"U-1","verification_uri":"v","interval":5,"expires_in":900}`)
			return
		}
		io.WriteString(w, answers[0])
		answers = answers[1:]
	}))
	defer srv.Close()
	c, ctx := &Client{Web: srv.URL}, context.Background()
	d, err := c.DeviceStart(ctx, "cid")
	if err != nil || d != (DeviceCode{"d", "U-1", "v", 5, 900}) {
		t.Fatal(d, err)
	}
	for _, want := range []error{ErrDevicePending, ErrDeviceSlowDown} {
		if _, err := c.DevicePoll(ctx, "cid", "d"); !errors.Is(err, want) {
			t.Fatal(err, want)
		}
	}
	if tok, err := c.DevicePoll(ctx, "cid", "d"); err != nil || tok != "gho_x" {
		t.Fatal(tok, err)
	}
	if _, err := c.DevicePoll(ctx, "cid", "d"); err == nil || !strings.Contains(err.Error(), "expired_token") {
		t.Fatal(err)
	}
}

func TestWebhook(t *testing.T) {
	secret, body := []byte("s"), []byte(`{"a":1}`)
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !VerifyWebhook(secret, body, sig) {
		t.Fatal("valid signature refused")
	}
	if VerifyWebhook(secret, []byte("x"), sig) || VerifyWebhook(nil, body, sig) || VerifyWebhook(secret, body, sig[7:]) || VerifyWebhook(secret, body, "") {
		t.Fatal("bad signature accepted")
	}
	repo := `"repository":{"full_name":"o/r"},`
	for _, c := range []struct {
		event, body string
		want        Event
		ok          bool
	}{
		{"pull_request", `{` + repo + `"pull_request":{"number":3,"head":{"ref":"b","repo":{"full_name":"o/r"}}}}`, Event{"o/r", []int{3}, "b"}, true},
		{"pull_request", `{` + repo + `"pull_request":{"number":3,"head":{"ref":"b","repo":{"full_name":"fork/r"}}}}`, Event{"o/r", []int{3}, ""}, true},
		{"issue_comment", `{` + repo + `"issue":{"number":4,"pull_request":{}}}`, Event{"o/r", []int{4}, ""}, true},
		{"issue_comment", `{` + repo + `"issue":{"number":4}}`, Event{}, false},
		{"check_run", `{` + repo + `"check_run":{"pull_requests":[{"number":5}],"check_suite":{"head_branch":"b"}}}`, Event{"o/r", []int{5}, "b"}, true},
		{"workflow_run", `{` + repo + `"workflow_run":{"head_branch":"b","pull_requests":[]}}`, Event{"o/r", nil, "b"}, true},
		{"push", `{` + repo + `"ref":"refs/heads/a/b"}`, Event{"o/r", nil, "a/b"}, true},
		{"push", `{` + repo + `"ref":"refs/tags/v1"}`, Event{}, false},
		{"ping", `{` + repo + `"zen":"x"}`, Event{}, false},
		{"push", `{`, Event{}, false},
	} {
		got, ok := ParseWebhook(c.event, []byte(c.body))
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s = %+v %v", c.event, c.body, got, ok)
		}
	}
}
