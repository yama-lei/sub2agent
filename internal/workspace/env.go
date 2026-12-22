package workspace

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

// Network levels of an environment.
const (
	NetworkNone    = "none"    // only the agent and GitHub
	NetworkTrusted = "trusted" // package registries, plus the listed hosts
	NetworkCustom  = "custom"  // the listed hosts
	NetworkFull    = "full"    // any public host
)

// Environment is how a user's workspaces are set up.
type Environment struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Network     string            `json:"network"`
	Hosts       []string          `json:"hosts"`
	Env         map[string]string `json:"env"`
	SetupScript string            `json:"setup_script"`
}

func defaultEnvironment() Environment {
	return Environment{Name: "Default", Network: NetworkTrusted, Hosts: []string{}, Env: map[string]string{}}
}

var (
	envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	envHost = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// reservedEnv are variables the workspace itself sets.
func reservedEnv(k string) bool {
	u := strings.ToUpper(k)
	return u == "HOME" || u == "USER" || u == "SHELL" || strings.HasSuffix(u, "_PROXY") ||
		strings.HasPrefix(u, "LD_") || strings.HasPrefix(u, "GLIBC_") || // engine "none" has no other guard
		strings.HasPrefix(u, "SUB2AGENT") || strings.HasPrefix(u, "GIT_CONFIG")
}

func (e *Environment) check() error {
	e.Name = strings.TrimSpace(e.Name)
	if e.Name == "" || len(e.Name) > 80 {
		return refuse("name the environment (at most 80 characters)")
	}
	switch e.Network {
	case NetworkNone, NetworkTrusted, NetworkCustom, NetworkFull:
	default:
		return refuse("network is \"none\", \"trusted\", \"custom\" or \"full\"")
	}
	hosts := []string{}
	for _, h := range e.Hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if len(h) > 253 || !envHost.MatchString(h) {
			return refuse("%q is not a host name (use example.com or *.example.com)", h)
		}
		hosts = append(hosts, h)
	}
	if len(hosts) > 100 {
		return refuse("at most 100 hosts")
	}
	e.Hosts = hosts
	if e.Env == nil {
		e.Env = map[string]string{}
	}
	if len(e.Env) > 100 {
		return refuse("at most 100 variables")
	}
	for k, v := range e.Env {
		if !envName.MatchString(k) || reservedEnv(k) {
			return refuse("%q cannot be set as a variable", k)
		}
		if len(v) > 32<<10 || strings.ContainsRune(v, 0) {
			return refuse("the value of %s is not valid", k)
		}
	}
	if len(e.SetupScript) > 64<<10 {
		return refuse("the setup script is too long")
	}
	return nil
}

// Environments lists the user's environments.
func (m *Manager) Environments(ctx context.Context, userID string) ([]Environment, error) {
	docs, err := m.store.Docs(ctx, docEnvironment, userID)
	if err != nil {
		return nil, err
	}
	out := []Environment{}
	for _, d := range docs {
		var e Environment
		if json.Unmarshal(d.Body, &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

// environment is one of the user's; "" is the default one.
func (m *Manager) environment(ctx context.Context, userID, id string) (Environment, error) {
	if id == "" {
		return defaultEnvironment(), nil
	}
	list, err := m.Environments(ctx, userID)
	if err != nil {
		return Environment{}, err
	}
	for _, e := range list {
		if e.ID == id {
			return e, nil
		}
	}
	return Environment{}, controlplane.ErrNotFound
}

// SaveEnvironment creates (empty ID) or replaces an environment.
func (m *Manager) SaveEnvironment(ctx context.Context, userID string, e Environment) (Environment, error) {
	if err := e.check(); err != nil {
		return e, err
	}
	if e.ID == "" {
		id, err := controlplane.NewDocID()
		if err != nil {
			return e, err
		}
		e.ID = id
	} else if _, err := m.environment(ctx, userID, e.ID); err != nil {
		return e, err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return e, err
	}
	if err := m.store.PutDoc(ctx, docEnvironment, e.ID, userID, b); err != nil {
		return e, err
	}
	m.reopen(userID, e.ID)
	return e, nil
}

// DeleteEnvironment removes an environment.
func (m *Manager) DeleteEnvironment(ctx context.Context, userID, id string) error {
	if err := m.store.DeleteDoc(ctx, docEnvironment, id, userID); err != nil {
		return err
	}
	m.reopen(userID, id)
	return nil
}

// reopen closes what idle workspaces hold, so their next use takes the
// changed environment (or GitHub connection: id "*").
func (m *Manager) reopen(userID, environmentID string) {
	m.mu.Lock()
	var all []*live
	for _, l := range m.live {
		if l.userID == userID {
			all = append(all, l)
		}
	}
	m.mu.Unlock()
	for _, l := range all {
		if ws := l.snapshot(); environmentID != "*" && ws.EnvironmentID != environmentID {
			continue
		}
		l.mu.Lock()
		busy := l.busy
		l.mu.Unlock()
		if busy {
			continue
		}
		l.stopAgent("its settings changed")
		l.setup.Lock()
		l.mu.Lock()
		// A turn may have started while the old agent was stopping.
		var b *box
		if !l.busy && l.agent == nil {
			b, l.box = l.box, nil
		}
		l.mu.Unlock()
		l.setup.Unlock()
		if b != nil {
			b.close()
		}
	}
}
