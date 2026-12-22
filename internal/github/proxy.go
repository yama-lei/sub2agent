package github

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Proxy serves one workspace. It is the only path from an untrusted sandbox to
// GitHub with the user's token, so anything it does not recognise is refused.
//
//	/git/{owner}/{repo}(.git)/info/refs, /git-upload-pack, /git-receive-pack
//	/api/repos/{owner}/{repo}/...
type Proxy struct {
	Client                  *Client
	Owner, Repo, PushBranch string
	Token                   func(context.Context) (string, error)
}

const (
	maxAPIBody      = 1 << 20
	maxCommandBytes = 64 << 10
	maxErrorBody    = 64 << 10
)

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	segs, ok := splitPath(r.URL.EscapedPath())
	if !ok || !validRepo(p.Owner, p.Repo) {
		deny(w, "path not allowed")
		return
	}
	switch segs[0] {
	case "git":
		p.serveGit(w, r, segs[1:])
	case "api":
		p.serveAPI(w, r, segs[1:])
	default:
		deny(w, "path not allowed")
	}
}

// splitPath decodes each segment and refuses everything that two parsers could
// read differently: empty and dot segments, encoded slashes or backslashes,
// double encoding and control characters.
func splitPath(escaped string) ([]string, bool) {
	rest, ok := strings.CutPrefix(escaped, "/")
	if !ok {
		return nil, false
	}
	segs := strings.Split(rest, "/")
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || d == "." || d == ".." || !utf8.ValidString(d) ||
			strings.ContainsAny(d, `/\%`) || strings.IndexFunc(d, unicode.IsControl) >= 0 {
			return nil, false
		}
		segs[i] = d
	}
	return segs, true
}

func deny(w http.ResponseWriter, why string) {
	http.Error(w, "sub2agent github proxy: "+why, http.StatusForbidden)
}

// sameRepo checks the sandbox's owner/name. The pattern check comes first
// because EqualFold alone folds some non-ASCII letters onto ASCII ones.
func (p *Proxy) sameRepo(owner, repo string) bool {
	return validRepo(owner, repo) && strings.EqualFold(owner, p.Owner) && strings.EqualFold(repo, p.Repo)
}

func (p *Proxy) serveGit(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) < 3 || !p.sameRepo(segs[0], strings.TrimSuffix(segs[1], ".git")) {
		deny(w, "repository not allowed")
		return
	}
	// The upstream path is built from the configured names, not the request's.
	up := p.Client.webBase() + "/" + p.Owner + "/" + p.Repo + ".git/"

	switch tail := strings.Join(segs[2:], "/"); tail {
	case "info/refs":
		q := r.URL.RawQuery
		if r.Method != http.MethodGet || (q != "service=git-upload-pack" && q != "service=git-receive-pack") {
			deny(w, "request not allowed")
			return
		}
		h := gitHeaders(r, q == "service=git-upload-pack")
		p.forward(w, r, http.MethodGet, up+"info/refs?"+q, h, nil, 0, true)
	case "git-upload-pack", "git-receive-pack":
		if r.Method != http.MethodPost || r.URL.RawQuery != "" ||
			r.Header.Get("Content-Type") != "application/x-"+tail+"-request" {
			deny(w, "request not allowed")
			return
		}
		h := gitHeaders(r, tail == "git-upload-pack")
		var body io.Reader = r.Body
		length := r.ContentLength
		if tail == "git-upload-pack" {
			if enc := r.Header.Get("Content-Encoding"); enc != "" {
				h.Set("Content-Encoding", enc)
			}
		} else {
			// Forward exactly the bytes that were inspected: a gzip body is
			// decoded here and sent on uncompressed.
			switch enc := r.Header.Values("Content-Encoding"); {
			case len(enc) == 0:
			case len(enc) == 1 && (enc[0] == "gzip" || enc[0] == "x-gzip"):
				zr, err := gzip.NewReader(r.Body)
				if err != nil {
					deny(w, "bad gzip body")
					return
				}
				body, length = zr, -1
			default:
				deny(w, "content encoding not allowed")
				return
			}
			br := bufio.NewReader(body)
			head, err := p.checkPush(br)
			if err != nil {
				deny(w, "push refused: "+err.Error())
				return
			}
			body = io.MultiReader(bytes.NewReader(head), br)
		}
		// Let git keep sending while GitHub already streams progress back.
		_ = http.NewResponseController(w).EnableFullDuplex()
		p.forward(w, r, http.MethodPost, up+tail, h, body, length, true)
	default:
		deny(w, "path not allowed")
	}
}

func gitHeaders(r *http.Request, protocol bool) http.Header {
	h := copyHeaders(r.Header, "Accept", "Content-Type", "User-Agent")
	switch v := r.Header.Get("Git-Protocol"); v {
	case "version=0", "version=1", "version=2":
		if protocol {
			h.Set("Git-Protocol", v)
		}
	}
	return h
}

// checkPush reads the command list of a receive-pack request and returns the
// bytes consumed. It allows one update of refs/heads/PushBranch, or the empty
// request git sends to probe authentication before a large push.
func (p *Proxy) checkPush(br *bufio.Reader) ([]byte, error) {
	var head bytes.Buffer
	commands, shallow := 0, 0
	for {
		line, flush, err := readPkt(br, &head)
		if err != nil {
			return nil, err
		}
		if flush {
			break
		}
		line = strings.TrimSuffix(line, "\n")
		if oid, ok := strings.CutPrefix(line, "shallow "); ok && commands == 0 {
			if !oidOK(oid) {
				return nil, errors.New("bad shallow line")
			}
			shallow++
			continue
		}
		if commands > 0 {
			return nil, errors.New("only one ref may be updated")
		}
		commands++
		cmd, caps, _ := strings.Cut(line, "\x00")
		if strings.ContainsAny(caps, "\x00\n") {
			return nil, errors.New("malformed capabilities")
		}
		for _, c := range strings.Fields(caps) {
			if !capabilityOK(c) {
				return nil, errors.New("capability not allowed (push options and signed pushes are not supported)")
			}
		}
		f := strings.Split(cmd, " ")
		if len(f) != 3 || !oidOK(f[0]) || !oidOK(f[1]) || len(f[0]) != len(f[1]) {
			return nil, errors.New("unrecognised command")
		}
		if !branchOK(p.PushBranch) || f[2] != "refs/heads/"+p.PushBranch {
			return nil, errors.New("only refs/heads/" + p.PushBranch + " may be pushed")
		}
		if strings.Trim(f[1], "0") == "" {
			return nil, errors.New("deleting the branch is not allowed")
		}
	}
	if commands == 0 {
		if shallow > 0 {
			return nil, errors.New("no command")
		}
		if _, err := br.Peek(1); err != io.EOF {
			return nil, errors.New("data after an empty command list")
		}
	}
	return head.Bytes(), nil
}

// readPkt reads one pkt-line, appending its raw bytes to raw.
func readPkt(r io.Reader, raw *bytes.Buffer) (line string, flush bool, err error) {
	var lenHex [4]byte
	if _, err := io.ReadFull(r, lenHex[:]); err != nil {
		return "", false, errors.New("truncated request")
	}
	n, err := strconv.ParseUint(string(lenHex[:]), 16, 32)
	if err != nil || (n != 0 && n <= 4) || n > 65520 {
		return "", false, errors.New("malformed pkt-line")
	}
	if raw.Len()+int(n)+4 > maxCommandBytes {
		return "", false, errors.New("command list too long")
	}
	raw.Write(lenHex[:])
	if n == 0 {
		return "", true, nil
	}
	payload := make([]byte, n-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		return "", false, errors.New("truncated request")
	}
	raw.Write(payload)
	return string(payload), false, nil
}

func capabilityOK(c string) bool {
	switch c {
	case "report-status", "report-status-v2", "delete-refs", "side-band", "side-band-64k",
		"quiet", "atomic", "ofs-delta":
		return true
	}
	return strings.HasPrefix(c, "agent=") || strings.HasPrefix(c, "session-id=") ||
		strings.HasPrefix(c, "object-format=")
}

func oidOK(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// branchOK rejects names git would not accept as a branch.
func branchOK(b string) bool {
	if b == "" || strings.HasPrefix(b, "-") || strings.HasSuffix(b, ".") || strings.Contains(b, "..") ||
		strings.Contains(b, "@{") || strings.ContainsAny(b, " ~^:?*[\\") || strings.IndexFunc(b, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(b, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

// privateAreas are readable repository subresources that can carry secrets
// (webhook URLs, keys, the leaked values in secret scanning alerts).
var privateAreas = map[string]bool{"hooks": true, "keys": true, "secret-scanning": true}

func (p *Proxy) serveAPI(w http.ResponseWriter, r *http.Request, segs []string) {
	if len(segs) < 3 || segs[0] != "repos" || !p.sameRepo(segs[1], segs[2]) {
		deny(w, "only the workspace repository is accessible")
		return
	}
	rest := segs[3:]
	path := "/repos/" + p.Owner + "/" + p.Repo
	for _, s := range rest {
		path += "/" + url.PathEscape(s)
	}
	up := p.Client.apiBase() + path
	h := copyHeaders(r.Header, "Accept", "User-Agent", "X-GitHub-Api-Version", "If-None-Match", "If-Modified-Since")

	switch r.Method {
	case http.MethodGet:
		if len(rest) > 0 && privateAreas[strings.ToLower(rest[0])] {
			deny(w, "resource not allowed")
			return
		}
		// compare/base...owner:branch reaches into other repositories of the fork network.
		if joined := strings.ToLower(strings.Join(rest, "/")); (strings.HasPrefix(joined, "compare/") ||
			strings.HasPrefix(joined, "dependency-graph/compare/")) && strings.Contains(joined, ":") {
			deny(w, "cross-repository compare not allowed")
			return
		}
		if r.URL.RawQuery != "" {
			up += "?" + r.URL.RawQuery
		}
		p.forward(w, r, http.MethodGet, up, h, nil, 0, false)
	case http.MethodPost:
		isPull := len(rest) == 1 && rest[0] == "pulls"
		isComment := len(rest) == 3 && rest[0] == "issues" && isNumber(rest[1]) && rest[2] == "comments"
		isReply := len(rest) == 5 && rest[0] == "pulls" && isNumber(rest[1]) && rest[2] == "comments" &&
			isNumber(rest[3]) && rest[4] == "replies"
		if !(isPull || isComment || isReply) || r.URL.RawQuery != "" {
			deny(w, "request not allowed")
			return
		}
		body, err := p.checkBody(r, isPull)
		if err != nil {
			deny(w, err.Error())
			return
		}
		h.Set("Content-Type", "application/json")
		p.forward(w, r, http.MethodPost, up, h, bytes.NewReader(body), int64(len(body)), false)
	default:
		deny(w, "method not allowed")
	}
}

func isNumber(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// checkBody validates a POST body and re-encodes it, so that GitHub sees what
// was checked (no duplicate keys, no unknown fields).
func (p *Proxy) checkBody(r *http.Request, isPull bool) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxAPIBody+1))
	if err != nil || len(data) > maxAPIBody || r.Header.Get("Content-Encoding") != "" {
		return nil, errors.New("unreadable, encoded or oversized body")
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, errors.New("body must be a JSON object")
	}
	for k := range m {
		ok := k == "body"
		if isPull {
			switch k {
			case "title", "head", "base", "draft", "maintainer_can_modify":
				ok = true
			}
		}
		if !ok {
			return nil, errors.New("field not allowed: " + strconv.Quote(k))
		}
	}
	if isPull {
		var head string
		if json.Unmarshal(m["head"], &head) != nil {
			return nil, errors.New("head is required")
		}
		if owner, branch, ok := strings.Cut(head, ":"); ok && strings.EqualFold(owner, p.Owner) {
			head = branch
		}
		if !branchOK(p.PushBranch) || head != p.PushBranch {
			return nil, errors.New("head must be " + p.PushBranch)
		}
		m["head"], _ = json.Marshal(head)
	}
	return json.Marshal(m)
}

func copyHeaders(src http.Header, names ...string) http.Header {
	h := http.Header{}
	for _, n := range names {
		if v := src.Get(n); v != "" {
			h.Set(n, v)
		}
	}
	return h
}

var responseHeaders = []string{
	"Content-Type", "Cache-Control", "Expires", "Pragma", "ETag", "Last-Modified", "Link", "Retry-After",
	"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "X-RateLimit-Used", "X-RateLimit-Resource",
}

// forward sends the request upstream with the token added. Redirects are never
// followed or relayed, and error bodies are scrubbed of the token.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, method, u string, h http.Header, body io.Reader, length int64, git bool) {
	if p.Token == nil {
		http.Error(w, "sub2agent github proxy: GitHub is not connected", http.StatusBadGateway)
		return
	}
	token, err := p.Token(r.Context())
	if err != nil || !validToken(token) {
		http.Error(w, "sub2agent github proxy: no usable GitHub token", http.StatusBadGateway)
		return
	}
	if length == 0 {
		body = nil
	}
	req, err := http.NewRequestWithContext(r.Context(), method, u, body)
	if err != nil {
		http.Error(w, "sub2agent github proxy: bad request", http.StatusBadGateway)
		return
	}
	req.ContentLength = length
	req.Header = h
	if h.Get("User-Agent") == "" {
		h.Set("User-Agent", userAgent)
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	if git {
		h.Set("Authorization", "Basic "+basic)
	} else {
		h.Set("Authorization", "Bearer "+token)
	}
	// No timeout: large clones and pushes are bounded by the request context.
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if p.Client != nil && p.Client.HTTP != nil {
		hc.Transport = p.Client.HTTP.Transport
	}
	res, err := hc.Do(req)
	if err != nil {
		http.Error(w, "sub2agent github proxy: upstream request failed", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 && res.StatusCode != http.StatusNotModified {
		http.Error(w, "sub2agent github proxy: upstream redirect refused (renamed repository or download link)", http.StatusBadGateway)
		return
	}
	for _, n := range responseHeaders {
		for _, v := range res.Header.Values(n) {
			v = strings.ReplaceAll(strings.ReplaceAll(v, token, "[redacted]"), basic, "[redacted]")
			w.Header().Add(n, v)
		}
	}
	if res.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
		data = bytes.ReplaceAll(data, []byte(token), []byte("[redacted]"))
		data = bytes.ReplaceAll(data, []byte(basic), []byte("[redacted]"))
		// A 401 is about the server's token; git in the sandbox must not prompt for one.
		status := res.StatusCode
		if status == http.StatusUnauthorized {
			status = http.StatusForbidden
		}
		w.WriteHeader(status)
		_, _ = w.Write(data)
		return
	}
	w.WriteHeader(res.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler) // never present a truncated body as complete
		}
	}
}
