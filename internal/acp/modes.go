package acp

import (
	"encoding/json"
	"slices"
	"sync"
)

// Modes follows the permission mode of each session on one connection to an
// agent, from what the agent itself says or confirms. Its zero value is ready.
type Modes struct {
	mu       sync.Mutex
	sessions map[string]string // "" is a mode the agent did not name
	asked    map[string]modeRequest
}

// modeRequest is a request whose answer says something about a mode.
type modeRequest struct{ method, session, mode string }

// modeState is where an agent names a mode: as a mode, as an option, or both.
type modeState struct {
	Modes *struct {
		CurrentModeID string `json:"currentModeId"`
	} `json:"modes"`
	ConfigOptions []struct {
		ID           string          `json:"id"`
		Category     string          `json:"category"`
		CurrentValue json.RawMessage `json:"currentValue"`
	} `json:"configOptions"`
}

// mode returns the mode st names. Two that differ are none.
func (st modeState) mode() (mode string, named bool) {
	if st.Modes != nil {
		mode, named = st.Modes.CurrentModeID, true
	}
	for _, o := range st.ConfigOptions {
		if o.Category != "mode" && (o.Category != "" || o.ID != "mode") {
			continue
		}
		var v string
		_ = json.Unmarshal(o.CurrentValue, &v)
		if named && v != mode {
			return "", true
		}
		mode, named = v, true
	}
	return mode, named
}

// FromClient notes a request on its way to the agent.
func (s *Modes) FromClient(raw []byte) {
	m, err := Parse(raw)
	if err != nil || m.Method == "" || len(m.ID) == 0 {
		return
	}
	switch m.Method {
	case "session/new", "session/load", "session/resume", "session/fork",
		"session/set_mode", "session/set_config_option", "session/close":
	default:
		return
	}
	var p struct {
		SessionID string `json:"sessionId"`
		ModeID    string `json:"modeId"`
	}
	_ = json.Unmarshal(m.Params, &p)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asked == nil {
		s.asked = map[string]modeRequest{}
	}
	s.asked[string(m.ID)] = modeRequest{m.Method, p.SessionID, p.ModeID}
}

// FromAgent takes in a message from the agent.
func (s *Modes) FromAgent(raw []byte) {
	m, err := Parse(raw)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.Method == "session/update" {
		var p struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind          string `json:"sessionUpdate"`
				CurrentModeID string `json:"currentModeId"`
				modeState
			} `json:"update"`
		}
		if json.Unmarshal(m.Params, &p) != nil {
			return
		}
		switch p.Update.Kind {
		case "current_mode_update":
			s.set(p.SessionID, p.Update.CurrentModeID)
		case "config_option_update":
			if mode, named := p.Update.mode(); named {
				s.set(p.SessionID, mode)
			}
		}
		return
	}
	if !m.IsResponse() {
		return
	}
	req, ok := s.asked[string(m.ID)]
	if !ok {
		return
	}
	delete(s.asked, string(m.ID))
	if m.Error != nil {
		return
	}
	var res struct {
		SessionID string `json:"sessionId"`
		modeState
	}
	_ = json.Unmarshal(m.Result, &res)
	mode, named := res.mode()
	switch req.method {
	case "session/close":
		delete(s.sessions, req.session)
	case "session/set_mode":
		s.set(req.session, req.mode)
	case "session/set_config_option":
		if named {
			s.set(req.session, mode)
		}
	default:
		id := res.SessionID
		if id == "" {
			id = req.session
		}
		s.set(id, mode)
	}
}

func (s *Modes) set(session, mode string) {
	if s.sessions == nil {
		s.sessions = map[string]string{}
	}
	s.sessions[session] = mode
}

// AllIn reports whether there is a session and every one is in one of modes.
func (s *Modes) AllIn(modes []string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, mode := range s.sessions {
		if !slices.Contains(modes, mode) {
			return false
		}
	}
	return len(s.sessions) > 0
}
