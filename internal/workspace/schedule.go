package workspace

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
)

// Schedule starts a workspace with a prompt at the times of a cron
// expression. Nobody is there to answer, so its workspaces approve tool
// calls themselves; the sandbox is what bounds them.
type Schedule struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Cron            string `json:"cron"`
	Prompt          string `json:"prompt"`
	Repo            string `json:"repo"`
	BaseBranch      string `json:"base_branch"`
	Agent           string `json:"agent"`
	Model           string `json:"model"`
	EnvironmentID   string `json:"environment_id"`
	Enabled         bool   `json:"enabled"`
	LastRun         int64  `json:"last_run"`
	NextRun         int64  `json:"next_run"`
	LastWorkspaceID string `json:"last_workspace_id"`
	LastError       string `json:"last_error"`
}

const maxSchedules = 20

// Schedules lists the user's schedules.
func (m *Manager) Schedules(ctx context.Context, userID string) ([]Schedule, error) {
	docs, err := m.store.Docs(ctx, docSchedule, userID)
	if err != nil {
		return nil, err
	}
	out := []Schedule{}
	for _, d := range docs {
		var s Schedule
		if json.Unmarshal(d.Body, &s) == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

func (m *Manager) schedule(ctx context.Context, userID, id string) (Schedule, error) {
	list, err := m.Schedules(ctx, userID)
	if err != nil {
		return Schedule{}, err
	}
	for _, s := range list {
		if s.ID == id {
			return s, nil
		}
	}
	return Schedule{}, controlplane.ErrNotFound
}

func (m *Manager) putSchedule(userID string, s Schedule) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return m.store.PutDoc(context.Background(), docSchedule, s.ID, userID, b)
}

// SaveSchedule creates (empty ID) or replaces a schedule.
func (m *Manager) SaveSchedule(ctx context.Context, userID string, s Schedule) (Schedule, error) {
	m.schedules.Lock()
	defer m.schedules.Unlock()
	c, err := parseCron(s.Cron)
	if err != nil {
		return s, err
	}
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" || len(s.Name) > 80 {
		return s, refuse("name the schedule (at most 80 characters)")
	}
	if strings.TrimSpace(s.Prompt) == "" || len(s.Prompt) > maxPromptBytes {
		return s, refuse("write the prompt to run")
	}
	if !agentPattern.MatchString(s.Agent) || (s.Repo != "" && !repoPattern.MatchString(s.Repo)) ||
		(s.BaseBranch != "" && !validBranch(s.BaseBranch)) {
		return s, refuse("the agent, repository or branch is not valid")
	}
	if s.ID == "" {
		list, err := m.Schedules(ctx, userID)
		if err != nil {
			return s, err
		}
		if len(list) >= maxSchedules {
			return s, refuse("at most %d schedules", maxSchedules)
		}
		if s.ID, err = controlplane.NewDocID(); err != nil {
			return s, err
		}
		s.LastRun, s.LastWorkspaceID = 0, ""
	} else {
		old, err := m.schedule(ctx, userID, s.ID)
		if err != nil {
			return s, err
		}
		s.LastRun, s.LastWorkspaceID = old.LastRun, old.LastWorkspaceID
	}
	s.NextRun, s.LastError = 0, ""
	if s.Enabled {
		if n := c.next(time.Now()); !n.IsZero() {
			s.NextRun = n.Unix()
		}
	}
	return s, m.putSchedule(userID, s)
}

// DeleteSchedule removes a schedule.
func (m *Manager) DeleteSchedule(ctx context.Context, userID, id string) error {
	m.schedules.Lock()
	defer m.schedules.Unlock()
	return m.store.DeleteDoc(ctx, docSchedule, id, userID)
}

// RunSchedule starts a schedule's workspace now.
func (m *Manager) RunSchedule(ctx context.Context, userID, id string) (Workspace, error) {
	m.schedules.Lock()
	defer m.schedules.Unlock()
	s, err := m.schedule(ctx, userID, id)
	if err != nil {
		return Workspace{}, err
	}
	return m.fire(ctx, userID, &s)
}

func (m *Manager) fire(ctx context.Context, userID string, s *Schedule) (Workspace, error) {
	w, err := m.Create(ctx, userID, NewParams{Repo: s.Repo, BaseBranch: s.BaseBranch, Agent: s.Agent, Model: s.Model,
		EnvironmentID: s.EnvironmentID, PermissionMode: PermissionAuto, Prompt: s.Prompt})
	s.LastRun, s.LastError = time.Now().Unix(), ""
	if err != nil {
		s.LastError = err.Error()
	} else {
		s.LastWorkspaceID = w.ID
	}
	if perr := m.putSchedule(userID, *s); err == nil {
		err = perr
	}
	return w, err
}

// runSchedules fires what is due. A time missed while the server was down
// runs once.
func (m *Manager) runSchedules(now time.Time) {
	m.schedules.Lock()
	defer m.schedules.Unlock()
	docs, err := m.store.Docs(m.ctx, docSchedule, "")
	if err != nil {
		log.Printf("workspaces: schedules: %v", err)
		return
	}
	for _, d := range docs {
		var s Schedule
		if json.Unmarshal(d.Body, &s) != nil || !s.Enabled || s.NextRun == 0 || s.NextRun > now.Unix() {
			continue
		}
		c, err := parseCron(s.Cron)
		if err != nil {
			continue
		}
		s.NextRun = 0
		if n := c.next(now); !n.IsZero() {
			s.NextRun = n.Unix()
		}
		if _, err := m.fire(m.ctx, d.UserID, &s); err != nil {
			log.Printf("workspaces: schedule %s: %v", s.ID, err)
		}
	}
}
