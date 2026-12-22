package workspace

// The portal's HTTP API. The portal has already signed the user in; every
// read and change here is scoped to that user.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/github"
)

type device struct {
	code     string
	interval int
	expires  time.Time
}

type userKey struct{}

// ServeAPI serves one request of a signed-in user. The path is below the
// portal's API root ("/workspaces/...", "/github/...").
func (m *Manager) ServeAPI(w http.ResponseWriter, r *http.Request, userID string) {
	m.routes().ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, userID)))
}

type handler func(r *http.Request, userID string) (any, error)

type liveHandler func(r *http.Request, l *live) (any, error)

func (m *Manager) routes() *http.ServeMux {
	m.routesOnce.Do(func() {
		mux := http.NewServeMux()
		h := func(pattern string, fn handler) {
			mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				user, _ := r.Context().Value(userKey{}).(string)
				r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
				out, err := fn(r, user)
				reply(w, out, err)
			})
		}
		one := func(pattern string, fn liveHandler) {
			h(pattern, func(r *http.Request, user string) (any, error) {
				l, err := m.get(user, r.PathValue("id"))
				if err != nil {
					return nil, err
				}
				return fn(r, l)
			})
		}

		h("GET /workspaces/config", func(r *http.Request, user string) (any, error) {
			p, err := m.store.PrincipalFor(r.Context(), user)
			if err != nil {
				return nil, err
			}
			agents := []string{}
			for _, a := range m.gateway.ACPAgents() {
				if len(p.AllowedAgents) == 0 || slices.Contains(p.AllowedAgents, a) {
					agents = append(agents, a)
				}
			}
			return map[string]any{"enabled": true, "reason": "", "agents": agents, "device_flow": m.cfg.GitHub.ClientID != ""}, nil
		})

		h("GET /github", func(r *http.Request, user string) (any, error) {
			c, err := m.store.GitHubConnectionFor(r.Context(), user)
			if errors.Is(err, controlplane.ErrNotFound) {
				return map[string]any{"connected": false}, nil
			}
			if err != nil {
				return nil, err
			}
			return map[string]any{"connected": true, "login": c.Login, "name": c.Name, "avatar_url": c.AvatarURL, "method": c.Method}, nil
		})
		h("PUT /github/token", func(r *http.Request, user string) (any, error) {
			var in struct {
				Token string `json:"token"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			return m.connect(r.Context(), user, strings.TrimSpace(in.Token), "token")
		})
		h("DELETE /github", func(r *http.Request, user string) (any, error) {
			if err := m.store.DeleteGitHubConnection(r.Context(), user); err != nil {
				return nil, err
			}
			m.reopen(user, "*")
			return map[string]any{}, nil
		})
		h("POST /github/device", func(r *http.Request, user string) (any, error) {
			if m.cfg.GitHub.ClientID == "" {
				return nil, refuse("this server has no GitHub app; paste a token instead")
			}
			d, err := m.github.DeviceStart(r.Context(), m.cfg.GitHub.ClientID)
			if err != nil {
				return nil, refuse("GitHub: %v", err)
			}
			m.mu.Lock()
			m.devices[user] = device{code: d.DeviceCode, interval: max(d.Interval, 5), expires: time.Now().Add(time.Duration(d.ExpiresIn) * time.Second)}
			m.mu.Unlock()
			return map[string]any{"user_code": d.UserCode, "verification_uri": d.VerificationURI, "interval": max(d.Interval, 5), "expires_in": d.ExpiresIn}, nil
		})
		h("POST /github/device/poll", func(r *http.Request, user string) (any, error) {
			m.mu.Lock()
			d, ok := m.devices[user]
			m.mu.Unlock()
			if !ok || time.Now().After(d.expires) {
				return nil, refuse("start the sign-in again")
			}
			token, err := m.github.DevicePoll(r.Context(), m.cfg.GitHub.ClientID, d.code)
			switch {
			case errors.Is(err, github.ErrDevicePending):
				return map[string]any{"status": "pending", "interval": d.interval}, nil
			case errors.Is(err, github.ErrDeviceSlowDown):
				d.interval += 5
				m.mu.Lock()
				m.devices[user] = d
				m.mu.Unlock()
				return map[string]any{"status": "pending", "interval": d.interval}, nil
			case err != nil:
				return nil, refuse("GitHub: %v", err)
			}
			if _, err := m.connect(r.Context(), user, token, "device"); err != nil {
				return nil, err
			}
			m.mu.Lock()
			delete(m.devices, user)
			m.mu.Unlock()
			return map[string]any{"status": "connected", "interval": d.interval}, nil
		})
		h("GET /github/repos", func(r *http.Request, user string) (any, error) {
			c, err := m.store.GitHubConnectionFor(r.Context(), user)
			if err != nil {
				return nil, refuse("connect GitHub first")
			}
			repos, err := m.github.Repos(r.Context(), c.Token, r.URL.Query().Get("q"))
			if err != nil {
				return nil, refuse("GitHub: %v", err)
			}
			if repos == nil {
				repos = []github.Repo{}
			}
			return map[string]any{"repos": repos}, nil
		})
		h("GET /github/repos/{owner}/{repo}/branches", func(r *http.Request, user string) (any, error) {
			c, err := m.store.GitHubConnectionFor(r.Context(), user)
			if err != nil {
				return nil, refuse("connect GitHub first")
			}
			owner, name := r.PathValue("owner"), r.PathValue("repo")
			if !repoPattern.MatchString(owner+"/"+name) || name == "." || name == ".." {
				return nil, controlplane.ErrNotFound
			}
			repo, err := m.github.Repo(r.Context(), c.Token, owner, name)
			if err != nil {
				return nil, refuse("GitHub: %v", err)
			}
			branches, err := m.github.Branches(r.Context(), c.Token, owner, name)
			if err != nil {
				return nil, refuse("GitHub: %v", err)
			}
			if branches == nil {
				branches = []string{}
			}
			return map[string]any{"branches": branches, "default_branch": repo.DefaultBranch}, nil
		})

		h("GET /environments", func(r *http.Request, user string) (any, error) {
			list, err := m.Environments(r.Context(), user)
			return map[string]any{"environments": list, "trusted_hosts": m.trustedHosts}, err
		})
		h("POST /environments", func(r *http.Request, user string) (any, error) {
			var e Environment
			if err := decodeBody(r, &e); err != nil {
				return nil, err
			}
			e.ID = ""
			return m.SaveEnvironment(r.Context(), user, e)
		})
		h("PUT /environments/{id}", func(r *http.Request, user string) (any, error) {
			var e Environment
			if err := decodeBody(r, &e); err != nil {
				return nil, err
			}
			e.ID = r.PathValue("id")
			return m.SaveEnvironment(r.Context(), user, e)
		})
		h("DELETE /environments/{id}", func(r *http.Request, user string) (any, error) {
			return map[string]any{}, m.DeleteEnvironment(r.Context(), user, r.PathValue("id"))
		})

		h("GET /schedules", func(r *http.Request, user string) (any, error) {
			list, err := m.Schedules(r.Context(), user)
			return map[string]any{"schedules": list}, err
		})
		h("POST /schedules", func(r *http.Request, user string) (any, error) {
			var s Schedule
			if err := decodeBody(r, &s); err != nil {
				return nil, err
			}
			s.ID = ""
			return m.SaveSchedule(r.Context(), user, s)
		})
		h("PUT /schedules/{id}", func(r *http.Request, user string) (any, error) {
			var s Schedule
			if err := decodeBody(r, &s); err != nil {
				return nil, err
			}
			s.ID = r.PathValue("id")
			return m.SaveSchedule(r.Context(), user, s)
		})
		h("DELETE /schedules/{id}", func(r *http.Request, user string) (any, error) {
			return map[string]any{}, m.DeleteSchedule(r.Context(), user, r.PathValue("id"))
		})
		h("POST /schedules/{id}/run", func(r *http.Request, user string) (any, error) {
			return m.RunSchedule(context.WithoutCancel(r.Context()), user, r.PathValue("id"))
		})

		h("GET /workspaces", func(r *http.Request, user string) (any, error) {
			list, err := m.List(r.Context(), user, r.URL.Query().Get("archived") == "1")
			return map[string]any{"workspaces": list}, err
		})
		h("POST /workspaces", func(r *http.Request, user string) (any, error) {
			var p NewParams
			if err := decodeBody(r, &p); err != nil {
				return nil, err
			}
			if p.Prompt != "" {
				if err := checkPrompt(p.Prompt, nil); err != nil {
					return nil, err
				}
			}
			return m.Create(r.Context(), user, p)
		})
		one("GET /workspaces/{id}", func(_ *http.Request, l *live) (any, error) { return l.snapshot().view(), nil })
		one("PATCH /workspaces/{id}", func(r *http.Request, l *live) (any, error) {
			var in struct {
				Title          *string `json:"title"`
				Archived       *bool   `json:"archived"`
				Autofix        *bool   `json:"autofix"`
				PermissionMode *string `json:"permission_mode"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			if in.Title != nil && (title(*in.Title) == "") {
				return nil, refuse("write a title")
			}
			if in.PermissionMode != nil && *in.PermissionMode != PermissionAsk && *in.PermissionMode != PermissionAuto {
				return nil, refuse("permission_mode is \"ask\" or \"auto\"")
			}
			if in.Archived != nil && *in.Archived {
				l.Stop()
			}
			w := l.update(func(w *Workspace) {
				if in.Title != nil {
					w.Title = title(*in.Title)
				}
				if in.Archived != nil {
					w.Archived = *in.Archived
				}
				if in.Autofix != nil {
					w.Autofix = *in.Autofix
				}
				if in.PermissionMode != nil {
					w.PermissionMode = *in.PermissionMode
				}
			})
			if in.Autofix != nil && *in.Autofix {
				l.mu.Lock()
				l.autoRounds = 0
				l.mu.Unlock()
				l.findPull(r.Context())
				w = l.snapshot()
			}
			return w.view(), nil
		})
		h("DELETE /workspaces/{id}", func(r *http.Request, user string) (any, error) {
			return map[string]any{}, m.Delete(context.WithoutCancel(r.Context()), user, r.PathValue("id"))
		})
		one("POST /workspaces/{id}/prompt", func(r *http.Request, l *live) (any, error) {
			var in struct {
				Text   string  `json:"text"`
				Images []image `json:"images"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			if err := checkPrompt(in.Text, in.Images); err != nil {
				return nil, err
			}
			if l.snapshot().Archived {
				return nil, refuse("unarchive the session first")
			}
			if l.queueFull() {
				return nil, refuse("too many messages are waiting")
			}
			return map[string]bool{"queued": l.enqueue(prompt{text: in.Text, images: in.Images, source: "user"})}, nil
		})
		one("POST /workspaces/{id}/cancel", func(_ *http.Request, l *live) (any, error) {
			l.Cancel()
			return map[string]any{}, nil
		})
		one("POST /workspaces/{id}/stop", func(_ *http.Request, l *live) (any, error) {
			l.Stop()
			return map[string]any{}, nil
		})
		one("POST /workspaces/{id}/permission", func(r *http.Request, l *live) (any, error) {
			var in struct {
				RequestID string `json:"request_id"`
				OptionID  string `json:"option_id"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			return map[string]any{}, l.Answer(in.RequestID, in.OptionID)
		})
		one("POST /workspaces/{id}/option", func(r *http.Request, l *live) (any, error) {
			var in struct {
				ConfigID string `json:"config_id"`
				Value    any    `json:"value"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			return map[string]any{}, l.Configure(r.Context(), "session/set_config_option", map[string]any{"configId": in.ConfigID, "value": in.Value})
		})
		one("POST /workspaces/{id}/mode", func(r *http.Request, l *live) (any, error) {
			var in struct {
				ModeID string `json:"mode_id"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			return map[string]any{}, l.Configure(r.Context(), "session/set_mode", map[string]any{"modeId": in.ModeID})
		})
		mux.HandleFunc("GET /workspaces/{id}/events", m.events)
		one("GET /workspaces/{id}/diff", func(r *http.Request, l *live) (any, error) { return l.Diff(r.Context()) })
		one("GET /workspaces/{id}/files", func(r *http.Request, l *live) (any, error) {
			entries, err := l.Files(r.URL.Query().Get("path"))
			return map[string]any{"entries": entries}, err
		})
		one("GET /workspaces/{id}/file", func(r *http.Request, l *live) (any, error) { return l.File(r.URL.Query().Get("path")) })
		one("POST /workspaces/{id}/commit", func(r *http.Request, l *live) (any, error) {
			var in struct {
				Message string `json:"message"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			out, err := l.Commit(r.Context(), in.Message)
			return map[string]any{"ok": err == nil, "detail": out}, err
		})
		one("POST /workspaces/{id}/push", func(r *http.Request, l *live) (any, error) {
			out, err := l.Push(r.Context())
			return map[string]any{"ok": err == nil, "detail": out}, err
		})
		one("POST /workspaces/{id}/exec", func(r *http.Request, l *live) (any, error) {
			var in struct {
				Command string `json:"command"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			out, code, cut, err := l.Exec(r.Context(), in.Command)
			return map[string]any{"output": out, "exit_code": code, "truncated": cut}, err
		})
		one("GET /workspaces/{id}/pull", func(r *http.Request, l *live) (any, error) {
			a, ok, err := l.Pull(r.Context())
			if err != nil {
				return nil, err
			}
			out := map[string]any{"pull": nil, "checks": []github.Check{}, "comments": []github.Comment{}}
			if ok {
				out["pull"] = a.Pull
				if a.Checks != nil {
					out["checks"] = a.Checks
				}
				if a.Comments != nil {
					out["comments"] = a.Comments
				}
			}
			return out, nil
		})
		one("POST /workspaces/{id}/pull", func(r *http.Request, l *live) (any, error) {
			var in struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Draft bool   `json:"draft"`
			}
			if err := decodeBody(r, &in); err != nil {
				return nil, err
			}
			p, err := l.CreatePull(r.Context(), in.Title, in.Body, in.Draft)
			return map[string]any{"pull": p}, err
		})
		m.mux = mux
	})
	return m.mux
}

// connect checks a GitHub token and stores it.
func (m *Manager) connect(ctx context.Context, userID, token, method string) (any, error) {
	if token == "" || len(token) > 1000 || strings.ContainsAny(token, "\r\n \x00") {
		return nil, refuse("that is not a token")
	}
	u, err := m.github.User(ctx, token)
	if err != nil {
		return nil, refuse("GitHub did not accept the token: %v", err)
	}
	c := controlplane.GitHubConnection{Token: token, Login: u.Login, Name: u.Name, Email: u.Email, AvatarURL: u.AvatarURL, ID: u.ID, Method: method}
	if err := m.store.SetGitHubConnection(ctx, userID, c); err != nil {
		return nil, err
	}
	m.reopen(userID, "*")
	return map[string]any{"connected": true, "login": c.Login, "name": c.Name, "avatar_url": c.AvatarURL, "method": method}, nil
}

// events streams a workspace's timeline as server-sent events.
func (m *Manager) events(w http.ResponseWriter, r *http.Request) {
	user, _ := r.Context().Value(userKey{}).(string)
	l, err := m.get(user, r.PathValue("id"))
	if err != nil {
		reply(w, nil, err)
		return
	}
	after, _ := strconv.ParseUint(r.URL.Query().Get("after"), 10, 64)
	if v, err := strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64); err == nil {
		after = v
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	wake, done := l.log.subscribe()
	defer done()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	// The browser reconnects on its own; ending the stream now and then has
	// the portal check the sign-in again.
	expire := time.NewTimer(10 * time.Minute)
	defer expire.Stop()
	_, _ = fmt.Fprint(w, "retry: 2000\n\n")
	for {
		for _, e := range l.log.after(after) {
			b, err := json.Marshal(e)
			if err != nil {
				continue
			}
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, b); err != nil {
				return
			}
			after = e.Seq
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-expire.C:
			return
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
		case _, ok := <-wake:
			if !ok {
				return
			}
		}
	}
}

func decodeBody(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return refuse("invalid request")
	}
	return nil
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code, msg := http.StatusInternalServerError, "internal error"
		var ue userError
		switch {
		case errors.As(err, &ue):
			code, msg = http.StatusBadRequest, ue.msg
		case errors.Is(err, controlplane.ErrNotFound):
			code, msg = http.StatusNotFound, "not found"
		case errors.Is(err, controlplane.ErrUnauthorized):
			code, msg = http.StatusUnauthorized, "sign in"
		default:
			log.Printf("sub2agentd: workspaces: %v", err)
		}
		w.WriteHeader(code)
		v = map[string]string{"error": msg}
	}
	_ = json.NewEncoder(w).Encode(v)
}
