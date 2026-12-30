// Package workspace runs cloud workspaces: a persistent server-side checkout
// of a GitHub repository per conversation, with the agent's tools running in
// a sandbox over it, driven from the web portal.
//
// The sandbox holds no key, account credential or GitHub token: the gateway
// and GitHub are reached through private sockets on which the server adds the
// user's identity. The server never runs a program on a checkout outside the
// sandbox, and reads its files only through os.Root.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/github"
	"github.com/yama-lei/sub2agent/internal/server"
)

// Store is what workspaces are kept in; controlplane's SQLiteProvider is one.
type Store interface {
	PrincipalFor(ctx context.Context, userID string) (*controlplane.Principal, error)
	SetGitHubConnection(ctx context.Context, userID string, c controlplane.GitHubConnection) error
	GitHubConnectionFor(ctx context.Context, userID string) (controlplane.GitHubConnection, error)
	DeleteGitHubConnection(ctx context.Context, userID string) error
	PutDoc(ctx context.Context, kind, id, userID string, doc []byte) error
	Docs(ctx context.Context, kind, userID string) ([]controlplane.Doc, error)
	DeleteDoc(ctx context.Context, kind, id, userID string) error
}

const (
	docWorkspace   = "workspace"
	docEnvironment = "environment"
	docSchedule    = "schedule"
)

// Workspace states.
const (
	StatusCreating = "creating"
	StatusSetup    = "setup"
	StatusIdle     = "idle"
	StatusRunning  = "running"
	StatusWaiting  = "waiting"
	StatusStopped  = "stopped"
	StatusError    = "error"
)

// Permission modes.
const (
	PermissionAsk  = "ask"
	PermissionAuto = "auto"
)

// Workspace is one cloud workspace and its conversation.
type Workspace struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	Repo           string `json:"repo"` // "owner/name"; "" for a scratch workspace
	BaseBranch     string `json:"base_branch"`
	Branch         string `json:"branch"`
	Agent          string `json:"agent"`
	Model          string `json:"model"`
	EnvironmentID  string `json:"environment_id"`
	PermissionMode string `json:"permission_mode"`
	Status         string `json:"status"`
	StatusDetail   string `json:"status_detail"`
	Archived       bool   `json:"archived"`
	Autofix        bool   `json:"autofix"`
	PullURL        string `json:"pull_url"`
	PullNumber     int    `json:"pull_number"`
	CreatedAt      int64  `json:"created_at"`
	UpdatedAt      int64  `json:"updated_at"`

	// Server-side only (stored, not sent to the browser; see view).
	UserID       string   `json:"user_id,omitempty"`
	Cloned       bool     `json:"cloned,omitempty"`
	Ready        bool     `json:"ready,omitempty"` // cloned and set up
	AgentSession string   `json:"agent_session,omitempty"`
	SeenFeedback []string `json:"seen_feedback,omitempty"` // PR activity already handled
	Remote       bool     `json:"remote,omitempty"`        // an external agent started it: it always asks
}

func (w Workspace) view() Workspace {
	w.UserID, w.Cloned, w.Ready, w.AgentSession, w.SeenFeedback, w.Remote = "", false, false, "", nil, false
	return w
}

// Manager owns every cloud workspace.
type Manager struct {
	preparing, execs slots

	cfg          config.ServerConfig
	store        Store
	gateway      *server.Gateway
	github       *github.Client
	root         string // <data_dir>/workspaces
	clientBin    string
	selfExe      string
	maxRunning   int
	idle         time.Duration
	trustedHosts []string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	routesOnce sync.Once
	mux        *http.ServeMux

	// schedules serializes changes to and firing of schedules.
	schedules sync.Mutex

	mu      sync.Mutex
	live    map[string]*live
	devices map[string]device // by user: a GitHub device sign-in under way
}

// DefaultTrustedHosts are the package registries the "trusted" network level
// reaches.
var DefaultTrustedHosts = []string{
	"registry.npmjs.org", "registry.yarnpkg.com", "jsr.io", "nodejs.org",
	"pypi.org", "files.pythonhosted.org", "repo.anaconda.com", "conda.anaconda.org",
	"rubygems.org", "crates.io", "index.crates.io", "static.crates.io", "static.rust-lang.org",
	"proxy.golang.org", "sum.golang.org", "storage.googleapis.com",
	"repo1.maven.org", "repo.maven.apache.org", "maven.google.com", "services.gradle.org", "plugins.gradle.org",
	"api.nuget.org", "packagist.org", "repo.packagist.org", "pub.dev", "repo.hex.pm",
	"deb.debian.org", "security.debian.org", "archive.ubuntu.com", "security.ubuntu.com",
}

// New makes the manager. It fails when workspaces cannot run safely here.
func New(cfg config.ServerConfig, store Store, gw *server.Gateway) (*Manager, error) {
	m := &Manager{cfg: cfg, store: store, gateway: gw, live: map[string]*live{}, devices: map[string]device{},
		github:     &github.Client{API: cfg.GitHub.APIURL, Web: cfg.GitHub.WebURL},
		maxRunning: cfg.Workspace.MaxRunning, idle: 10 * time.Minute, trustedHosts: cfg.Workspace.TrustedHosts}
	if m.github.API == "" {
		m.github.API = "https://api.github.com"
	}
	if m.github.Web == "" {
		m.github.Web = "https://github.com"
	}
	if m.maxRunning <= 0 {
		m.maxRunning = 4
	}
	if len(m.trustedHosts) == 0 {
		m.trustedHosts = DefaultTrustedHosts
	}
	if v := cfg.Workspace.IdleTimeout; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("workspace.idle_timeout: %q is not a positive duration", v)
		}
		m.idle = d
	}
	if runtime.GOOS != "linux" {
		return nil, errors.New("cloud workspaces run on Linux only")
	}
	bin := cfg.Workspace.ClientBin
	if bin == "" && cfg.ClientDir != "" {
		bin = filepath.Join(cfg.ClientDir, "sub2agent-linux-"+runtime.GOARCH)
	}
	if bin == "" {
		return nil, errors.New("set workspace.client_bin to a sub2agent client, or client_dir")
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(abs); err != nil || !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("workspace client %s is not an executable file", abs)
	}
	m.clientBin = abs
	if m.selfExe, err = os.Executable(); err != nil {
		return nil, err
	}
	if cfg.DataDir == "" {
		return nil, errors.New("workspaces need data_dir")
	}
	if m.root, err = filepath.Abs(filepath.Join(cfg.DataDir, "workspaces")); err != nil {
		return nil, err
	}
	// The sandboxes see /usr and /opt: the server's data must not be there.
	real := m.root
	if r, err := filepath.EvalSymlinks(filepath.Dir(m.root)); err == nil {
		real = r
	}
	if cfg.Sandbox.Engine != "none" && (strings.HasPrefix(real+"/", "/usr/") || strings.HasPrefix(real+"/", "/opt/")) {
		return nil, fmt.Errorf("workspaces need data_dir outside /usr and /opt (it is %s)", cfg.DataDir)
	}
	if err := os.MkdirAll(m.root, 0o700); err != nil {
		return nil, err
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	if err := m.recover(); err != nil {
		return nil, err
	}
	m.wg.Add(1)
	go m.background()
	return m, nil
}

// recover marks what a previous run of the server left busy as stopped.
func (m *Manager) recover() error {
	docs, err := m.store.Docs(m.ctx, docWorkspace, "")
	if err != nil {
		return err
	}
	for _, d := range docs {
		var w Workspace
		if json.Unmarshal(d.Body, &w) != nil {
			continue
		}
		switch w.Status {
		case StatusRunning, StatusWaiting, StatusCreating, StatusSetup:
			w.Status, w.StatusDetail = StatusStopped, "the server restarted"
			if err := m.save(w); err != nil {
				return err
			}
		}
	}
	return nil
}

// Close stops every agent. Workspaces stay on disk.
func (m *Manager) Close() {
	m.cancel()
	m.mu.Lock()
	all := make([]*live, 0, len(m.live))
	for _, l := range m.live {
		all = append(all, l)
	}
	m.mu.Unlock()
	for _, l := range all {
		l.shutdown()
	}
	m.wg.Wait()
}

func decode(b []byte, v any) bool { return json.Unmarshal(b, v) == nil }

func (m *Manager) save(w Workspace) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	return m.store.PutDoc(context.Background(), docWorkspace, w.ID, w.UserID, b)
}

// background stops idle agents, watches pull requests and runs schedules.
func (m *Manager) background() {
	defer m.wg.Done()
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	var lastPulls time.Time
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-t.C:
			m.reapIdle(now)
			m.runSchedules(now)
			if now.Sub(lastPulls) >= time.Minute {
				lastPulls = now
				m.watchPulls()
			}
		}
	}
}

func (m *Manager) reapIdle(now time.Time) {
	m.mu.Lock()
	all := make([]*live, 0, len(m.live))
	for _, l := range m.live {
		all = append(all, l)
	}
	m.mu.Unlock()
	for _, l := range all {
		l.mu.Lock()
		quiet := !l.busy && now.Sub(l.lastActive) > m.idle
		idle, busy := quiet && l.agent != nil, l.busy
		l.mu.Unlock()
		if idle {
			l.stopAgent("idle")
		} else if quiet {
			l.log.unload()
		}
		// A user disabled meanwhile has nothing more run for them.
		if busy && m.store != nil {
			if _, err := m.store.PrincipalFor(m.ctx, l.userID); errors.Is(err, controlplane.ErrUnauthorized) {
				l.Stop()
			}
		}
	}
}

// get returns the user's workspace, loading it if need be.
func (m *Manager) get(userID, id string) (*live, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l := m.live[id]; l != nil {
		if l.userID != userID {
			return nil, controlplane.ErrNotFound
		}
		return l, nil
	}
	docs, err := m.store.Docs(m.ctx, docWorkspace, userID)
	if err != nil {
		return nil, err
	}
	for _, d := range docs {
		if d.ID != id {
			continue
		}
		var w Workspace
		if err := json.Unmarshal(d.Body, &w); err != nil {
			return nil, err
		}
		w.UserID = d.UserID
		l := m.newLive(w)
		m.live[id] = l
		return l, nil
	}
	return nil, controlplane.ErrNotFound
}

func (m *Manager) newLive(w Workspace) *live {
	l := &live{m: m, userID: w.UserID, ws: w, pending: map[string]*permission{}, lastActive: time.Now(),
		log: newEventLog(filepath.Join(m.dir(w.ID), "events.jsonl"))}
	l.ctx, l.cancel = context.WithCancel(m.ctx)
	return l
}

// List returns the user's workspaces, newest first.
func (m *Manager) List(ctx context.Context, userID string, archived bool) ([]Workspace, error) {
	docs, err := m.store.Docs(ctx, docWorkspace, userID)
	if err != nil {
		return nil, err
	}
	out := []Workspace{}
	for i := len(docs) - 1; i >= 0; i-- {
		var w Workspace
		if json.Unmarshal(docs[i].Body, &w) == nil && w.Archived == archived {
			out = append(out, w.view())
		}
	}
	return out, nil
}

// NewParams describes a workspace to create.
type NewParams struct {
	Repo           string `json:"repo"`
	BaseBranch     string `json:"base_branch"`
	Agent          string `json:"agent"`
	Model          string `json:"model"`
	EnvironmentID  string `json:"environment_id"`
	PermissionMode string `json:"permission_mode"`
	Prompt         string `json:"prompt"`

	source string // who wrote the prompt; "" is the user
}

var (
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	agentPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,99}$`)
)

// validBranch is a cautious subset of git's ref name rules.
func validBranch(b string) bool {
	return b != "" && len(b) <= 200 && !strings.HasPrefix(b, "-") && !strings.HasPrefix(b, "/") &&
		!strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".lock") && !strings.HasSuffix(b, ".") &&
		!strings.Contains(b, "..") && !strings.Contains(b, "//") && !strings.Contains(b, "@{") &&
		strings.IndexFunc(b, func(r rune) bool { return r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) }) < 0
}

// userError is a refusal whose text the user may read.
type userError struct{ msg string }

func (e userError) Error() string { return e.msg }

func refuse(format string, a ...any) error { return userError{fmt.Sprintf(format, a...)} }

// Create makes a workspace and, with a prompt, starts its first turn.
func (m *Manager) Create(ctx context.Context, userID string, p NewParams) (Workspace, error) {
	var none Workspace
	principal, err := m.store.PrincipalFor(ctx, userID)
	if err != nil {
		return none, err
	}
	if !agentPattern.MatchString(p.Agent) || !slices.Contains(m.gateway.ACPAgents(), p.Agent) {
		return none, refuse("this server cannot run %q in a workspace", p.Agent)
	}
	if len(principal.AllowedAgents) > 0 && !slices.Contains(principal.AllowedAgents, p.Agent) {
		return none, refuse("you may not use %s; ask your admin", p.Agent)
	}
	if p.Model != "" && !modelPattern.MatchString(p.Model) {
		return none, refuse("that is not a model name")
	}
	switch p.PermissionMode {
	case "":
		p.PermissionMode = PermissionAsk
	case PermissionAsk, PermissionAuto:
	default:
		return none, refuse("permission_mode is \"ask\" or \"auto\"")
	}
	if _, err := m.environment(ctx, userID, p.EnvironmentID); err != nil {
		return none, refuse("no such environment")
	}
	have, err := m.store.Docs(ctx, docWorkspace, userID)
	if err != nil {
		return none, err
	}
	if len(have) >= maxWorkspaces {
		return none, refuse("you have %d workspaces; delete some first", len(have))
	}
	id, err := controlplane.NewDocID()
	if err != nil {
		return none, err
	}
	now := time.Now().Unix()
	w := Workspace{ID: id, UserID: userID, Agent: p.Agent, Model: p.Model, EnvironmentID: p.EnvironmentID,
		PermissionMode: p.PermissionMode, Status: StatusCreating, CreatedAt: now, UpdatedAt: now,
		Repo: p.Repo, BaseBranch: p.BaseBranch, Title: title(p.Prompt), Remote: strings.HasPrefix(p.source, remoteSource)}
	suffix, err := crypto.RandomHex(3)
	if err != nil {
		return none, err
	}
	if p.Repo != "" {
		if !repoPattern.MatchString(p.Repo) || strings.HasSuffix(p.Repo, "/.") || strings.HasSuffix(p.Repo, "/..") {
			return none, refuse("repo is \"owner/name\"")
		}
		conn, err := m.store.GitHubConnectionFor(ctx, userID)
		if err != nil {
			return none, refuse("connect GitHub first")
		}
		owner, name, _ := strings.Cut(p.Repo, "/")
		repo, err := m.github.Repo(ctx, conn.Token, owner, name)
		if err != nil {
			return none, refuse("GitHub: %v", err)
		}
		w.Repo = repo.FullName
		if w.BaseBranch == "" {
			w.BaseBranch = repo.DefaultBranch
		}
		if w.Title == "" {
			w.Title = w.Repo
		}
	} else {
		w.BaseBranch = "main"
	}
	if !validBranch(w.BaseBranch) {
		return none, refuse("that is not a branch name")
	}
	slug := slugify(w.Title)
	w.Branch = "sub2agent/" + slug + "-" + suffix
	if w.Title == "" {
		w.Title = "Scratch workspace"
	}
	if err := os.MkdirAll(m.dir(id), 0o700); err != nil {
		return none, err
	}
	if err := m.save(w); err != nil {
		return none, err
	}
	l, err := m.get(userID, id)
	if err != nil {
		return none, err
	}
	if strings.TrimSpace(p.Prompt) != "" {
		if p.source == "" {
			p.source = "user"
		}
		l.enqueue(prompt{text: p.Prompt, source: p.source})
	} else {
		l.enqueue(prompt{prepareOnly: true})
	}
	return l.snapshot().view(), nil
}

func title(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) > 80 {
		line = string([]rune(line)[:79]) + "…"
	}
	return line
}

func slugify(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
		if b.Len() >= 30 {
			break
		}
	}
	if out := strings.Trim(b.String(), "-"); out != "" {
		return out
	}
	return "session"
}

// Delete removes a workspace and its files.
func (m *Manager) Delete(ctx context.Context, userID, id string) error {
	l, err := m.get(userID, id)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.deleted = true
	l.mu.Unlock()
	l.shutdown()
	if err := m.store.DeleteDoc(ctx, docWorkspace, id, userID); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.live, id)
	m.mu.Unlock()
	if err := removeAll(m.dir(id)); err != nil {
		log.Printf("workspace %s: removing its files: %v", id, err)
	}
	return nil
}

// removeAll is os.RemoveAll after giving back the write permission a tenant
// may have taken from their own folders (a Go module cache does).
func removeAll(dir string) error {
	// Through os.Root: a folder swapped for a symlink meanwhile must not
	// lead the chmod out of dir.
	if root, err := os.OpenRoot(dir); err == nil {
		_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				if f, err := root.Open(p); err == nil {
					_ = f.Chmod(0o700)
					_ = f.Close()
				}
			}
			return nil
		})
		_ = root.Close()
	}
	return os.RemoveAll(dir)
}

// reclaim stops the longest idle agent of the same kind as me, whoever owns
// it, to free an account slot. It reports whether it stopped one.
func (m *Manager) reclaim(me *live) bool {
	kind := me.snapshot().Agent
	m.mu.Lock()
	all := make([]*live, 0, len(m.live))
	for _, l := range m.live {
		if l != me {
			all = append(all, l)
		}
	}
	m.mu.Unlock()
	var oldest *live
	var since time.Time
	for _, l := range all {
		l.mu.Lock()
		idle := l.agent != nil && !l.busy && l.ws.Agent == kind
		last := l.lastActive
		l.mu.Unlock()
		if idle && (oldest == nil || last.Before(since)) {
			oldest, since = l, last
		}
	}
	if oldest == nil {
		return false
	}
	oldest.stopAgent("another session needed its account")
	return true
}

// makeRoom stops the user's longest idle agent when they run as many as
// allowed, so another may start.
func (m *Manager) makeRoom(userID string, me *live) error {
	m.mu.Lock()
	var mine []*live
	for _, l := range m.live {
		if l != me && l.userID == userID {
			mine = append(mine, l)
		}
	}
	m.mu.Unlock()
	type at struct {
		l    *live
		busy bool
		last time.Time
	}
	var running []at
	for _, l := range mine {
		l.mu.Lock()
		if l.agent != nil || l.busy {
			running = append(running, at{l, l.busy, l.lastActive})
		}
		l.mu.Unlock()
	}
	if len(running) < m.maxRunning {
		return nil
	}
	sort.Slice(running, func(i, j int) bool { return running[i].last.Before(running[j].last) })
	for _, r := range running {
		if !r.busy {
			r.l.stopAgent("another workspace needed its place")
			return nil
		}
	}
	return refuse("%d workspaces are already working; wait for one to finish or stop it", len(running))
}
