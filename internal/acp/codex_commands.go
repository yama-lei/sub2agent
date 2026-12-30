package acp

import (
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type codexModel struct {
	Model, DisplayName, DefaultReasoningEffort string
	SupportedReasoningEfforts                  []struct{ ReasoningEffort string }
}
type codexSettings struct {
	Model           string
	ReasoningEffort *string
	Plan            bool
	models          []codexModel
	skills          map[string]string
}

func (c *codexSettings) mode() string {
	if c.Plan {
		return "plan"
	}
	return "default"
}
func (c *codexSettings) set(key, value string) bool {
	if key == "mode" && (value == "plan" || value == "default") {
		c.Plan = value == "plan"
		return true
	}
	for _, m := range c.models {
		if key == "model" && value == m.Model {
			c.Model = value
			c.ReasoningEffort = nil
			return true
		}
		if key == "effort" && m.Model == c.Model {
			for _, e := range m.SupportedReasoningEfforts {
				if e.ReasoningEffort == value {
					c.ReasoningEffort = &value
					return true
				}
			}
		}
	}
	return false
}
func (c *codexSettings) options() []map[string]any {
	type choice struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	}
	var opts []map[string]any
	add := func(id, category, name, current string, values []choice) {
		if len(values) > 0 {
			opts = append(opts, map[string]any{"type": "select", "id": id, "category": category, "name": name, "currentValue": current, "options": values})
		}
	}
	var models, levels []choice
	var level string
	for _, m := range c.models {
		models = append(models, choice{m.Model, m.DisplayName})
		if m.Model == c.Model {
			level = m.DefaultReasoningEffort
			if c.ReasoningEffort != nil {
				level = *c.ReasoningEffort
			}
			for _, e := range m.SupportedReasoningEfforts {
				levels = append(levels, choice{e.ReasoningEffort, e.ReasoningEffort})
			}
		}
	}
	add("model", "model", "Model", c.Model, models)
	add("effort", "thought_level", "Effort", level, levels)
	add("mode", "mode", "Mode", c.mode(), []choice{{"plan", "Plan"}, {"default", "Default"}})
	return opts
}
func (b *CodexBridge) setup(thread string, result json.RawMessage) {
	cfg := new(codexSettings)
	var current struct{ CollaborationMode struct{ Mode string } }
	_ = json.Unmarshal(result, &current)
	cfg.Plan = current.CollaborationMode.Mode == "plan"
	if json.Unmarshal(result, cfg) != nil || cfg.Model == "" {
		return
	}
	b.mu.Lock()
	b.settings[thread] = cfg
	b.mu.Unlock()
	b.update(thread, map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []map[string]any{
		{"name": "plan", "description": "Plan mode", "input": map[string]string{"hint": "[task | off]"}},
		{"name": "compact", "description": "Compress context"}, {"name": "review", "description": "Review local changes", "input": map[string]string{"hint": "[instructions]"}},
		{"name": "skills", "description": "List or run skills", "input": map[string]string{"hint": "[name] [task]"}},
		{"name": "mcp", "description": "List MCP tools"}, {"name": "init", "description": "Prepare AGENTS.md"},
	}})
	b.call("model/list", map[string]any{}, func(r *Msg) {
		var catalog struct{ Data []codexModel }
		if r.Error != nil || json.Unmarshal(r.Result, &catalog) != nil {
			return
		}
		b.mu.Lock()
		cfg.models = catalog.Data
		opts := cfg.options()
		b.mu.Unlock()
		b.update(thread, map[string]any{"sessionUpdate": "config_option_update", "configOptions": opts})
	})
}
func (b *CodexBridge) catalog(id json.RawMessage, thread string, skills bool) {
	method := "mcpServerStatus/list"
	if skills {
		method = "skills/list"
	}
	b.call(method, map[string]any{}, func(r *Msg) {
		if r.Error != nil {
			b.reply(&Msg{JSONRPC: "2.0", ID: id, Error: r.Error})
			return
		}
		var result struct {
			Data []struct {
				Name   string
				Tools  map[string]json.RawMessage
				Skills []struct {
					Name, Path, Description string
					Enabled                 bool
				}
			}
		}
		_ = json.Unmarshal(r.Result, &result)
		var lines []string
		paths := map[string]string{}
		for _, d := range result.Data {
			if skills {
				for _, s := range d.Skills {
					if s.Enabled {
						paths[s.Name] = s.Path
						lines = append(lines, "/skills "+s.Name+" — "+s.Description)
					}
				}
			} else if b.Local || d.Name == "remote" {
				for name := range d.Tools {
					lines = append(lines, d.Name+"/"+name)
				}
			}
		}
		if skills {
			b.mu.Lock()
			if c := b.settings[thread]; c != nil {
				c.skills = paths
			}
			b.mu.Unlock()
		}
		sort.Strings(lines)
		if len(lines) == 0 {
			lines = []string{"No entries available."}
		}
		b.update(thread, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": strings.Join(lines, "\n")}})
		b.reply(Response(id, map[string]string{"stopReason": "end_turn"}))
	})
}

func (b *CodexBridge) questions(m *Msg) {
	var p struct {
		ThreadID  string
		Questions []struct {
			ID, Header, Question string
			IsSecret, IsOther    bool
			Options              []struct{ Label, Description string }
		}
	}
	_ = json.Unmarshal(m.Params, &p)
	props := map[string]any{}
	var keys []string
	for _, q := range p.Questions {
		if q.ID == "" || q.IsSecret || slices.Contains(keys, q.ID) {
			keys = nil
			break
		}
		field := map[string]any{"type": "string", "title": q.Header, "description": q.Question}
		// The names that say to the editor that these are questions and
		// belong together.
		name := "question_" + strconv.Itoa(len(keys))
		if len(q.Options) > 0 {
			var options []map[string]string
			for _, o := range q.Options {
				options = append(options, map[string]string{"const": o.Label, "title": o.Label, "description": o.Description})
			}
			field["oneOf"] = options
			if q.IsOther {
				props[name+"_custom"] = map[string]any{"type": "string", "title": "Other"}
			}
		}
		props[name] = field
		keys = append(keys, q.ID)
	}
	p.ThreadID = b.sessionOf(p.ThreadID)
	message := "Please answer these questions"
	if len(p.Questions) == 1 {
		message = p.Questions[0].Question
	}
	answer := func(r *Msg) {
		var result struct {
			Action  string
			Content map[string]string
		}
		answers := map[string]any{}
		if r != nil && r.Error == nil && json.Unmarshal(r.Result, &result) == nil && result.Action == "accept" {
			for i, key := range keys {
				var given []string
				name := "question_" + strconv.Itoa(i)
				for _, name := range []string{name, name + "_custom"} {
					if v, ok := result.Content[name]; ok {
						given = append(given, v)
					}
				}
				if given != nil {
					answers[key] = map[string][]string{"answers": given}
				}
			}
		}
		b.ToAgent(Encode(Response(m.ID, map[string]any{"answers": answers})))
	}
	b.mu.Lock()
	if len(keys) == 0 || b.turns[p.ThreadID] == nil {
		b.mu.Unlock()
		answer(nil)
		return
	}
	b.nextID++
	id := "codex-form-" + strconv.FormatInt(b.nextID, 10)
	b.asks["s:"+id] = answer
	b.mu.Unlock()
	b.reply(Request(json.RawMessage(strconv.Quote(id)), "elicitation/create", map[string]any{"sessionId": p.ThreadID, "mode": "form", "message": message, "requestedSchema": map[string]any{"type": "object", "properties": props}}))
}

func (b *CodexBridge) replay(thread string, result json.RawMessage) {
	var v struct {
		Thread struct {
			ID    string
			Turns []struct {
				Status string
				Items  []struct {
					codexItem
					Content []struct{ Type, Text string }
				}
			}
		}
	}
	if json.Unmarshal(result, &v) != nil || v.Thread.ID != thread {
		return
	}
	emit := func(kind, text string) {
		b.update(thread, map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": text}})
	}
	for _, turn := range v.Thread.Turns {
		for _, item := range turn.Items {
			b.show(func(as codexAgents) []sessionUpdate {
				out := as.item(thread, item.codexItem, false, true)
				if u := item.cutShort(turn.Status); u != nil {
					return append(out, sessionUpdate{thread, u})
				}
				return append(out, as.item(thread, item.codexItem, true, true)...)
			})
			switch item.Type {
			case "agentMessage":
				emit("agent_message_chunk", item.Text)
			case "exitedReviewMode":
				emit("agent_message_chunk", item.Review)
			case "userMessage":
				for _, c := range item.Content {
					if c.Type == "text" {
						emit("user_message_chunk", c.Text)
					}
				}
			}
		}
		if turn.Status == "interrupted" {
			b.update(thread, map[string]any{"sessionUpdate": "session_info_update",
				"_meta": map[string]any{"com.subagent/turn": map[string]any{"stopReason": "cancelled"}}})
		}
	}
}
