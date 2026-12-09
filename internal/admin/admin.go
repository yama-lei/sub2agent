// Package admin is sub2agentd's web portal, under /admin/. Every user
// signs in with one of their sub2agent API keys and finds a guide to
// installing the client and their own keys, each with a ready-made
// command to use it. An admin (a user whose role is admin) also signs
// vendor accounts into the pool (see package signin), looks after them,
// and hands out user keys.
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

	"github.com/bayma888/sub2agent/internal/controlplane"
	"github.com/bayma888/sub2agent/internal/signin"
)

// Store is what the portal keeps its accounts and users in;
// controlplane's SQLiteProvider is one.
type Store interface {
	Authenticate(ctx context.Context, bearerToken string) (*controlplane.Principal, error)
	ListAccounts(ctx context.Context) ([]controlplane.AccountSummary, error)
	UpdateAccount(ctx context.Context, id string, in controlplane.UpdateAccountParams) error
	DeleteAccount(ctx context.Context, id string) error
	ListUsers(ctx context.Context) ([]controlplane.UserSummary, error)
	CreateUser(ctx context.Context, name string, allowedAgents []string, dailyBudgetUSD float64) (userID, rawAPIKey string, err error)
	SetUserRole(ctx context.Context, idOrName, role string) error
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
	// (see package dist) beside the portal, so the commands the portal
	// shows work from the address it was opened at.
	Downloads http.Handler
	// PublicURL is the server address the portal's commands name; empty:
	// the address the portal was opened at.
	PublicURL string

	mu       sync.Mutex
	sessions map[string]session
	failures map[string][]time.Time // by client address: failed logins
}

type session struct {
	userID  string
	keyID   string // the key signed in with; revoking it ends the session
	expires time.Time
}

// New makes the portal.
func New(store Store, m *signin.Manager) *Server {
	return &Server{store: store, signin: m, sessions: map[string]session{}, failures: map[string][]time.Time{}}
}

// Handler serves the portal under /admin/.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/{$}", s.page)
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	})
	mux.HandleFunc("GET /admin/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /admin/api/login", s.login)
	mux.HandleFunc("POST /admin/api/logout", s.logout)
	mux.HandleFunc("GET /admin/api/me", s.authed(s.me))
	mux.HandleFunc("GET /admin/api/keys", s.authed(s.keys))
	mux.HandleFunc("POST /admin/api/keys", s.authed(s.createKey))
	mux.HandleFunc("POST /admin/api/keys/{id}/reveal", s.authed(s.revealKey))
	mux.HandleFunc("DELETE /admin/api/keys/{id}", s.authed(s.revokeKey))
	mux.HandleFunc("GET /admin/api/accounts", s.adminOnly(s.accounts))
	mux.HandleFunc("PATCH /admin/api/accounts/{id}", s.adminOnly(s.patchAccount))
	mux.HandleFunc("DELETE /admin/api/accounts/{id}", s.adminOnly(s.deleteAccount))
	mux.HandleFunc("GET /admin/api/signin/methods", s.adminOnly(s.methods))
	mux.HandleFunc("POST /admin/api/signin", s.adminOnly(s.startSignIn))
	mux.HandleFunc("GET /admin/api/signin/{id}", s.adminOnly(s.signInStatus))
	mux.HandleFunc("POST /admin/api/signin/{id}/submit", s.adminOnly(s.submitSignIn))
	mux.HandleFunc("POST /admin/api/signin/{id}/cancel", s.adminOnly(s.cancelSignIn))
	mux.HandleFunc("GET /admin/api/users", s.adminOnly(s.users))
	mux.HandleFunc("POST /admin/api/users", s.adminOnly(s.createUser))
	if s.Downloads != nil {
		for _, p := range []string{"GET /install.sh", "GET /install.ps1", "GET /download/{name}"} {
			mux.Handle(p, s.Downloads)
		}
	}
	return secureHeaders(sameSite(mux))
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
		Key string `json:"key"`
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
	p, err := s.store.Authenticate(r.Context(), strings.TrimSpace(in.Key))
	if err != nil {
		s.mu.Lock()
		s.failures[addr] = append(s.failures[addr], time.Now())
		s.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, "that key isn't valid")
		return
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tok := hex.EncodeToString(b)
	s.mu.Lock()
	for k, v := range s.sessions {
		if time.Now().After(v.expires) {
			delete(s.sessions, k)
		}
	}
	s.sessions[tok] = session{userID: p.UserID, keyID: p.KeyID, expires: time.Now().Add(SessionTTL)}
	delete(s.failures, addr)
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/admin/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secureRequest(r), MaxAge: int(SessionTTL / time.Second)})
	log.Printf("portal: user %s signed in from %s", p.UserID, addr)
	writeJSON(w, map[string]any{"user_id": p.UserID})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/admin/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secureRequest(r), MaxAge: -1})
	writeJSON(w, map[string]any{})
}

type authedHandler func(w http.ResponseWriter, r *http.Request, userID string)

// authed lets through a signed-in user who is still active.
func (s *Server) authed(h authedHandler) http.HandlerFunc { return s.guard(false, h) }

// adminOnly lets through a signed-in user who is an admin now: a role
// taken away takes effect on the next request.
func (s *Server) adminOnly(h authedHandler) http.HandlerFunc { return s.guard(true, h) }

func (s *Server) guard(needAdmin bool, h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(cookieName)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "sign in")
			return
		}
		s.mu.Lock()
		var found session
		ok := false
		for k, v := range s.sessions {
			if subtle.ConstantTimeCompare([]byte(k), []byte(c.Value)) == 1 {
				found, ok = v, true
			}
		}
		s.mu.Unlock()
		if !ok || time.Now().After(found.expires) {
			writeErr(w, http.StatusUnauthorized, "sign in")
			return
		}
		u, err := s.store.User(r.Context(), found.userID)
		if err != nil || u.Status != "active" {
			writeErr(w, http.StatusUnauthorized, "sign in")
			return
		}
		if needAdmin && u.Role != "admin" {
			writeErr(w, http.StatusForbidden, "only an admin may do that")
			return
		}
		h(w, r, found.userID)
	}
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
	writeJSON(w, map[string]any{"user_id": u.ID, "name": u.Name, "role": u.Role, "allowed_agents": agents,
		"daily_budget_usd": u.DailyBudgetUSD, "downloads": s.Downloads != nil, "server_url": s.PublicURL})
}

type keyView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revealable bool       `json:"revealable"`
}

func (s *Server) keys(w http.ResponseWriter, r *http.Request, userID string) {
	list, err := s.store.ListKeys(r.Context(), userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]keyView, 0, len(list))
	for _, k := range list {
		out = append(out, keyView{k.ID, k.Name, k.Prefix, k.CreatedAt, when(k.LastUsedAt), k.Revealable})
	}
	writeJSON(w, map[string]any{"keys": out})
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.Name) > 64 {
		writeErr(w, http.StatusBadRequest, "a key's name is at most 64 characters")
		return
	}
	id, raw, err := s.store.CreateKey(r.Context(), userID, in.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("portal: user %s made key %s", userID, id)
	writeJSON(w, map[string]any{"id": id, "api_key": raw})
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
	s.mu.Lock()
	for k, v := range s.sessions {
		if v.keyID == id {
			delete(s.sessions, k)
		}
	}
	s.mu.Unlock()
	log.Printf("portal: user %s revoked key %s", userID, id)
	writeJSON(w, map[string]any{})
}

func keyOK(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, controlplane.ErrKeyNotFound):
		writeErr(w, http.StatusNotFound, "no such key")
	case errors.Is(err, controlplane.ErrKeyNotStored):
		writeErr(w, http.StatusConflict, "this key was made before keys were kept, so it can't be shown again; make a new one")
	case errors.Is(err, controlplane.ErrLastKey):
		writeErr(w, http.StatusConflict, "that is your last key; make another first")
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
		MaxConcurrency: in.MaxConcurrency, Priority: in.Priority, Text: in.Text})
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

func (s *Server) users(w http.ResponseWriter, r *http.Request, _ string) {
	list, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type view struct {
		ID             string   `json:"id"`
		Name           string   `json:"name"`
		Role           string   `json:"role"`
		Status         string   `json:"status"`
		AllowedAgents  []string `json:"allowed_agents"`
		DailyBudgetUSD float64  `json:"daily_budget_usd"`
	}
	out := make([]view, 0, len(list))
	for _, u := range list {
		out = append(out, view{u.ID, u.Name, u.Role, u.Status, u.AllowedAgents, u.DailyBudgetUSD})
	}
	writeJSON(w, map[string]any{"users": out})
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request, userID string) {
	var in struct {
		Name           string   `json:"name"`
		AllowedAgents  []string `json:"allowed_agents"`
		DailyBudgetUSD float64  `json:"daily_budget_usd"`
		Admin          bool     `json:"admin"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		writeErr(w, http.StatusBadRequest, "a user needs a name")
		return
	}
	if in.DailyBudgetUSD < 0 {
		writeErr(w, http.StatusBadRequest, "the daily budget can't be negative")
		return
	}
	id, key, err := s.store.CreateUser(r.Context(), in.Name, in.AllowedAgents, in.DailyBudgetUSD)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Admin {
		if err := s.store.SetUserRole(r.Context(), id, "admin"); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	log.Printf("admin: user %s created user %s (admin=%v)", userID, id, in.Admin)
	writeJSON(w, map[string]any{"id": id, "api_key": key})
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
