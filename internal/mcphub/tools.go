package mcphub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/workspace"
)

// Levels of access, each including the ones before it. An unknown one is
// rank 0, which allows nothing.
var (
	agentLevels   = []string{"", "read", "control", "approve"}
	machineLevels = []string{"", "read", "write", "shell"}
)

func rank(levels []string, level string) int { return max(0, slices.Index(levels, level)) }

type content struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// MarshalJSON: a text block has its text even when that is empty.
func (c content) MarshalJSON() ([]byte, error) {
	if c.Type == "text" {
		return json.Marshal(map[string]string{"type": c.Type, "text": c.Text})
	}
	return json.Marshal(map[string]string{"type": c.Type, "data": c.Data, "mimeType": c.MimeType})
}

type toolResult struct {
	content []content
	failed  bool
}

func text(s string) toolResult    { return toolResult{content: []content{{Type: "text", Text: s}}} }
func failure(s string) toolResult { r := text(s); r.failed = true; return r }

func asJSON(v any) toolResult {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", " ")
	if err := e.Encode(v); err != nil {
		return failure("something went wrong on the server")
	}
	return text(strings.TrimSpace(b.String()))
}

func internalPanic(tool string, p any) { log.Printf("mcp: %s: panic: %v", tool, p) }
func logCall(err error)                { log.Printf("mcp: recording a call: %v", err) }

// call is one tool call under way.
type call struct {
	h      *Hub
	ctx    context.Context
	grant  controlplane.MCPGrant
	target *string // for the record
}

// oops is an error as the external agent may read it.
func (c *call) oops(err error) toolResult {
	if why := workspace.Refusal(err); why != "" {
		return failure(why)
	}
	var p problem
	switch {
	case errors.As(err, &p):
		return failure(string(p))
	case errors.Is(err, controlplane.ErrNotFound):
		return failure("no such session")
	case errors.Is(err, controlplane.ErrUnauthorized):
		return failure("this user's account is disabled")
	case errors.Is(err, context.DeadlineExceeded):
		return failure("that took too long and was stopped")
	case errors.Is(err, context.Canceled):
		return failure("the call was cancelled")
	}
	log.Printf("mcp: tool call: %v", err)
	return failure("something went wrong on the server")
}

type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations"`

	agents, machine int // the rank it needs of either
	run             func(c *call, args json.RawMessage) toolResult
}

func prop(kind, description string) map[string]any {
	return map[string]any{"type": kind, "description": description}
}

func schema(props map[string]any, required ...string) map[string]any {
	out := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

// strict decodes arguments; one that does not exist is an error, so that an
// agent never believes it was obeyed.
func strict(raw json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return problem("the arguments are not valid: " + strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

// with decodes a tool's arguments and runs it.
func with[A any](f func(c *call, a A) (toolResult, error)) func(*call, json.RawMessage) toolResult {
	return func(c *call, raw json.RawMessage) toolResult {
		var a A
		err := strict(raw, &a)
		if err == nil {
			var res toolResult
			if res, err = f(c, a); err == nil {
				return res
			}
		}
		return c.oops(err)
	}
}

var (
	readOnly    = map[string]any{"readOnlyHint": true, "openWorldHint": false}
	changes     = map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true}
	destructive = map[string]any{"readOnlyHint": false, "destructiveHint": true, "openWorldHint": true}
)

type sessionView struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Repo      string `json:"repo,omitempty"`
	Branch    string `json:"branch"`
	Agent     string `json:"agent"`
	Model     string `json:"model,omitempty"`
	Status    string `json:"status"`
	Detail    string `json:"status_detail,omitempty"`
	PullURL   string `json:"pull_url,omitempty"`
	UpdatedAt string `json:"updated_at"`
}

func viewSession(w workspace.Workspace) sessionView {
	return sessionView{ID: w.ID, Title: w.Title, Repo: w.Repo, Branch: w.Branch, Agent: w.Agent, Model: w.Model,
		Status: w.Status, Detail: w.StatusDetail, PullURL: w.PullURL, UpdatedAt: time.Unix(w.UpdatedAt, 0).UTC().Format(time.RFC3339)}
}

const (
	maxSessions = 50
	maxDiff     = 60 << 10
	maxText     = 1 << 20
)

type sessionArg struct {
	SessionID string `json:"session_id"`
}

var sessionID = prop("string", "The session's id, from list_sessions.")

var tools = []*tool{
	{Name: "list_sessions", Title: "List agent sessions", agents: 1, Annotations: readOnly,
		Description: "Lists the user's cloud agent sessions, newest first, and the agents a new session can use. Status is creating, setup, running, waiting (the agent asks something), idle, stopped or error.",
		InputSchema: schema(map[string]any{"archived": prop("boolean", "List the archived sessions instead.")}),
		run: with(func(c *call, a struct {
			Archived bool `json:"archived"`
		}) (toolResult, error) {
			list, err := c.h.Sessions.List(c.ctx, c.grant.UserID, a.Archived)
			if err != nil {
				return toolResult{}, err
			}
			agents, err := c.h.Sessions.AgentsFor(c.ctx, c.grant.UserID)
			if err != nil {
				return toolResult{}, err
			}
			views := []sessionView{}
			for _, w := range list[:min(len(list), maxSessions)] {
				views = append(views, viewSession(w))
			}
			return asJSON(map[string]any{"sessions": views, "total": len(list), "agents": agents}), nil
		})},
	{Name: "read_session", Title: "Read an agent session", agents: 1, Annotations: readOnly,
		Description: "Reads a session's status, conversation and open permission questions. Without \"after\" it gives the latest messages. To follow a session, pass the last \"next\" as \"after\", and wait_seconds to wait until the agent stops working or asks something.",
		InputSchema: schema(map[string]any{"session_id": sessionID,
			"after":        prop("integer", "Only what came after this cursor."),
			"wait_seconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 120, "description": "Wait up to this long for the agent to finish or ask."}}, "session_id"),
		run: with(func(c *call, a struct {
			sessionArg
			After uint64 `json:"after"`
			Wait  int    `json:"wait_seconds"`
		}) (toolResult, error) {
			*c.target = a.SessionID
			if a.Wait < 0 || a.Wait > 120 {
				return toolResult{}, problem("wait_seconds is 0 to 120")
			}
			r, err := c.h.Sessions.ReadRemote(c.ctx, c.grant.UserID, a.SessionID, a.After, time.Duration(a.Wait)*time.Second)
			if err != nil {
				return toolResult{}, err
			}
			return asJSON(struct {
				Session sessionView `json:"session"`
				workspace.Reading
			}{viewSession(r.Session), r}), nil
		})},
	{Name: "session_diff", Title: "Show a session's changes", agents: 1, Annotations: readOnly,
		Description: "Shows what a session changed in its repository, as a diff against the base branch.",
		InputSchema: schema(map[string]any{"session_id": sessionID}, "session_id"),
		run: with(func(c *call, a sessionArg) (toolResult, error) {
			*c.target = a.SessionID
			d, err := c.h.Sessions.DiffRemote(c.ctx, c.grant.UserID, a.SessionID)
			if err != nil {
				return toolResult{}, err
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%s against %s, %d files\n", d.Branch, d.Base, len(d.Files))
			for _, f := range d.Files {
				fmt.Fprintf(&b, "%s %s +%d -%d\n", f.Status, f.Path, f.Additions, f.Deletions)
			}
			patch := d.Patch
			if len(patch) > maxDiff {
				patch, d.Truncated = strings.ToValidUTF8(patch[:maxDiff], ""), true
			}
			b.WriteString("\n" + patch)
			if d.Truncated {
				b.WriteString("\n… the diff is longer than this")
			}
			return text(b.String()), nil
		})},
	{Name: "start_session", Title: "Start an agent session", agents: 2, Annotations: changes,
		Description: "Starts a cloud agent on a task, in one of the user's GitHub repositories or in an empty folder. The agent asks before each action. Answers at once; follow it with read_session.",
		InputSchema: schema(map[string]any{
			"prompt":      prop("string", "The task."),
			"agent":       prop("string", "One of the agents list_sessions names."),
			"repo":        prop("string", "owner/name. Leave out for an empty folder."),
			"base_branch": prop("string", "Default: the repository's default branch."),
			"model":       prop("string", "Default: the agent's own.")}, "prompt", "agent"),
		run: with(func(c *call, a struct {
			Prompt string `json:"prompt"`
			Agent  string `json:"agent"`
			Repo   string `json:"repo"`
			Base   string `json:"base_branch"`
			Model  string `json:"model"`
		}) (toolResult, error) {
			*c.target = strings.TrimSpace(a.Agent + " " + a.Repo)
			w, err := c.h.Sessions.StartRemote(c.ctx, c.grant.UserID, c.grant.ClientName,
				workspace.NewParams{Repo: a.Repo, BaseBranch: a.Base, Agent: a.Agent, Model: a.Model, Prompt: a.Prompt})
			if err != nil {
				return toolResult{}, err
			}
			*c.target = w.ID
			return asJSON(viewSession(w)), nil
		})},
	{Name: "send_message", Title: "Message an agent session", agents: 2, Annotations: changes,
		Description: "Sends a message to a session's agent. It waits its turn when the agent is working. The user sees that it came from you. Answers at once; follow it with read_session.",
		InputSchema: schema(map[string]any{"session_id": sessionID, "text": prop("string", "The message.")}, "session_id", "text"),
		run: with(func(c *call, a struct {
			sessionArg
			Text string `json:"text"`
		}) (toolResult, error) {
			*c.target = a.SessionID
			queued, err := c.h.Sessions.SendRemote(c.ctx, c.grant.UserID, a.SessionID, c.grant.ClientName, a.Text)
			if err != nil {
				return toolResult{}, err
			}
			if queued {
				return text("Sent. It waits until the agent finishes its current turn."), nil
			}
			return text("Sent. The agent is starting on it."), nil
		})},
	{Name: "stop_turn", Title: "Stop an agent's turn", agents: 2, Annotations: destructive,
		Description: "Stops what a session's agent is doing and drops the messages that wait. The session and its files stay.",
		InputSchema: schema(map[string]any{"session_id": sessionID}, "session_id"),
		run: with(func(c *call, a sessionArg) (toolResult, error) {
			*c.target = a.SessionID
			if err := c.h.Sessions.CancelRemote(c.ctx, c.grant.UserID, a.SessionID); err != nil {
				return toolResult{}, err
			}
			return text("Asked the agent to stop."), nil
		})},
	{Name: "answer_question", Title: "Answer an agent's question", agents: 3, Annotations: destructive,
		Description: "Answers one permission question of a session, from read_session's \"questions\". Allowing lets the agent do that action. Only options for this one time can be chosen.",
		InputSchema: schema(map[string]any{"session_id": sessionID,
			"question_id": prop("string", "The question's id."), "option_id": prop("string", "The id of the chosen option.")}, "session_id", "question_id", "option_id"),
		run: with(func(c *call, a struct {
			sessionArg
			Question string `json:"question_id"`
			Option   string `json:"option_id"`
		}) (toolResult, error) {
			*c.target = a.SessionID + " " + a.Option
			if a.Option == "" {
				return toolResult{}, problem("option_id is missing")
			}
			if err := c.h.Sessions.AnswerRemote(c.ctx, c.grant.UserID, a.SessionID, a.Question, a.Option); err != nil {
				return toolResult{}, err
			}
			return text("Answered."), nil
		})},

	{Name: "list_machines", Title: "List machines", machine: 1, Annotations: readOnly,
		Description: "Lists the user's machines you may use: one folder on one computer each, with what is allowed there and whether it is online.",
		InputSchema: schema(map[string]any{}),
		run: with(func(c *call, _ struct{}) (toolResult, error) {
			list, err := c.h.machineList(c.ctx, c.grant.UserID)
			if err != nil {
				return toolResult{}, err
			}
			type view struct {
				ID     string `json:"id"`
				Name   string `json:"name"`
				OS     string `json:"os"`
				Folder string `json:"folder"`
				Level  string `json:"level"`
				Online bool   `json:"online"`
			}
			out := []view{}
			for _, m := range list {
				level := rank(machineLevels, c.grant.Access.Machines[m.ID])
				if level == 0 {
					continue
				}
				if m.Online {
					level = min(level, rank(machineLevels, m.Level))
				}
				out = append(out, view{m.ID, m.Name, m.OS, m.Folder, machineLevels[level], m.Online})
			}
			return asJSON(map[string]any{"machines": out}), nil
		})},
	onMachine("read_file", "Read", "Read a file", 1, readOnly, "Reads a text file (with line numbers, up to 2000 lines) or an image on a machine.",
		map[string]any{"file_path": filePath, "offset": prop("integer", "First line, from 1."), "limit": prop("integer", "Number of lines.")}, "file_path"),
	onMachine("find_files", "Glob", "Find files", 1, readOnly, "Finds files on a machine by a glob pattern such as **/*.go.",
		map[string]any{"pattern": prop("string", "The glob pattern."), "path": prop("string", "Folder to search. Default: the served folder.")}, "pattern"),
	onMachine("search_files", "Grep", "Search in files", 1, readOnly, "Searches file contents on a machine with a regular expression. A machine without ripgrep searches for the pattern as plain text and ignores glob.",
		map[string]any{"pattern": prop("string", "The regular expression."), "path": prop("string", "File or folder to search. Default: the served folder."), "glob": prop("string", "Only files that match this glob.")}, "pattern"),
	onMachine("write_file", "Write", "Write a file", 2, destructive, "Writes a whole file on a machine, replacing what was there. Prefer edit_file for an existing file.",
		map[string]any{"file_path": filePath, "content": prop("string", "The whole new content.")}, "file_path", "content"),
	onMachine("edit_file", "Edit", "Edit a file", 2, destructive, "Replaces a string in a file on a machine. old_string must occur exactly once unless replace_all is true.",
		map[string]any{"file_path": filePath, "old_string": prop("string", "The exact text to replace."), "new_string": prop("string", "What to put there."), "replace_all": prop("boolean", "Replace every occurrence.")}, "file_path", "old_string", "new_string"),
	onMachine("run_command", "Bash", "Run a command", 3, destructive, "Runs a bash command on a machine as the user, starting in the served folder. It stops after 2 minutes unless timeout says otherwise.",
		map[string]any{"command": prop("string", "The command."), "timeout": prop("integer", "Milliseconds, at most 600000."), "description": prop("string", "What it does, in a few words."), "run_in_background": prop("boolean", "Answer at once with a job id for command_output.")}, "command"),
	onMachine("command_output", "BashOutput", "Read a background command", 3, readOnly, "Reads the output and state of a command that run_command started in the background.",
		map[string]any{"job_id": prop("string", "The job's id.")}, "job_id"),
}

var filePath = prop("string", "Path inside the served folder, absolute or relative to it.")

// onMachine is a tool that a machine runs, by its name there.
func onMachine(name, remote, title string, level int, notes map[string]any, description string, props map[string]any, required ...string) *tool {
	props["machine"] = prop("string", "The machine's id, from list_machines. May be left out when there is only one.")
	return &tool{Name: name, Title: title, Description: description, InputSchema: schema(props, required...), Annotations: notes, machine: level,
		run: func(c *call, raw json.RawMessage) toolResult {
			var args map[string]json.RawMessage
			if json.Unmarshal(raw, &args) != nil {
				return failure("the arguments are not valid")
			}
			for k := range args {
				if props[k] == nil {
					return failure(fmt.Sprintf("there is no argument %q", plain(k, 60)))
				}
			}
			for _, k := range required {
				if args[k] == nil {
					return failure(fmt.Sprintf("%s is missing", k))
				}
			}
			var which string
			if v := args["machine"]; v != nil && json.Unmarshal(v, &which) != nil {
				return failure("machine is a string")
			}
			delete(args, "machine")
			res, err := c.onMachine(which, name, remote, level, args)
			if err != nil {
				return c.oops(err)
			}
			return res
		}}
}

// allowed: may this grant use the tool at all?
func (h *Hub) allowed(g controlplane.MCPGrant, t *tool) bool {
	if t.agents > 0 {
		return h.Sessions != nil && rank(agentLevels, g.Access.Agents) >= t.agents
	}
	for _, level := range g.Access.Machines {
		if rank(machineLevels, level) >= t.machine {
			return true
		}
	}
	return false
}

func (h *Hub) toolsFor(g controlplane.MCPGrant) []*tool {
	out := []*tool{}
	for _, t := range tools {
		if h.allowed(g, t) {
			out = append(out, t)
		}
	}
	return out
}

func (h *Hub) tool(g controlplane.MCPGrant, name string) *tool {
	for _, t := range tools {
		if t.Name == name && h.allowed(g, t) {
			return t
		}
	}
	return nil
}
