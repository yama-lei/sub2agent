// Package admin is sub2agentd's web portal, under /admin/. Every user
// signs in with their email (or user name) and password, and finds a
// guide to installing the client and their own API keys, each with a
// ready-made command to use it. A password the user didn't choose
// (generated at first start, or set by an admin) is a one-time one: the
// user sets their own before anything else. An admin (a user whose role
// is admin) also signs vendor accounts into the pool (see package
// signin), looks after them, and manages users.
//
// The page holds an HttpOnly, SameSite=Strict session
// cookie; every request that changes something must be JSON and, when the
// browser says where it comes from, come from this site, so another site
// can't make an admin's browser change anything.
package admin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/signin"
	"github.com/yama-lei/sub2agent/internal/userhome"
)

// Store is what the portal keeps its accounts and users in;
// controlplane's SQLiteProvider is one.
type Store interface {
	ListAccounts(ctx context.Context) ([]controlplane.AccountSummary, error)
	UpdateAccount(ctx context.Context, id string, in controlplane.UpdateAccountParams) error
	DeleteAccount(ctx context.Context, id string) error
	ListUsers(ctx context.Context) ([]controlplane.UserSummary, error)
	NewUser(ctx context.Context, in controlplane.NewUserParams) (string, error)
	UpdateUser(ctx context.Context, userID string, in controlplane.UpdateUserParams) error
	UserLogin(ctx context.Context, login string) (id, status, hash string, err error)
	PasswordHash(ctx context.Context, userID string) (string, error)
	SetPasswordHash(ctx context.Context, userID, hash string, oneTime bool) error
	// RewrapTranscriptKey keeps the user's transcript archive readable
	// under a new password; ResetTranscriptKey drops the password's copy
	// of its key when the old password is not known. Login keys that sync
	// are unaffected by both (dev-docs/spec.md §7.2).
	RewrapTranscriptKey(ctx context.Context, userID, oldPw, newPw string) error
	ResetTranscriptKey(ctx context.Context, userID string) error
	// EnableSync lets a login key open the user's transcript archive; the
	// key can't be revealed afterwards. DisableSync takes that away.
	EnableSync(ctx context.Context, userID, keyID, raw, pw string) error
	DisableSync(ctx context.Context, userID, keyID string) error
	User(ctx context.Context, id string) (controlplane.UserSummary, error)
	ListKeys(ctx context.Context, userID string) ([]controlplane.APIKeySummary, error)
	CreateKey(ctx context.Context, userID, name string) (id, raw string, err error)
	RevealKey(ctx context.Context, userID, keyID string) (string, error)
	RevokeKey(ctx context.Context, userID, keyID string) error
}

// SessionTTL is how long a user stays signed in to the portal.
const SessionTTL = 12 * time.Hour

const cookieName = "sub2agent_admin"

//go:embed index.html
var indexHTML []byte

// Server is the admin portal.
type Server struct {
	store  Store
	signin *signin.Manager

	// Downloads, when set, serves the client installers and binaries
	// (see package install) beside the portal, so the commands the portal
	// shows work from the address it was opened at.
	Downloads http.Handler
	// PublicURL is the server address the portal's commands name; empty:
	// the address the portal was opened at.
	PublicURL string
	// Live, when set, is the gateway beside the portal: it marks which
	// sessions a client is attached to and lets an admin stop any of them
	// and a user their own.
	Live Live
	// Quota, when set, is the gateway beside the portal: it reads an
	// account's quota when an admin asks.
	Quota QuotaReader
	// Info is the System page.
	Info SystemInfo
	// Workspaces, when set, serves cloud workspaces and their page at
	// /workspace; WorkspacesOff says why it is nil.
	Workspaces    Workspaces
	WorkspacesOff string
	// MCP, when set, serves the public MCP endpoint and its OAuth beside
	// the portal; MCPOff says why it is nil.
	MCP    MCP
	MCPOff string
	// Homes holds the users' own agent settings; nil turns them off.
	Homes *userhome.Store

	mu       sync.Mutex
	sessions map[string]session
	failures map[string][]time.Time // by client address: failed logins
}

type session struct {
	userID  string
	expires time.Time
}

// New makes the portal.
func New(store Store, m *signin.Manager) *Server {
	return &Server{store: store, signin: m, sessions: map[string]session{}, failures: map[string][]time.Time{}}
}

// Handler serves the portal at /, and at /admin/ for old bookmarks: both
// serve the same page and APIs. Caddy routes everything but /v1/* and
// /healthz here.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /admin/{$}", s.page)
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusFound)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /admin/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	for _, prefix := range []string{"/api", "/admin/api"} {
		mux.HandleFunc("POST "+prefix+"/login", s.login)
		mux.HandleFunc("POST "+prefix+"/logout", s.logout)
		mux.HandleFunc("GET "+prefix+"/me", s.guard(anyone, s.me))
		mux.HandleFunc("POST "+prefix+"/account/password", s.guard(anyone, s.changePassword))
		mux.HandleFunc("POST "+prefix+"/account/email", s.authed(s.changeEmail))
		s.homeRoutes(mux, prefix)
		mux.HandleFunc("GET "+prefix+"/keys", s.authed(s.keys))
		mux.HandleFunc("POST "+prefix+"/keys", s.authed(s.createKey))
		mux.HandleFunc("POST "+prefix+"/keys/{id}/reveal", s.authed(s.revealKey))
		mux.HandleFunc("DELETE "+prefix+"/keys/{id}", s.authed(s.revokeKey))
		mux.HandleFunc("DELETE "+prefix+"/keys/{id}/sync", s.authed(s.stopSync))
		mux.HandleFunc("PATCH "+prefix+"/keys/{id}", s.authed(s.renameKey))
		mux.HandleFunc("GET "+prefix+"/dashboard", s.authed(s.dashboard))
		mux.HandleFunc("GET "+prefix+"/usage", s.authed(s.usage(false)))
		mux.HandleFunc("GET "+prefix+"/usage/records", s.authed(s.usageRecords(false)))
		mux.HandleFunc("GET "+prefix+"/sessions", s.authed(s.sessionList(false)))
		mux.HandleFunc("GET "+prefix+"/sessions/{id}", s.authed(s.sessionDetail(false)))
		mux.HandleFunc("POST "+prefix+"/sessions/{id}/stop", s.authed(s.stopSession))
		mux.HandleFunc("GET "+prefix+"/quota", s.authed(s.quotaList(false)))
		mux.HandleFunc("GET "+prefix+"/admin/quota", s.adminOnly(s.quotaList(true)))
		mux.HandleFunc("GET "+prefix+"/admin/quota/history", s.adminOnly(s.quotaHistory))
		mux.HandleFunc("POST "+prefix+"/admin/quota/refresh", s.adminOnly(s.readQuota))
		mux.HandleFunc("GET "+prefix+"/admin/overview", s.adminOnly(s.overview))
		mux.HandleFunc("GET "+prefix+"/admin/usage", s.adminOnly(s.usage(true)))
		mux.HandleFunc("GET "+prefix+"/admin/usage/records", s.adminOnly(s.usageRecords(true)))
		mux.HandleFunc("GET "+prefix+"/admin/sessions", s.adminOnly(s.sessionList(true)))
		mux.HandleFunc("GET "+prefix+"/admin/sessions/{id}", s.adminOnly(s.sessionDetail(true)))
		mux.HandleFunc("POST "+prefix+"/admin/sessions/{id}/terminate", s.adminOnly(s.terminateSession))
		mux.HandleFunc("GET "+prefix+"/admin/system", s.adminOnly(s.system))
		mux.HandleFunc("GET "+prefix+"/users/{id}/keys", s.adminOnly(s.userKeys))
		mux.HandleFunc("DELETE "+prefix+"/users/{id}/keys/{kid}", s.adminOnly(s.revokeUserKey))
		mux.HandleFunc("GET "+prefix+"/accounts", s.adminOnly(s.accounts))
		mux.HandleFunc("PATCH "+prefix+"/accounts/{id}", s.adminOnly(s.patchAccount))
		mux.HandleFunc("DELETE "+prefix+"/accounts/{id}", s.adminOnly(s.deleteAccount))
		mux.HandleFunc("GET "+prefix+"/signin/methods", s.adminOnly(s.methods))
		mux.HandleFunc("POST "+prefix+"/signin", s.adminOnly(s.startSignIn))
		mux.HandleFunc("GET "+prefix+"/signin/{id}", s.adminOnly(s.signInStatus))
		mux.HandleFunc("POST "+prefix+"/signin/{id}/submit", s.adminOnly(s.submitSignIn))
		mux.HandleFunc("POST "+prefix+"/signin/{id}/cancel", s.adminOnly(s.cancelSignIn))
		mux.HandleFunc("GET "+prefix+"/users", s.adminOnly(s.users))
		mux.HandleFunc("POST "+prefix+"/users", s.adminOnly(s.createUser))
		mux.HandleFunc("PATCH "+prefix+"/users/{id}", s.adminOnly(s.patchUser))
		mux.HandleFunc("POST "+prefix+"/users/{id}/password", s.adminOnly(s.resetPassword))
		s.workspaceRoutes(mux, prefix)
		s.mcpRoutes(mux, prefix)
	}
	s.workspacePage(mux)
	if s.Downloads != nil {
		for _, p := range []string{"GET /install.sh", "GET /install.ps1", "GET /download/{name}"} {
			mux.Handle(p, s.Downloads)
		}
	}
	return s.withMCP(mux, secureHeaders(sameSite(mux)))
}

func secureHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Cache-Control", "no-store")
		hd.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.ServeHTTP(w, r)
	})
}

// sameSite refuses a request that changes something unless it is JSON
// and, when the browser names its origin, from this site. A form another
// site posts can be neither.
func sameSite(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			ct := r.Header.Get("Content-Type")
			if ct != "application/json" && !strings.HasPrefix(ct, "application/json;") {
				writeErr(w, http.StatusUnsupportedMediaType, "send JSON")
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || !strings.EqualFold(u.Host, requestHost(r)) {
					writeErr(w, http.StatusForbidden, "that request came from another site")
					return
				}
			}
		}
		h.ServeHTTP(w, r)
	})
}

// requestHost is the host the browser asked for, through a reverse proxy
// on this machine when there is one.
func requestHost(r *http.Request) string {
	if fromLocalProxy(r) {
		if h := r.Header.Get("X-Forwarded-Host"); h != "" {
			return strings.TrimSpace(strings.Split(h, ",")[0])
		}
	}
	return r.Host
}

// fromLocalProxy: the request came through a reverse proxy (Caddy) on
// this host or in its Docker network, whose X-Forwarded-* to believe.
func fromLocalProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

// ClientAddr is who is asking, seen through a reverse proxy on this host.
func ClientAddr(r *http.Request) string { return clientAddr(r) }

// clientAddr is who is asking, for counting failed logins.
func clientAddr(r *http.Request) string {
	if fromLocalProxy(r) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func secureRequest(r *http.Request) bool {
	return r.TLS != nil || (fromLocalProxy(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

// Failed logins allowed from one address in loginWindow.
const (
	loginTries  = 10
	loginWindow = 10 * time.Minute
)

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	addr := clientAddr(r)
	s.mu.Lock()
	recent := s.failures[addr][:0]
	for _, t := range s.failures[addr] {
		if time.Since(t) < loginWindow {
			recent = append(recent, t)
		}
	}
	s.failures[addr] = recent
	blocked := len(recent) >= loginTries
	s.mu.Unlock()
	if blocked {
		writeErr(w, http.StatusTooManyRequests, "too many failed sign-ins; wait a few minutes")
		return
	}
	id, status, hash, err := s.store.UserLogin(r.Context(), in.Login)
	if err == nil && hash != "" {
		err = password.Verify(in.Password, hash)
	} else {
		password.Waste(in.Password) // a wrong email takes as long as a wrong password
		if err == nil {
			err = password.ErrMismatch
		}
	}
	if err != nil {
		if !errors.Is(err, controlplane.ErrUserNotFound) && !errors.Is(err, password.ErrMismatch) {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.mu.Lock()
		s.failures[addr] = append(s.failures[addr], time.Now())
		s.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, "wrong email or password")
		return
	}
	if status != "active" {
		writeErr(w, http.StatusForbidden, "this account is disabled; ask your admin")
		return
	}
	tok, err := s.newSession(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	delete(s.failures, addr)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secureRequest(r), MaxAge: int(SessionTTL / time.Second)})
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/admin/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secureRequest(r), MaxAge: -1})
	log.Printf("portal: user %s signed in from %s", id, addr)
	writeJSON(w, map[string]any{"user_id": id})
}

func (s *Server) newSession(userID string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.sessions {
		if time.Now().After(v.expires) {
			delete(s.sessions, k)
		}
	}
	s.sessions[tok] = session{userID: userID, expires: time.Now().Add(SessionTTL)}
	return tok, nil
}

// endSessions signs userID out everywhere but the session keep.
func (s *Server) endSessions(userID, keep string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.sessions {
		if v.userID == userID && k != keep {
			delete(s.sessions, k)
		}
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	for _, p := range []string{"/", "/admin/"} {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: p, HttpOnly: true,
			SameSite: http.SameSiteStrictMode, Secure: secureRequest(r), MaxAge: -1})
	}
	writeJSON(w, map[string]any{})
}

type authedHandler func(w http.ResponseWriter, r *http.Request, userID string)

// Who a route lets through.
const (
	anyone    = iota // any signed-in active user, even one who must still set a password
	users            // a user who has set their own password
	adminRole        // an admin who has set their own password
)

// authed lets through a signed-in user who is still active and has set
// their own password.
func (s *Server) authed(h authedHandler) http.HandlerFunc { return s.guard(users, h) }

// adminOnly lets through a signed-in user who is an admin now: a role
// taken away takes effect on the next request.
func (s *Server) adminOnly(h authedHandler) http.HandlerFunc { return s.guard(adminRole, h) }

// sessionToken is the request's session cookie when it names a live
// session, and that session.
func (s *Server) sessionToken(r *http.Request) (string, session, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", session{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var tok string
	var found session
	ok := false
	for k, v := range s.sessions {
		if subtle.ConstantTimeCompare([]byte(k), []byte(c.Value)) == 1 {
			tok, found, ok = k, v, true
		}
	}
	if !ok || time.Now().After(found.expires) {
		return "", session{}, false
	}
	return tok, found, true
}

func (s *Server) guard(who int, h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, found, ok := s.sessionToken(r)
		if !ok {
			writeErr(w, http.StatusUnauthorized, "sign in")
			return
		}
		u, err := s.store.User(r.Context(), found.userID)
		if err != nil || u.Status != "active" || !u.HasPassword {
			writeErr(w, http.StatusUnauthorized, "sign in")
			return
		}
		if who != anyone && u.MustChangePassword {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "set your own password first", "code": "password_change"})
			return
		}
		if who == adminRole && u.Role != "admin" {
			writeErr(w, http.StatusForbidden, "only an admin may do that")
			return
		}
		h(w, r, found.userID)
	}
}

// changePassword sets the user's own password. It asks for the current
// one (for a one-time password, the one just signed in with) and signs
// the user's other sessions out.
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !s.checkCurrent(w, r, userID, in.Current) {
		return
	}
	if in.New == in.Current {
		writeErr(w, http.StatusBadRequest, "choose a password other than the current one")
		return
	}
	hash, err := password.Hash(in.New)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !userOK(w, s.store.SetPasswordHash(r.Context(), userID, hash, false)) {
		return
	}
	if err := s.store.RewrapTranscriptKey(r.Context(), userID, in.Current, in.New); err != nil {
		log.Printf("portal: user %s: rewrapping the transcript key: %v", userID, err)
	}
	tok, _, _ := s.sessionToken(r)
	s.endSessions(userID, tok)
	log.Printf("portal: user %s set their password", userID)
	writeJSON(w, map[string]any{})
}

// changeEmail sets the email the user signs in with.
func (s *Server) changeEmail(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Current string `json:"current_password"`
		Email   string `json:"email"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !s.checkCurrent(w, r, userID, in.Current) {
		return
	}
	email := strings.TrimSpace(in.Email)
	if email == "" {
		writeErr(w, http.StatusBadRequest, "enter an email")
		return
	}
	if !userOK(w, s.store.UpdateUser(r.Context(), userID, controlplane.UpdateUserParams{Email: &email})) {
		return
	}
	log.Printf("portal: user %s changed their email", userID)
	writeJSON(w, map[string]any{})
}

// checkCurrent: pw is the user's password. A wrong one counts as a failed
// sign-in, so it can't be guessed here instead.
func (s *Server) checkCurrent(w http.ResponseWriter, r *http.Request, userID, pw string) bool {
	addr := clientAddr(r)
	s.mu.Lock()
	n := 0
	for _, t := range s.failures[addr] {
		if time.Since(t) < loginWindow {
			n++
		}
	}
	s.mu.Unlock()
	if n >= loginTries {
		writeErr(w, http.StatusTooManyRequests, "too many wrong passwords; wait a few minutes")
		return false
	}
	hash, err := s.store.PasswordHash(r.Context(), userID)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "sign in")
		return false
	}
	if password.Verify(pw, hash) != nil {
		s.mu.Lock()
		s.failures[addr] = append(s.failures[addr], time.Now())
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "your current password is wrong")
		return false
	}
	return true
}

func userOK(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, controlplane.ErrUserNotFound):
		writeErr(w, http.StatusNotFound, "no such user")
	case errors.Is(err, controlplane.ErrEmailTaken):
		writeErr(w, http.StatusConflict, "another user has that email")
	case errors.Is(err, controlplane.ErrNameTaken):
		writeErr(w, http.StatusConflict, "another user has that name")
	case err != nil:
		writeErr(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), "controlplane: "))
	default:
		return true
	}
	return false
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, userID string) {
	u, err := s.store.User(r.Context(), userID)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "sign in")
		return
	}
	agents := u.AllowedAgents
	if agents == nil {
		agents = []string{}
	}
	writeJSON(w, map[string]any{"user_id": u.ID, "name": u.Name, "email": u.Email, "role": u.Role, "allowed_agents": agents,
		"daily_budget_usd": u.DailyBudgetUSD, "must_change_password": u.MustChangePassword,
		"downloads": s.Downloads != nil, "server_url": s.PublicURL})
}

type keyView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revealable bool       `json:"revealable"`
	Sync       bool       `json:"sync"`
}

func (s *Server) keys(w http.ResponseWriter, r *http.Request, userID string) {
	list, err := s.store.ListKeys(r.Context(), userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]keyView, 0, len(list))
	for _, k := range list {
		out = append(out, keyView{k.ID, k.Name, k.Prefix, k.CreatedAt, when(k.LastUsedAt), k.Revealable, k.Sync})
	}
	writeJSON(w, map[string]any{"keys": out})
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Name     string `json:"name"`
		Sync     bool   `json:"sync"`
		Password string `json:"current_password"` // with sync: opens the archive
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Name) > 64 {
		writeErr(w, http.StatusBadRequest, "a key's name is at most 64 characters")
		return
	}
	if in.Sync && !s.checkCurrent(w, r, userID, in.Password) {
		return
	}
	id, raw, err := s.store.CreateKey(r.Context(), userID, in.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if in.Sync {
		if err := s.store.EnableSync(r.Context(), userID, id, raw, in.Password); err != nil {
			if rerr := s.store.RevokeKey(r.Context(), userID, id); rerr != nil {
				log.Printf("portal: user %s: revoking key %s: %v", userID, id, rerr)
			}
			if errors.Is(err, controlplane.ErrSyncElsewhere) {
				writeErr(w, http.StatusConflict, "your password was reset: first enter the new one on a device that already syncs, in sub's Settings under Cloud sync. If you have none left, turn sync off for your other keys here to start over")
				return
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	log.Printf("portal: user %s made key %s", userID, id)
	writeJSON(w, map[string]any{"id": id, "api_key": raw, "sync": in.Sync})
}

func (s *Server) revealKey(w http.ResponseWriter, r *http.Request, userID string) {
	if !readJSON(w, r, &struct{}{}) {
		return
	}
	raw, err := s.store.RevealKey(r.Context(), userID, r.PathValue("id"))
	if !keyOK(w, err) {
		return
	}
	writeJSON(w, map[string]any{"api_key": raw})
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request, userID string) {
	id := r.PathValue("id")
	if !keyOK(w, s.store.RevokeKey(r.Context(), userID, id)) {
		return
	}
	log.Printf("portal: user %s revoked key %s", userID, id)
	writeJSON(w, map[string]any{})
}

// stopSync ends a key's access to the user's transcript archive. The key
// keeps working for sessions.
func (s *Server) stopSync(w http.ResponseWriter, r *http.Request, userID string) {
	id := r.PathValue("id")
	if !keyOK(w, s.store.DisableSync(r.Context(), userID, id)) {
		return
	}
	log.Printf("portal: user %s turned cloud sync off for key %s", userID, id)
	writeJSON(w, map[string]any{})
}

func keyOK(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, controlplane.ErrKeyNotFound):
		writeErr(w, http.StatusNotFound, "no such key")
	case errors.Is(err, controlplane.ErrKeyNotStored):
		writeErr(w, http.StatusConflict, "this server doesn't keep this key, so it can't be shown again; make a new one")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err.Error())
	default:
		return true
	}
	return false
}

type accountView struct {
	ID             string     `json:"id"`
	Agent          string     `json:"agent"`
	Name           string     `json:"name"`
	Status         string     `json:"status"`
	Method         string     `json:"method"`
	Email          string     `json:"email"`
	Plan           string     `json:"plan"`
	ConfigDir      string     `json:"config_dir,omitempty"`
	HasProxy       bool       `json:"has_proxy"`
	HasCredentials bool       `json:"has_credentials"`
	MaxConcurrency int        `json:"max_concurrency"`
	Priority       int        `json:"priority"`
	ActiveLeases   int        `json:"active_leases"`
	CooldownUntil  *time.Time `json:"cooldown_until,omitempty"`
	RenewedAt      *time.Time `json:"renewed_at,omitempty"`
	LastError      string     `json:"last_error,omitempty"`
}

func when(t time.Time) *time.Time {
	if t.IsZero() || t.Unix() <= 0 {
		return nil
	}
	return &t
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request, _ string) {
	list, err := s.store.ListAccounts(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]accountView, 0, len(list))
	for _, a := range list {
		v := accountView{ID: a.ID, Agent: a.Agent, Name: a.Name, Status: a.Status, Method: a.Method, Email: a.Email,
			Plan: a.Plan, ConfigDir: a.ConfigDir, HasProxy: a.HasProxy, HasCredentials: a.HasCredentials,
			MaxConcurrency: a.MaxConcurrency, Priority: a.Priority, ActiveLeases: a.ActiveLeases,
			LastError: a.LastError, RenewedAt: when(a.RenewedAt)}
		if a.CooldownUntil.After(time.Now()) {
			v.CooldownUntil = when(a.CooldownUntil)
		}
		out = append(out, v)
	}
	writeJSON(w, map[string]any{"accounts": out})
}

func (s *Server) patchAccount(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Name           *string `json:"name"`
		ProxyURL       *string `json:"proxy_url"`
		MaxConcurrency *int    `json:"max_concurrency"`
		Priority       *int    `json:"priority"`
		Status         *string `json:"status"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Status != nil && *in.Status != "active" && *in.Status != "disabled" {
		writeErr(w, http.StatusBadRequest, "status is active or disabled")
		return
	}
	if in.MaxConcurrency != nil && (*in.MaxConcurrency < 1 || *in.MaxConcurrency > 64) {
		writeErr(w, http.StatusBadRequest, "max concurrency is 1 to 64")
		return
	}
	if in.ProxyURL != nil && *in.ProxyURL != "" {
		if err := checkProxy(*in.ProxyURL); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	id := r.PathValue("id")
	err := s.store.UpdateAccount(r.Context(), id, controlplane.UpdateAccountParams{Name: in.Name, ProxyURL: in.ProxyURL,
		MaxConcurrency: in.MaxConcurrency, Priority: in.Priority, Status: in.Status})
	if !storeOK(w, err) {
		return
	}
	log.Printf("admin: user %s changed account %s", userID, id)
	writeJSON(w, map[string]any{})
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request, userID string) {
	id := r.PathValue("id")
	if !storeOK(w, s.store.DeleteAccount(r.Context(), id)) {
		return
	}
	log.Printf("admin: user %s removed account %s", userID, id)
	writeJSON(w, map[string]any{})
}

func storeOK(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, controlplane.ErrAccountNotFound):
		writeErr(w, http.StatusNotFound, "no such account")
	case err != nil:
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		return true
	}
	return false
}

// checkProxy: an account's proxy is an http, https or socks5 URL.
func checkProxy(p string) error {
	u, err := url.Parse(p)
	if err != nil || u.Host == "" {
		return errors.New("the proxy isn't a URL")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return nil
	}
	return errors.New("the proxy is http://, https:// or socks5://")
}

func (s *Server) methods(w http.ResponseWriter, r *http.Request, _ string) {
	writeJSON(w, map[string]any{"methods": signin.Methods})
}

func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Agent          string `json:"agent"`
		Method         string `json:"method"`
		Name           string `json:"name"`
		ProxyURL       string `json:"proxy_url"`
		MaxConcurrency int    `json:"max_concurrency"`
		Priority       int    `json:"priority"`
		Text           string `json:"text"`
		Endpoint       string `json:"endpoint"`
		AccountID      string `json:"account_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.ProxyURL = strings.TrimSpace(in.ProxyURL); in.ProxyURL != "" {
		if err := checkProxy(in.ProxyURL); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if in.MaxConcurrency < 0 || in.MaxConcurrency > 64 {
		writeErr(w, http.StatusBadRequest, "max concurrency is 1 to 64")
		return
	}
	st, err := s.signin.Start(in.Agent, in.Method, signin.Options{Name: strings.TrimSpace(in.Name), ProxyURL: in.ProxyURL,
		MaxConcurrency: in.MaxConcurrency, Priority: in.Priority, Text: in.Text, Endpoint: in.Endpoint,
		ReplaceID: strings.TrimSpace(in.AccountID)})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("admin: user %s started a %s %s sign-in", userID, in.Agent, st.Method)
	writeJSON(w, st)
}

func (s *Server) signInStatus(w http.ResponseWriter, r *http.Request, _ string) {
	st, ok := s.signin.Status(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "no such sign-in")
		return
	}
	writeJSON(w, st)
}

func (s *Server) submitSignIn(w http.ResponseWriter, r *http.Request, _ string) {
	var in struct {
		Text string `json:"text"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	st, err := s.signin.Submit(r.PathValue("id"), in.Text)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "signin": st})
		return
	}
	writeJSON(w, st)
}

func (s *Server) cancelSignIn(w http.ResponseWriter, r *http.Request, _ string) {
	s.signin.Cancel(r.PathValue("id"))
	writeJSON(w, map[string]any{})
}

type userView struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	Email              string    `json:"email"`
	Role               string    `json:"role"`
	Status             string    `json:"status"`
	AllowedAgents      []string  `json:"allowed_agents"`
	DailyBudgetUSD     float64   `json:"daily_budget_usd"`
	HasPassword        bool      `json:"has_password"`
	MustChangePassword bool      `json:"must_change_password"`
	CreatedAt          time.Time `json:"created_at"`
}

func (s *Server) users(w http.ResponseWriter, r *http.Request, _ string) {
	list, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]userView, 0, len(list))
	for _, u := range list {
		agents := u.AllowedAgents
		if agents == nil {
			agents = []string{}
		}
		out = append(out, userView{u.ID, u.Name, u.Email, u.Role, u.Status, agents, u.DailyBudgetUSD,
			u.HasPassword, u.MustChangePassword, u.CreatedAt})
	}
	writeJSON(w, map[string]any{"users": out})
}

// oneTime returns the hash of pw, or of a generated password when pw is
// empty, and the generated password ("" when pw was given).
func oneTime(pw string) (hash, generated string, err error) {
	if pw == "" {
		if generated, err = password.Generate(); err != nil {
			return "", "", err
		}
		pw = generated
	}
	hash, err = password.Hash(pw)
	return hash, generated, err
}

// createUser makes a user who signs in with email and a one-time
// password: the one given, or a generated one returned here once.
func (s *Server) createUser(w http.ResponseWriter, r *http.Request, adminID string) {
	var in struct {
		Name           string   `json:"name"`
		Email          string   `json:"email"`
		Password       string   `json:"password"`
		AllowedAgents  []string `json:"allowed_agents"`
		DailyBudgetUSD float64  `json:"daily_budget_usd"`
		Admin          bool     `json:"admin"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	email, err := controlplane.CheckEmail(in.Email)
	if err != nil || email == "" {
		writeErr(w, http.StatusBadRequest, "a user needs an email to sign in with")
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = email[:strings.Index(email, "@")]
	}
	hash, generated, err := oneTime(in.Password)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	role := "user"
	if in.Admin {
		role = "admin"
	}
	id, err := s.store.NewUser(r.Context(), controlplane.NewUserParams{Name: name, Email: email, PasswordHash: hash,
		MustChangePassword: true, Role: role, AllowedAgents: in.AllowedAgents, DailyBudgetUSD: in.DailyBudgetUSD})
	if !userOK(w, err) {
		return
	}
	log.Printf("admin: user %s created user %s (%s)", adminID, id, role)
	out := map[string]any{"id": id, "name": name, "email": email}
	if generated != "" {
		out["password"] = generated
	}
	writeJSON(w, out)
}

func (s *Server) patchUser(w http.ResponseWriter, r *http.Request, adminID string) {
	var in struct {
		Email          *string   `json:"email"`
		Role           *string   `json:"role"`
		Status         *string   `json:"status"`
		AllowedAgents  *[]string `json:"allowed_agents"`
		DailyBudgetUSD *float64  `json:"daily_budget_usd"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if id == adminID && ((in.Role != nil && *in.Role != "admin") || (in.Status != nil && *in.Status != "active")) {
		writeErr(w, http.StatusBadRequest, "you can't take away your own admin role or disable yourself")
		return
	}
	if !userOK(w, s.store.UpdateUser(r.Context(), id, controlplane.UpdateUserParams{Email: in.Email, Role: in.Role,
		Status: in.Status, AllowedAgents: in.AllowedAgents, DailyBudgetUSD: in.DailyBudgetUSD})) {
		return
	}
	if in.Status != nil && *in.Status != "active" {
		s.endSessions(id, "")
	}
	log.Printf("admin: user %s changed user %s", adminID, id)
	writeJSON(w, map[string]any{})
}

// resetPassword gives a user a one-time password (the one given, or a
// generated one returned once) and signs them out everywhere.
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request, adminID string) {
	var in struct {
		Password string `json:"password"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	id := r.PathValue("id")
	if id == adminID {
		writeErr(w, http.StatusBadRequest, "change your own password under Account")
		return
	}
	hash, generated, err := oneTime(in.Password)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !userOK(w, s.store.SetPasswordHash(r.Context(), id, hash, true)) {
		return
	}
	if err := s.store.ResetTranscriptKey(r.Context(), id); err != nil {
		log.Printf("admin: user %s: resetting the transcript key: %v", id, err)
	}
	s.endSessions(id, "")
	log.Printf("admin: user %s reset the password of user %s", adminID, id)
	out := map[string]any{}
	if generated != "" {
		out["password"] = generated
	}
	writeJSON(w, out)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "the request doesn't read: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
