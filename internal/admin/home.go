package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/yama-lei/sub2agent/internal/userhome"
)

// importLimit holds a full home in base64.
const importLimit = 96 << 20

// homeRoutes serve every signed-in user their own home (package userhome).
func (s *Server) homeRoutes(mux *http.ServeMux, prefix string) {
	with := func(h func(http.ResponseWriter, *http.Request, *userhome.Home)) http.HandlerFunc {
		return s.authed(func(w http.ResponseWriter, r *http.Request, userID string) {
			if s.Homes == nil {
				writeErr(w, http.StatusNotFound, "agent settings are off: the server has no data_dir")
				return
			}
			home, err := s.Homes.For(userID)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			h(w, r, home)
		})
	}
	mux.HandleFunc("GET "+prefix+"/home", with(homeOverview))
	mux.HandleFunc("GET "+prefix+"/home/file", with(homeFile))
	mux.HandleFunc("PUT "+prefix+"/home/file", with(putHomeFile))
	mux.HandleFunc("DELETE "+prefix+"/home/file", with(deleteHomeFile))
	mux.HandleFunc("PATCH "+prefix+"/home/settings", with(patchHomeSettings))
	mux.HandleFunc("POST "+prefix+"/home/import", with(importHomeFolder))
}

func homeErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, userhome.ErrNotFound) {
		code = http.StatusNotFound
	}
	writeErr(w, code, err.Error())
}

func homeOverview(w http.ResponseWriter, _ *http.Request, home *userhome.Home) {
	files, err := home.List()
	if err != nil {
		homeErr(w, err)
		return
	}
	forms, err := home.Forms()
	if err != nil {
		homeErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"files": files, "settings": forms, "unused": userhome.PluginNotes(files)})
}

func homeFile(w http.ResponseWriter, r *http.Request, home *userhome.Home) {
	data, err := home.Read(r.URL.Query().Get("path"))
	if err != nil {
		homeErr(w, err)
		return
	}
	if !utf8.Valid(data) {
		writeErr(w, http.StatusUnsupportedMediaType, "this is not a text file")
		return
	}
	writeJSON(w, map[string]string{"content": string(data)})
}

func saved(w http.ResponseWriter, notes []string, err error) {
	if err != nil {
		homeErr(w, err)
		return
	}
	if notes == nil {
		notes = []string{}
	}
	writeJSON(w, map[string]any{"notes": notes})
}

func putHomeFile(w http.ResponseWriter, r *http.Request, home *userhome.Home) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	notes, err := home.Write(in.Path, []byte(in.Content))
	saved(w, notes, err)
}

func deleteHomeFile(w http.ResponseWriter, r *http.Request, home *userhome.Home) {
	saved(w, nil, home.Delete(r.URL.Query().Get("path")))
}

func patchHomeSettings(w http.ResponseWriter, r *http.Request, home *userhome.Home) {
	var in struct {
		Agent  string         `json:"agent"`
		Values map[string]any `json:"values"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	notes, err := home.Set(in.Agent, in.Values)
	saved(w, notes, err)
}

func importHomeFolder(w http.ResponseWriter, r *http.Request, home *userhome.Home) {
	var in struct {
		Dir   string            `json:"dir"`
		Files map[string][]byte `json:"files"` // base64
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, importLimit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "the upload doesn't read, or is too large")
		return
	}
	saved(w, nil, home.Import(in.Dir, in.Files))
}
