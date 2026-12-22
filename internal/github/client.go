// Package github talks to GitHub on behalf of one user (REST API and OAuth
// device flow) and serves the only path from a workspace sandbox to GitHub: a
// proxy limited to one repository and one pushable branch.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAPI = "https://api.github.com"
	defaultWeb = "https://github.com"
	userAgent  = "sub2agent"

	apiVersion  = "2022-11-28"
	maxResponse = 16 << 20
	maxPages    = 10
)

// Client calls GitHub. The zero value targets github.com.
type Client struct {
	API, Web string
	HTTP     *http.Client
}

// Error is a failed API call.
type Error struct {
	Status  int    `json:"status"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("github: %d: %s", e.Status, e.Message) }

// User is the authenticated account.
type User struct {
	Login     string `json:"login"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	AvatarURL string `json:"avatar_url"`
	ID        int64  `json:"id"`
}

// Repo is a repository visible to the user. PushedAt is RFC 3339, or empty.
type Repo struct {
	FullName      string `json:"full_name"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
	Description   string `json:"description"`
	PushedAt      string `json:"pushed_at"`
}

// Pull is a pull request. URL is the web page; Head and Base are branch names.
type Pull struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	URL       string `json:"url"`
	Draft     bool   `json:"draft"`
	Merged    bool   `json:"merged"`
	Mergeable *bool  `json:"mergeable"`
	Head      string `json:"head"`
	Base      string `json:"base"`
	HeadSHA   string `json:"head_sha"`
}

// NewPull describes a pull request to open.
type NewPull struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	Draft bool   `json:"draft"`
}

// Check is a check run or a commit status on the pull request head.
type Check struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"url"`
}

// Comment is an issue comment, a review or a review (line) comment.
// AuthorAssociation is GitHub's OWNER, MEMBER, COLLABORATOR, NONE and so on;
// callers use it to ignore strangers.
type Comment struct {
	ID                int64  `json:"id"`
	Author            string `json:"author"`
	AuthorAssociation string `json:"author_association"`
	Body              string `json:"body"`
	Path              string `json:"path"`
	Line              int    `json:"line"`
	Kind              string `json:"kind"` // "comment", "review" or "review_comment"
	State             string `json:"state"`
	CreatedAt         string `json:"created_at"`
	URL               string `json:"url"`
}

// Activity is everything that happened on one pull request.
type Activity struct {
	Pull     *Pull     `json:"pull"`
	Checks   []Check   `json:"checks"`
	Comments []Comment `json:"comments"`
}

var (
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	nameRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

func validRepo(owner, repo string) bool {
	return ownerRE.MatchString(owner) && nameRE.MatchString(repo) && repo != "." && repo != ".."
}

func repoPath(owner, repo string) (string, error) {
	if !validRepo(owner, repo) {
		return "", errors.New("github: invalid repository name")
	}
	return "/repos/" + owner + "/" + repo, nil
}

func validToken(token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= ' ' || token[i] >= 0x7f {
			return false
		}
	}
	return true
}

func (c *Client) apiBase() string {
	if c != nil && c.API != "" {
		return strings.TrimRight(c.API, "/")
	}
	return defaultAPI
}

func (c *Client) webBase() string {
	if c != nil && c.Web != "" {
		return strings.TrimRight(c.Web, "/")
	}
	return defaultWeb
}

// httpClient returns a client that never carries a request to another origin:
// net/http would keep Authorization across ports, schemes and subdomains.
func (c *Client) httpClient() *http.Client {
	hc := http.Client{Timeout: 30 * time.Second}
	if c != nil && c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || !sameOrigin(req.URL, via[0].URL) {
			return errors.New("github: refused redirect")
		}
		return nil
	}
	return &hc
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Host, b.Host)
}

// do performs one API request against an absolute URL and returns the headers.
func (c *Client) do(ctx context.Context, token, method, u string, in, out any) (http.Header, error) {
	if !validToken(token) {
		return nil, &Error{Status: http.StatusUnauthorized, Message: "missing or malformed token"}
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", userAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("github: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("github: read response: %w", err)
	}
	if len(data) > maxResponse {
		return nil, errors.New("github: response too large")
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, apiError(res.StatusCode, data, token)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("github: decode response: %w", err)
		}
	}
	return res.Header, nil
}

func apiError(status int, data []byte, token string) *Error {
	var v struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	msg := http.StatusText(status)
	if json.Unmarshal(data, &v) == nil && v.Message != "" {
		msg = v.Message
		for _, raw := range v.Errors {
			var d struct {
				Message string `json:"message"`
			}
			var s string
			if json.Unmarshal(raw, &d) == nil && d.Message != "" {
				msg += "; " + d.Message
			} else if json.Unmarshal(raw, &s) == nil && s != "" {
				msg += "; " + s
			}
		}
	}
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "[redacted]")
	}
	return &Error{Status: status, Message: msg}
}

func (c *Client) get(ctx context.Context, token, path string, out any) error {
	_, err := c.do(ctx, token, http.MethodGet, c.apiBase()+path, nil, out)
	return err
}

var nextLinkRE = regexp.MustCompile(`<([^>]*)>\s*;\s*rel="next"`)

// pages fetches up to maxPages pages, handing each decoded page to add. The
// next link must stay on the API origin, since it receives the token.
func pages[T any](ctx context.Context, c *Client, token, path string, add func(T)) error {
	base, err := url.Parse(c.apiBase())
	if err != nil {
		return fmt.Errorf("github: bad API URL: %w", err)
	}
	next := c.apiBase() + path
	for i := 0; i < maxPages && next != ""; i++ {
		var page T
		h, err := c.do(ctx, token, http.MethodGet, next, nil, &page)
		if err != nil {
			return err
		}
		add(page)
		next = ""
		if m := nextLinkRE.FindStringSubmatch(h.Get("Link")); m != nil {
			u, err := url.Parse(m[1])
			if err != nil || !sameOrigin(u, base) {
				return errors.New("github: refused pagination link to another host")
			}
			next = m[1]
		}
	}
	return nil
}

// User returns the account that owns the token.
func (c *Client) User(ctx context.Context, token string) (User, error) {
	var u User
	err := c.get(ctx, token, "/user", &u)
	return u, err
}

// Repos lists the user's repositories, most recently pushed first, filtered by
// a case-insensitive substring of the full name. At most 1000 are examined.
func (c *Client) Repos(ctx context.Context, token, query string) ([]Repo, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	out := []Repo{}
	err := pages(ctx, c, token, "/user/repos?per_page=100&sort=pushed", func(page []Repo) {
		for _, r := range page {
			if strings.Contains(strings.ToLower(r.FullName), q) {
				out = append(out, r)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Repo returns one repository.
func (c *Client) Repo(ctx context.Context, token, owner, repo string) (Repo, error) {
	var r Repo
	p, err := repoPath(owner, repo)
	if err != nil {
		return r, err
	}
	err = c.get(ctx, token, p, &r)
	return r, err
}

// Branches lists branch names (at most 1000).
func (c *Client) Branches(ctx context.Context, token, owner, repo string) ([]string, error) {
	p, err := repoPath(owner, repo)
	if err != nil {
		return nil, err
	}
	out := []string{}
	err = pages(ctx, c, token, p+"/branches?per_page=100", func(page []struct {
		Name string `json:"name"`
	}) {
		for _, b := range page {
			out = append(out, b.Name)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type wireRef struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type wirePull struct {
	Number    int     `json:"number"`
	Title     string  `json:"title"`
	State     string  `json:"state"`
	HTMLURL   string  `json:"html_url"`
	Draft     bool    `json:"draft"`
	Merged    bool    `json:"merged"`
	MergedAt  *string `json:"merged_at"`
	Mergeable *bool   `json:"mergeable"`
	Head      wireRef `json:"head"`
	Base      wireRef `json:"base"`
}

func (w wirePull) pull() *Pull {
	return &Pull{
		Number: w.Number, Title: w.Title, State: w.State, URL: w.HTMLURL, Draft: w.Draft,
		Merged: w.Merged || w.MergedAt != nil, Mergeable: w.Mergeable,
		Head: w.Head.Ref, Base: w.Base.Ref, HeadSHA: w.Head.SHA,
	}
}

func (c *Client) wirePull(ctx context.Context, token, repoPath string, number int) (wirePull, error) {
	var w wirePull
	err := c.get(ctx, token, repoPath+"/pulls/"+strconv.Itoa(number), &w)
	return w, err
}

// PullForBranch returns the pull request whose head is branch of this
// repository: the open one if any, else the newest. It returns nil, nil when
// there is none.
func (c *Client) PullForBranch(ctx context.Context, token, owner, repo, branch string) (*Pull, error) {
	p, err := repoPath(owner, repo)
	if err != nil {
		return nil, err
	}
	if branch == "" { // GitHub ignores an empty head filter and lists everything.
		return nil, errors.New("github: empty branch")
	}
	q := url.Values{"head": {owner + ":" + branch}, "state": {"all"}, "sort": {"created"}, "direction": {"desc"}, "per_page": {"100"}}
	var list []wirePull
	if err := c.get(ctx, token, p+"/pulls?"+q.Encode(), &list); err != nil {
		return nil, err
	}
	number := 0
	for _, w := range list {
		if w.Head.Ref != branch {
			continue
		}
		if number == 0 {
			number = w.Number
		}
		if w.State == "open" {
			number = w.Number
			break
		}
	}
	if number == 0 {
		return nil, nil
	}
	w, err := c.wirePull(ctx, token, p, number) // the list omits mergeable
	if err != nil {
		return nil, err
	}
	return w.pull(), nil
}

// CreatePull opens a pull request.
func (c *Client) CreatePull(ctx context.Context, token, owner, repo string, n NewPull) (*Pull, error) {
	p, err := repoPath(owner, repo)
	if err != nil {
		return nil, err
	}
	var w wirePull
	if _, err := c.do(ctx, token, http.MethodPost, c.apiBase()+p+"/pulls", n, &w); err != nil {
		return nil, err
	}
	return w.pull(), nil
}
