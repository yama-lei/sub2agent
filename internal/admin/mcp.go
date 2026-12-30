package admin

import (
	_ "embed"
	"net/http"
	"strings"
)

// MCP is the public MCP endpoint (see package mcphub).
type MCP interface {
	// Public serves the endpoint and its OAuth for other programs, which
	// hold no portal session: the portal's same-site rule is not for them.
	Public() http.Handler
	// ServeAPI serves the signed-in user's side.
	ServeAPI(w http.ResponseWriter, r *http.Request, userID string)
}

//go:embed authorize.html
var authorizeHTML []byte

func (s *Server) mcpRoutes(mux *http.ServeMux, prefix string) {
	mux.HandleFunc(prefix+"/mcp/", s.authed(func(w http.ResponseWriter, r *http.Request, userID string) {
		if s.MCP == nil {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/mcp/config") {
				writeJSON(w, map[string]any{"enabled": false, "reason": s.MCPOff})
				return
			}
			writeErr(w, http.StatusNotFound, "the MCP endpoint is off on this server")
			return
		}
		http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.MCP.ServeAPI(w, r, userID)
		})).ServeHTTP(w, r)
	}))
}

// withMCP puts the public endpoint and the consent page beside the portal.
// The page needs no session to load: the portal's cookie does not come along
// when another site sends the browser here. It signs in by itself.
func (s *Server) withMCP(mux *http.ServeMux, portal http.Handler) http.Handler {
	if s.MCP == nil {
		return portal
	}
	mux.HandleFunc("GET /oauth/authorize", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(authorizeHTML)
	})
	public := s.MCP.Public()
	outer := http.NewServeMux()
	outer.Handle("/", portal)
	for _, p := range []string{"/mcp", "/oauth/token", "/oauth/register", "/oauth/revoke", "/.well-known/"} {
		outer.Handle(p, public)
	}
	return outer
}
