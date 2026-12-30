// Package mcphub is the server's public MCP endpoint: other people's agents
// (Claude Code, Cursor, claude.ai) sign in with OAuth, for which this server
// is also the authorization server, and reach what the user allowed of their
// cloud agent sessions and their machines (dev-docs/spec.md §13.20).
package mcphub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/netproxy"
	"github.com/yama-lei/sub2agent/internal/workspace"
)

// Store is what the hub keeps; controlplane's SQLiteProvider is one.
type Store interface {
	Authenticate(ctx context.Context, bearerToken string) (*controlplane.Principal, error)
	PrincipalFor(ctx context.Context, userID string) (*controlplane.Principal, error)
	RegisterMCPClient(ctx context.Context, name string, redirects []string) (controlplane.MCPClient, error)
	MCPClientByID(ctx context.Context, id string) (controlplane.MCPClient, error)
	CreateMCPGrant(ctx context.Context, g controlplane.MCPGrant) (string, controlplane.MCPTokens, error)
	MCPGrantByToken(ctx context.Context, token string) (controlplane.MCPGrant, error)
	RefreshMCPTokens(ctx context.Context, clientID, refresh string) (controlplane.MCPTokens, error)
	MCPGrantOfToken(ctx context.Context, token string) (userID, grantID string, err error)
	MCPGrants(ctx context.Context, userID string) ([]controlplane.MCPGrant, error)
	UpdateMCPGrant(ctx context.Context, userID, id string, a controlplane.MCPAccess) error
	DeleteMCPGrant(ctx context.Context, userID, id string) error
	SaveMCPMachine(ctx context.Context, m controlplane.MCPMachine) error
	MCPMachines(ctx context.Context, userID string) ([]controlplane.MCPMachine, error)
	DeleteMCPMachine(ctx context.Context, userID, id string) error
	RecordMCPCall(ctx context.Context, g controlplane.MCPGrant, c controlplane.MCPCall) error
	MCPCalls(ctx context.Context, userID string, limit int) ([]controlplane.MCPCall, error)
}

// Sessions are the users' cloud agent sessions; workspace.Manager is one.
type Sessions interface {
	List(ctx context.Context, userID string, archived bool) ([]workspace.Workspace, error)
	AgentsFor(ctx context.Context, userID string) ([]string, error)
	ReadRemote(ctx context.Context, userID, id string, after uint64, wait time.Duration) (workspace.Reading, error)
	DiffRemote(ctx context.Context, userID, id string) (workspace.Diff, error)
	StartRemote(ctx context.Context, userID, from string, p workspace.NewParams) (workspace.Workspace, error)
	SendRemote(ctx context.Context, userID, id, from, text string) (queued bool, err error)
	CancelRemote(ctx context.Context, userID, id string) error
	AnswerRemote(ctx context.Context, userID, id, question, option string) error
}

// Options make a Hub.
type Options struct {
	// PublicURL is this server's address, the OAuth issuer.
	PublicURL string
	Store     Store
	// Sessions is nil when cloud workspaces are off.
	Sessions Sessions
	Version  string
	// Proxy is the host's own proxy for fetching client metadata, if any.
	Proxy string
	// ClientAddr says who sent a request, for rate limits.
	ClientAddr func(*http.Request) string
	// Keepalive is how often a machine's connection is pinged.
	Keepalive time.Duration
}

// Hub serves the endpoint.
type Hub struct {
	Options
	fetch *http.Client // client metadata documents

	mu            sync.Mutex
	codes         map[string]*authCode
	documents     map[string]document
	registrations map[string][]time.Time
	running       map[string]map[*runningCall]struct{} // by grant
	machines      map[string]*machine
	closed        bool
}

type runningCall struct{ cancel context.CancelFunc }

// New makes the hub. Tokens cross the network, so the address must be https
// unless it is this computer.
func New(o Options) (*Hub, error) {
	u, err := url.Parse(o.PublicURL)
	if err != nil || o.PublicURL == "" {
		return nil, errors.New("[mcp] needs public_url, the https address of this server")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return nil, fmt.Errorf("[mcp] needs an https public_url, not %s", o.PublicURL)
	}
	if o.Keepalive <= 0 {
		o.Keepalive = 20 * time.Second
	}
	if o.ClientAddr == nil {
		o.ClientAddr = func(r *http.Request) string { return r.RemoteAddr }
	}
	dial, err := netproxy.PublicDialer(o.Proxy)
	if err != nil {
		return nil, err
	}
	return &Hub{Options: o,
		fetch: &http.Client{Timeout: 8 * time.Second,
			Transport:     &http.Transport{DialContext: dial, TLSHandshakeTimeout: 5 * time.Second, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		codes: map[string]*authCode{}, documents: map[string]document{}, registrations: map[string][]time.Time{},
		running: map[string]map[*runningCall]struct{}{}, machines: map[string]*machine{}}, nil
}

// Close ends every machine connection.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	all := make([]*machine, 0, len(h.machines))
	for _, m := range h.machines {
		all = append(all, m)
	}
	h.mu.Unlock()
	for _, m := range all {
		m.close("", "")
	}
}

func (h *Hub) resource() string { return h.PublicURL + "/mcp" }

// Public serves the protocol side, which needs no portal sign-in.
func (h *Hub) Public() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", h.serveMCP)
	mux.HandleFunc("POST /oauth/token", h.token)
	mux.HandleFunc("POST /oauth/register", h.register)
	mux.HandleFunc("POST /oauth/revoke", h.revoke)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", h.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/mcp", h.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", h.serverMetadata)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

// begin makes a call that ending its grant cancels.
func (h *Hub) begin(ctx context.Context, grantID string) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, maxCall)
	c := &runningCall{cancel}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.running[grantID]) >= maxParallel {
		cancel()
		return nil, nil, errors.New("too many calls are running; wait for one to end")
	}
	if h.running[grantID] == nil {
		h.running[grantID] = map[*runningCall]struct{}{}
	}
	h.running[grantID][c] = struct{}{}
	return ctx, func() {
		cancel()
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.running[grantID], c)
		if len(h.running[grantID]) == 0 {
			delete(h.running, grantID)
		}
	}, nil
}

// endGrant deletes a grant and stops what runs under it.
func (h *Hub) endGrant(ctx context.Context, userID, id string) error {
	if err := h.Store.DeleteMCPGrant(ctx, userID, id); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.running[id] {
		c.cancel()
	}
	return nil
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// plain makes a name from outside safe to show: one line, no control or
// direction characters, not long.
func plain(s string, limit int) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r == unicode.ReplacementChar || (!unicode.IsPrint(r) && !unicode.IsSpace(r)) {
			return -1
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit-1]) + "…"
	}
	return s
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func internal(w http.ResponseWriter, what string, err error) {
	log.Printf("mcp: %s: %v", what, err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error", "error_description": "something went wrong on the server"})
}
