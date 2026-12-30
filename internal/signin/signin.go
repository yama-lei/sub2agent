// Package signin adds vendor accounts to sub2agentd's pool from a web
// page: the admin starts a sign-in, finishes it in their own browser on
// the vendor's site, and pastes back what the page shows (a code, or the
// address the browser ended on). Nothing has to reach the server's
// loopback, so it works with sub2agentd on a remote host or in Docker.
//
//   - codex: ChatGPT's device code (as `codex login --device-auth`), or
//     the browser sign-in under Codex's own OAuth client;
//   - agy: Antigravity's own `agy acp --login`, run by the server in a
//     scratch HOME;
//   - claude: Claude Code's own `claude auth login`, run by the server in
//     a scratch config dir, or a `claude setup-token` token;
//   - codex and claude can also sign in with a vendor API key, at the
//     vendor's endpoint or one the admin names;
//   - any of them: a credential file pasted whole (an import).
//
// It also renews the stored sign-ins (renew.go), so a refresh token that
// rotates is spent by one renewal at a time.
//
// The flows are adapted from magpie (github.com/yetone/magpie, MIT,
// Copyright (c) yetone); see THIRD_PARTY_NOTICES.
package signin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/netproxy"
)

// Methods, by agent.
const (
	MethodDevice     = "device"      // codex
	MethodBrowser    = "browser"     // codex
	MethodGoogle     = "google"      // agy
	MethodCLI        = "cli"         // claude
	MethodSetupToken = "setup-token" // claude
	MethodImport     = "import"      // all: a credential file pasted whole
)

// Methods lists what each agent can be signed in with, the first being
// the one to offer first.
var Methods = map[string][]string{
	"codex":  {MethodDevice, MethodBrowser, MethodImport, controlplane.MethodCodexAPIKey},
	"agy":    {MethodGoogle, MethodImport},
	"claude": {MethodSetupToken, MethodCLI, MethodImport, controlplane.MethodClaudeAPIKey},
}

// Endpoints are the vendors' sign-in addresses; tests point them elsewhere.
type Endpoints struct {
	CodexIssuer     string // device code and authorize
	CodexToken      string
	GoogleAuthorize string
	GoogleToken     string
	GoogleUserInfo  string
}

// DefaultEndpoints are the vendors' own.
var DefaultEndpoints = Endpoints{
	CodexIssuer:     "https://auth.openai.com",
	CodexToken:      "https://auth.openai.com/oauth/token",
	GoogleAuthorize: "https://accounts.google.com/o/oauth2/v2/auth",
	GoogleToken:     "https://oauth2.googleapis.com/token",
	GoogleUserInfo:  "https://www.googleapis.com/oauth2/v2/userinfo?alt=json",
}

// Saver keeps a finished sign-in; controlplane's SQLiteProvider is one.
type Saver interface {
	SaveSignIn(ctx context.Context, in controlplane.SaveSignInParams) (id string, existed bool, err error)
}

// Options are what the admin chose when starting a sign-in.
type Options struct {
	Name           string // account name; "" = from the email
	ProxyURL       string // the account's proxy; the sign-in goes through it too
	MaxConcurrency int
	Priority       int
	Text           string // a key, setup-token or imported file
	Endpoint       string // API key accounts: a custom API endpoint ("" = the vendor's)
	ReplaceID      string // existing account to receive a replacement API key
}

// State is a sign-in as the web page shows it.
type State struct {
	ID       string    `json:"id"`
	Agent    string    `json:"agent"`
	Method   string    `json:"method"`
	State    string    `json:"state"` // waiting | done | failed | canceled
	URL      string    `json:"url,omitempty"`
	UserCode string    `json:"user_code,omitempty"`
	Paste    string    `json:"paste,omitempty"` // what to paste back: "address" | "code" | "code-or-address" | ""
	Error    string    `json:"error,omitempty"`
	Email    string    `json:"email,omitempty"`
	Plan     string    `json:"plan,omitempty"`
	Account  string    `json:"account_id,omitempty"`
	Existed  bool      `json:"existed,omitempty"` // an account already in the pool was signed in again
	Expires  time.Time `json:"expires"`
}

// Manager runs sign-ins. Zero values are filled by New.
type Manager struct {
	Save         Saver
	Endpoints    Endpoints
	DefaultProxy string // used when an account has no proxy of its own
	AllowPrivate bool   // tests: let sign-in requests reach loopback
	ClaudeBin    string // the claude CLI
	AgyBin       string // the agy CLI
	Browser      string // what CLI sign-ins are given as BROWSER (sub2agentd itself)
	ScratchDir   string // where CLI sign-ins' scratch homes go
	Timeout      time.Duration

	mu    sync.Mutex
	flows map[string]*flow
}

// New makes a Manager.
func New(save Saver) *Manager {
	return &Manager{Save: save, Endpoints: DefaultEndpoints, Timeout: 15 * time.Minute, ClaudeBin: "claude", AgyBin: "agy",
		flows: map[string]*flow{}}
}

type flow struct {
	m    *Manager
	opt  Options
	ctx  context.Context
	stop context.CancelFunc
	done chan struct{}

	mu       sync.Mutex
	st       State
	verifier string
	state    string
	redirect string
	submit   func(ctx context.Context, text string) error // what a paste does
}

// Client is the HTTP client a sign-in for an account behind proxy uses.
func (m *Manager) Client(proxy string) (*http.Client, error) {
	if proxy == "" {
		proxy = m.DefaultProxy
	}
	return netproxy.Client(proxy, m.AllowPrivate, 30*time.Second)
}

// Start begins a sign-in. API keys, setup-tokens and imports finish at once.
func (m *Manager) Start(agent, method string, opt Options) (State, error) {
	if method == "" && len(Methods[agent]) > 0 {
		method = Methods[agent][0]
	}
	ok := false
	for _, x := range Methods[agent] {
		ok = ok || x == method
	}
	if !ok {
		return State{}, fmt.Errorf("sub2agent can't sign in to %s with %q", agent, method)
	}
	if opt.ReplaceID != "" && !controlplane.IsAPIKeyMethod(method) {
		return State{}, errors.New("replacing a credential by account ID requires an API key sign-in")
	}
	if strings.TrimSpace(opt.Endpoint) != "" && !controlplane.IsAPIKeyMethod(method) {
		return State{}, errors.New("a custom API endpoint goes with an API key sign-in only")
	}
	text := opt.Text
	opt.Text = ""
	m.mu.Lock()
	if m.flows == nil {
		m.flows = map[string]*flow{}
	}
	m.reapLocked()
	m.mu.Unlock()

	timeout := m.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	f := &flow{m: m, opt: opt, ctx: ctx, stop: cancel, done: make(chan struct{}),
		verifier: randomToken(48), state: randomToken(24)}
	f.st = State{ID: randomToken(16), Agent: agent, Method: method, State: "waiting", Expires: time.Now().Add(timeout)}

	var err error
	switch {
	case controlplane.IsAPIKeyMethod(method):
		err = f.finishWith(apiKeySignIn(agent, text, opt.Endpoint))
	case method == MethodImport:
		err = f.finishWith(importSignIn(agent, text))
	case agent == "claude" && method == MethodSetupToken:
		err = f.finishWith(setupTokenSignIn(text))
	case agent == "claude" && method == MethodCLI:
		err = startClaudeCLI(f)
	case agent == "codex" && method == MethodDevice:
		err = startCodexDevice(f)
	case agent == "codex" && method == MethodBrowser:
		err = startCodexBrowser(f)
	case agent == "agy" && method == MethodGoogle:
		err = startGoogle(f)
	}
	if err != nil {
		cancel()
		return State{}, err
	}
	m.mu.Lock()
	m.flows[f.st.ID] = f
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			f.finish(State{State: "failed", Error: "the sign-in timed out; start it again"})
		}
	}()
	return f.status(), nil
}

// reapLocked forgets sign-ins over for a while.
func (m *Manager) reapLocked() {
	for id, f := range m.flows {
		st := f.status()
		if st.State != "waiting" && time.Since(st.Expires) > 0 {
			delete(m.flows, id)
		}
	}
}

// Status is a sign-in's state.
func (m *Manager) Status(id string) (State, bool) {
	m.mu.Lock()
	f := m.flows[id]
	m.mu.Unlock()
	if f == nil {
		return State{}, false
	}
	return f.status(), true
}

// Submit hands a sign-in what its page showed: a code, or the address the
// browser ended on. It waits a while for the sign-in to finish.
func (m *Manager) Submit(id, text string) (State, error) {
	m.mu.Lock()
	f := m.flows[id]
	m.mu.Unlock()
	if f == nil {
		return State{}, errors.New("no such sign-in; start it again")
	}
	f.mu.Lock()
	submit, st := f.submit, f.st
	f.mu.Unlock()
	if st.State != "waiting" {
		return st, errors.New("this sign-in is over; start it again")
	}
	if submit == nil {
		return st, errors.New("this sign-in finishes by itself: there is nothing to paste")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return st, errors.New("paste what the sign-in page showed")
	}
	if err := submit(f.ctx, text); err != nil {
		return f.status(), err
	}
	select {
	case <-f.done:
	case <-time.After(time.Minute):
	}
	st = f.status()
	if st.State == "failed" {
		return st, errors.New(st.Error)
	}
	return st, nil
}

// Cancel ends a sign-in.
func (m *Manager) Cancel(id string) {
	m.mu.Lock()
	f := m.flows[id]
	m.mu.Unlock()
	if f != nil {
		f.finish(State{State: "canceled"})
	}
}

func (f *flow) status() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

func (f *flow) set(fn func(st *State)) {
	f.mu.Lock()
	fn(&f.st)
	f.mu.Unlock()
}

// finish ends the sign-in once; what it ends with is kept for an hour.
func (f *flow) finish(out State) bool {
	f.mu.Lock()
	if f.st.State != "waiting" {
		f.mu.Unlock()
		return false
	}
	f.st.State, f.st.Error = out.State, out.Error
	f.st.Email, f.st.Plan, f.st.Account, f.st.Existed = out.Email, out.Plan, out.Account, out.Existed
	f.st.URL, f.st.UserCode, f.st.Paste = "", "", ""
	f.st.Expires = time.Now().Add(time.Hour)
	f.submit = nil
	f.mu.Unlock()
	f.stop()
	close(f.done)
	if out.State == "failed" {
		log.Printf("signin: %s %s sign-in failed: %s", f.st.Agent, f.st.Method, out.Error)
	}
	return true
}

// finishWith keeps a sign-in and ends the flow with it.
func (f *flow) finishWith(s controlplane.SignedIn, err error) error {
	if err != nil {
		f.finish(State{State: "failed", Error: err.Error()})
		return err
	}
	st := f.status()
	s.Agent, s.Method = st.Agent, st.Method
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	id, existed, err := f.m.Save.SaveSignIn(ctx, controlplane.SaveSignInParams{
		SignedIn: s, Name: f.opt.Name, ProxyURL: f.opt.ProxyURL,
		MaxConcurrency: f.opt.MaxConcurrency, Priority: f.opt.Priority, ReplaceID: f.opt.ReplaceID,
	})
	if err != nil {
		err = fmt.Errorf("the account couldn't be kept: %w", err)
		f.finish(State{State: "failed", Error: err.Error()})
		return err
	}
	log.Printf("signin: %s account %s signed in (%s, id=%s, again=%v)", s.Agent, s.Email, s.Method, id, existed)
	f.finish(State{State: "done", Email: s.Email, Plan: s.Plan, Account: id, Existed: existed})
	return nil
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)[:n]
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// AgentsWithMethods lists the agents that can be signed in to, sorted.
func AgentsWithMethods() []string {
	out := make([]string, 0, len(Methods))
	for a := range Methods {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}
