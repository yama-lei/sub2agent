package admin

import (
	"embed"
	"net/http"
	"strings"
)

// Workspaces is the cloud workspace feature (see package workspace).
type Workspaces interface {
	ServeAPI(w http.ResponseWriter, r *http.Request, userID string)
	Webhook(w http.ResponseWriter, r *http.Request)
}

//go:embed workspace/index.html workspace/app.js workspace/app.css
var workspaceFiles embed.FS

// workspaceRoutes mounts the workspace API under prefix, for signed-in
// users only.
func (s *Server) workspaceRoutes(mux *http.ServeMux, prefix string) {
	h := s.authed(func(w http.ResponseWriter, r *http.Request, userID string) {
		if s.Workspaces == nil {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/workspaces/config") {
				writeJSON(w, map[string]any{"enabled": false, "reason": s.WorkspacesOff, "agents": []string{}, "device_flow": false})
				return
			}
			writeErr(w, http.StatusNotFound, "cloud workspaces are off on this server")
			return
		}
		http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.Workspaces.ServeAPI(w, r, userID)
		})).ServeHTTP(w, r)
	})
	for _, p := range []string{"workspaces", "github", "environments", "schedules"} {
		mux.HandleFunc(prefix+"/"+p, h)
		mux.HandleFunc(prefix+"/"+p+"/", h)
	}
}

func (s *Server) workspacePage(mux *http.ServeMux) {
	serve := func(name, contentType string) http.HandlerFunc {
		body, err := workspaceFiles.ReadFile("workspace/" + name)
		if err != nil {
			panic(err) // embedded at build time
		}
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(body)
		}
	}
	mux.HandleFunc("GET /workspace", serve("index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /workspace/app.js", serve("app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /workspace/app.css", serve("app.css", "text/css; charset=utf-8"))
	mux.HandleFunc("POST /webhooks/github", func(w http.ResponseWriter, r *http.Request) {
		if s.Workspaces == nil {
			http.NotFound(w, r)
			return
		}
		s.Workspaces.Webhook(w, r)
	})
}
