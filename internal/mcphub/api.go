package mcphub

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

// ServeAPI serves the portal's side under /mcp/: the consent page and the
// Connections page. The portal has checked the user and that the request is
// its own page's.
func (h *Hub) ServeAPI(w http.ResponseWriter, r *http.Request, userID string) {
	path := strings.TrimPrefix(r.URL.Path, "/mcp/")
	kind, id, _ := strings.Cut(path, "/")
	var out any = map[string]any{}
	var err error
	switch r.Method + " " + kind {
	case "GET config":
		out = map[string]any{"enabled": true, "url": h.resource()}
	case "GET authorize":
		out, err = h.askConsent(r, userID)
	case "POST authorize":
		out, err = h.consent(w, r, userID)
	case "GET connections":
		out, err = h.connections(r, userID)
	case "PATCH grants":
		var in struct {
			Access controlplane.MCPAccess `json:"access"`
		}
		if err = readBody(w, r, &in); err == nil {
			if err = h.checkAccess(r, userID, &in.Access); err == nil {
				err = h.Store.UpdateMCPGrant(r.Context(), userID, id, in.Access)
			}
		}
	case "DELETE grants":
		err = h.endGrant(r.Context(), userID, id)
	case "DELETE machines":
		h.mu.Lock()
		online := h.machines[id] != nil && h.machines[id].userID == userID
		h.mu.Unlock()
		if online {
			err = problem("this machine is online; stop \"sub mcp serve\" there first")
		} else {
			err = h.Store.DeleteMCPMachine(r.Context(), userID, id)
		}
	default:
		err = controlplane.ErrNotFound
	}
	var p problem
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, out)
	case errors.As(err, &p):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": string(p)})
	case errors.Is(err, controlplane.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	default:
		internal(w, r.Method+" "+kind, err)
	}
}

func readBody(w http.ResponseWriter, r *http.Request, v any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDocument))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil {
		return problem("that request is not valid")
	}
	return nil
}

// checkAccess refuses levels that do not exist and machines that are not
// the user's, and drops what allows nothing.
func (h *Hub) checkAccess(r *http.Request, userID string, a *controlplane.MCPAccess) error {
	if a.Agents != "" && rank(agentLevels, a.Agents) == 0 {
		return problem("there is no such right")
	}
	list, err := h.Store.MCPMachines(r.Context(), userID)
	if err != nil {
		return err
	}
	mine := map[string]bool{}
	for _, m := range list {
		mine[m.ID] = true
	}
	kept := map[string]string{}
	for id, level := range a.Machines {
		if level == "" {
			continue
		}
		if rank(machineLevels, level) == 0 || !mine[id] {
			return problem("there is no such machine or right")
		}
		kept[id] = level
	}
	a.Machines = kept
	if a.Agents == "" && len(kept) == 0 {
		return problem("choose at least one thing to allow")
	}
	return nil
}

// askConsent describes a request for the consent page.
func (h *Hub) askConsent(r *http.Request, userID string) (any, error) {
	a, err := h.readAuthRequest(r.Context(), r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	if a.refused != "" {
		return map[string]any{"client": a.client.Name, "error": a.why,
			"redirect": h.back(a, url.Values{"error": {a.refused}, "error_description": {a.why}})}, nil
	}
	machines, err := h.machineList(r.Context(), userID)
	if err != nil {
		return nil, err
	}
	host := a.redirect.Host
	if a.redirect.Scheme != "https" && a.redirect.Scheme != "http" {
		host = a.redirect.Scheme + "://" + host
	}
	return map[string]any{"client": a.client.Name, "client_host": a.client.Host, "return_host": host,
		"local": a.redirect.Scheme != "https", "machines": machines, "sessions": h.Sessions != nil}, nil
}

// consent records the user's answer and says where the browser goes next.
func (h *Hub) consent(w http.ResponseWriter, r *http.Request, userID string) (any, error) {
	var in struct {
		Query  string                 `json:"query"`
		Allow  bool                   `json:"allow"`
		Access controlplane.MCPAccess `json:"access"`
	}
	if err := readBody(w, r, &in); err != nil {
		return nil, err
	}
	a, err := h.readAuthRequest(r.Context(), strings.TrimPrefix(in.Query, "?"))
	if err != nil {
		return nil, err
	}
	answer := url.Values{}
	switch {
	case a.refused != "":
		answer.Set("error", a.refused)
		answer.Set("error_description", a.why)
	case !in.Allow:
		answer.Set("error", "access_denied")
		answer.Set("error_description", "the user said no")
	default:
		if in.Access.Agents != "" && h.Sessions == nil {
			return nil, problem("cloud agent sessions are off on this server")
		}
		if err := h.checkAccess(r, userID, &in.Access); err != nil {
			return nil, err
		}
		code, err := h.newCode(&authCode{client: a.client, redirect: a.asked, challenge: a.challenge, userID: userID, access: in.Access})
		if err != nil {
			return nil, err
		}
		answer.Set("code", code)
	}
	return map[string]string{"redirect": h.back(a, answer)}, nil
}

func (h *Hub) connections(r *http.Request, userID string) (any, error) {
	grants, err := h.Store.MCPGrants(r.Context(), userID)
	if err != nil {
		return nil, err
	}
	type view struct {
		ID         string                 `json:"id"`
		Name       string                 `json:"name"`
		Host       string                 `json:"host"`
		Access     controlplane.MCPAccess `json:"access"`
		CreatedAt  time.Time              `json:"created_at"`
		LastUsedAt *time.Time             `json:"last_used_at"`
	}
	views := []view{}
	for _, g := range grants {
		v := view{ID: g.ID, Name: g.ClientName, Access: g.Access, CreatedAt: g.CreatedAt}
		if u, err := url.Parse(g.ClientID); err == nil {
			v.Host = u.Host
		}
		if !g.LastUsedAt.IsZero() {
			v.LastUsedAt = &g.LastUsedAt
		}
		views = append(views, v)
	}
	machines, err := h.machineList(r.Context(), userID)
	if err != nil {
		return nil, err
	}
	calls, err := h.Store.MCPCalls(r.Context(), userID, 100)
	if err != nil {
		return nil, err
	}
	if calls == nil {
		calls = []controlplane.MCPCall{}
	}
	return map[string]any{"url": h.resource(), "sessions": h.Sessions != nil, "grants": views, "machines": machines, "calls": calls}, nil
}
