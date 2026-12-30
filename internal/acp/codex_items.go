package acp

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// How codex's thread items look as ACP tool calls. The Rust bridge
// (client/crates/host/src/codex/items.rs) does the same; both are held to
// testdata/codex_items.json.

type codexItem struct {
	Review     string          `json:"review"`
	Output     string          `json:"aggregatedOutput"`
	Changes    json.RawMessage `json:"changes"`
	Text       string          `json:"text"`
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Status     string          `json:"status"`
	Server     string          `json:"server"`
	Tool       string          `json:"tool"`
	Arguments  json.RawMessage `json:"arguments"`
	Result     json.RawMessage `json:"result"`
	Error      json.RawMessage `json:"error"`
	Query      string          `json:"query"`
	Command    string          `json:"command"`
	ExitCode   *int64          `json:"exitCode"`
	DurationMs *int64          `json:"durationMs"`
	Actions    []codexAction   `json:"commandActions"`
	Action     *struct {
		URL string `json:"url"`
	} `json:"action"`

	// Agents that codex starts.
	Prompt    string   `json:"prompt"`
	Receivers []string `json:"receiverThreadIds"`
	States    map[string]struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"agentsStates"`
	AgentPath   string `json:"agentPath"`
	AgentThread string `json:"agentThreadId"`
	Kind        string `json:"kind"`
}

type codexAction struct {
	Type  string `json:"type"`
	Path  string `json:"path"`
	Query string `json:"query"`
}

type codexChange struct {
	Path string `json:"path"`
	Diff string `json:"diff"`
	Kind struct {
		Type string `json:"type"`
		Move string `json:"move_path"`
	} `json:"kind"`
}

func given(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

func (it *codexItem) endedBadly() bool {
	return it.Status == "failed" || it.Status == "declined" || it.Status == "interrupted" || given(it.Error)
}

// cutShort is the end of an item that a resumed thread still calls running,
// although its turn was interrupted or failed. It is nil for any other item.
func (it *codexItem) cutShort(turn string) map[string]any {
	if it.Status != "inProgress" || turn != "interrupted" && turn != "failed" {
		return nil
	}
	u := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": it.ID, "status": "failed"}
	if turn == "interrupted" {
		u["_meta"] = map[string]any{aboutTool: map[string]any{"stopped": true}}
	}
	return u
}

// sessionUpdate is an update for the editor, and its session.
type sessionUpdate struct {
	session string
	update  map[string]any
}

// codexAgents are the agents that codex started, by thread. Codex runs each
// in a thread of its own; the editor sees them inside the call that started
// them.
type codexAgents map[string]*codexAgent

type codexAgent struct {
	session string
	call    string // the call that started it
	parent  string // the outermost of those: agents do not nest any further on screen
	// Its last message, which is its result if nothing follows.
	saidID, said string
	done         bool
}

func (a *codexAgent) say() []sessionUpdate {
	if a.said == "" {
		return nil
	}
	u := map[string]any{
		"sessionUpdate": "agent_message_chunk", "messageId": a.saidID,
		"content": map[string]string{"type": "text", "text": a.said},
		"_meta":   map[string]any{aboutTool: map[string]any{"parent": a.parent}},
	}
	a.said = ""
	return []sessionUpdate{{a.session, u}}
}

func (a *codexAgent) end(failed bool, message string) []sessionUpdate {
	if a.done {
		return nil
	}
	a.done = true
	if a.said != "" {
		message, a.said = a.said, ""
	}
	u := map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": a.call, "status": "completed"}
	if failed {
		u["status"] = "failed"
	}
	if message != "" {
		u["content"] = []any{textContent(message)}
	}
	return []sessionUpdate{{a.session, u}}
}

// session is where the user sees this thread.
func (as codexAgents) session(thread string) string {
	if a := as[thread]; a != nil {
		return a.session
	}
	return thread
}

// message takes a complete message of an agent.
func (a *codexAgent) message(it codexItem) []sessionUpdate {
	if it.ID == "" || it.Text == "" {
		return nil
	}
	before := a.say()
	a.saidID, a.said = it.ID, it.Text
	return before
}

// item shows a tool-like item. In a replay agents are over with their call.
func (as codexAgents) item(thread string, it codexItem, done, replay bool) []sessionUpdate {
	if a := as[it.AgentThread]; a != nil && it.Type == "subAgentActivity" && (it.Kind == "completed" || it.Kind == "interrupted") {
		return a.end(it.Kind != "completed", "")
	}
	session, inside := as.session(thread), as[thread]
	running, known := as.started(thread, session, it, done, replay)
	u := codexToolUpdate(it, done)
	if u == nil || known {
		return nil
	}
	if running {
		u["status"] = "in_progress"
	}
	var out []sessionUpdate
	if inside != nil {
		out = inside.say()
		meta, _ := u["_meta"].(map[string]any)
		if meta == nil {
			meta = map[string]any{aboutTool: map[string]any{}}
			u["_meta"] = meta
		}
		meta[aboutTool].(map[string]any)["parent"] = inside.parent
	}
	out = append(out, sessionUpdate{session, u})
	if !done {
		return out
	}
	// Codex tells of the others when it has waited for them or closed them.
	var threads []string
	for thread := range it.States {
		threads = append(threads, thread)
	}
	slices.Sort(threads)
	for _, thread := range threads {
		a, state := as[thread], it.States[thread]
		if a == nil {
			continue
		}
		switch state.Status {
		case "completed", "shutdown":
			out = append(out, a.end(false, state.Message)...)
		case "errored", "interrupted", "notFound":
			out = append(out, a.end(true, state.Message)...)
		}
	}
	return out
}

// started remembers an agent that this item starts. It is running if it goes
// on after the call, and known if the item tells nothing new.
func (as codexAgents) started(thread, session string, it codexItem, done, replay bool) (running, known bool) {
	var threads []string
	switch it.Type {
	case "collabAgentToolCall":
		if it.Tool == "spawnAgent" && done && !it.endedBadly() {
			threads = it.Receivers
		}
	case "subAgentActivity":
		if it.Kind != "started" {
			return false, true
		}
		// Codex tells it twice: at the start and the end of the item.
		if a := as[it.AgentThread]; a != nil && (a.call != it.ID || done) {
			return false, true
		}
		threads = []string{it.AgentThread}
	}
	if replay || len(threads) == 0 || it.ID == "" {
		return false, false
	}
	parent := it.ID
	if a := as[thread]; a != nil {
		parent = a.parent
	}
	for _, t := range threads {
		as[t] = &codexAgent{session: session, call: it.ID, parent: parent}
	}
	return true, false
}

const aboutTool = "com.subagent/tool"

func textContent(text string) map[string]any {
	return map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": text}}
}

// codexToolUpdate renders a tool-like thread item as an ACP tool call.
func codexToolUpdate(it codexItem, done bool) map[string]any {
	if it.ID == "" {
		return nil
	}
	about := map[string]any{}
	var title, kind string
	var input any
	var content, locations []any
	switch it.Type {
	case "mcpToolCall", "dynamicToolCall":
		title, kind = it.Tool, toolKind(it.Tool)
		if it.Tool != "" {
			about["name"] = it.Tool
		}
		if it.Server != "" {
			about["name"] = "mcp__" + it.Server + "__" + it.Tool
			if it.Server != "remote" {
				title = it.Server + "/" + it.Tool
			}
		}
		if given(it.Arguments) {
			input = it.Arguments
		}
		content = it.resultText()
	case "webSearch":
		title, kind, input = "Web search: "+it.Query, "fetch", map[string]string{"query": it.Query}
		if it.Action != nil && it.Action.URL != "" {
			title, input = "Fetch "+it.Action.URL, map[string]string{"url": it.Action.URL}
		}
	case "commandExecution":
		title = unwrapShell(it.Command)
		kind, input = it.looked()
	case "contextCompaction":
		title, kind = "Compress context", "other"
	case "fileChange":
		about["name"] = "apply_patch"
		var changes []codexChange
		_ = json.Unmarshal(it.Changes, &changes)
		title, kind = changeTitle(changes), "edit"
		for _, c := range changes {
			for _, h := range c.hunks() {
				path := c.Path
				if c.Kind.Type == "update" && c.Kind.Move != "" {
					path = c.Kind.Move
				}
				var old any
				if h.old != nil {
					old = h.old.String()
				}
				content = append(content, map[string]any{"type": "diff", "path": path, "oldText": old, "newText": h.new.String()})
				locations = append(locations, map[string]any{"path": path, "line": h.line})
			}
		}
	case "collabAgentToolCall":
		about["name"], kind = it.Tool, "other"
		switch it.Tool {
		case "spawnAgent":
			about["subagent"] = true
			title = agentTitle(it.Prompt)
		case "sendInput":
			title = "Message to an agent"
		case "resumeAgent":
			title = "Resume an agent"
		case "wait":
			title = "Wait for agents"
		case "closeAgent":
			title = "Close an agent"
		default:
			title = it.Tool
		}
		if it.Prompt != "" {
			input = map[string]string{"prompt": it.Prompt}
		}
	case "subAgentActivity":
		about["subagent"] = true
		title, kind = it.AgentPath, "other"
	default:
		return nil
	}
	if it.ExitCode != nil {
		about["exitCode"] = *it.ExitCode
	}
	if it.DurationMs != nil {
		about["durationMs"] = *it.DurationMs
	}
	if done && it.Status == "declined" {
		about["rejected"] = true
	}
	u := map[string]any{"sessionUpdate": "tool_call", "toolCallId": it.ID, "status": "in_progress"}
	if done {
		u["sessionUpdate"], u["status"] = "tool_call_update", "completed"
		if it.endedBadly() {
			u["status"] = "failed"
		}
	}
	// Codex knows what it searched for only in the end, and may tell of an
	// agent only then.
	if !done || it.Type == "webSearch" || it.Type == "subAgentActivity" {
		u["title"], u["kind"] = title, kind
		if input != nil {
			u["rawInput"] = input
		}
	}
	if len(about) > 0 {
		u["_meta"] = map[string]any{aboutTool: about}
	}
	if len(content) > 0 {
		u["content"] = content
	}
	if len(locations) > 0 {
		u["locations"] = locations
	}
	if !done {
		return u
	}
	switch {
	case given(it.Result):
		u["rawOutput"] = it.Result
	case given(it.Error):
		u["rawOutput"] = it.Error
	case it.Output != "":
		u["rawOutput"] = it.Output
	case given(it.Changes) && len(content) == 0:
		u["rawOutput"] = it.Changes
	}
	return u
}

var shellWrapper = regexp.MustCompile(`^(?:/\S*/)?(?:ba|z)?sh -l?c `)

// unwrapShell is the command that Codex runs as `/bin/bash -lc '<command>'`.
// Anything but one plainly quoted word after the option stays as it is.
func unwrapShell(command string) string {
	rest := command[len(shellWrapper.FindString(command)):]
	if len(rest) == len(command) {
		return command
	}
	var inner strings.Builder
	quote := byte(0)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c == quote:
			quote = 0
		case quote == '\'':
			inner.WriteByte(c)
		case c == '\\' && i+1 < len(rest) && (quote == 0 || strings.IndexByte("$`\"\\", rest[i+1]) >= 0):
			i++
			inner.WriteByte(rest[i])
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case c == '$' || c == '`' || quote == 0 && strings.IndexByte(" \t\n|&;<>()*?[#~", c) >= 0:
			return command
		default:
			inner.WriteByte(c)
		}
	}
	if quote != 0 || inner.Len() == 0 {
		return command
	}
	return inner.String()
}

// looked is the kind and input of a command. One that does nothing but look
// at one thing is shown as that.
func (it *codexItem) looked() (string, map[string]string) {
	input := map[string]string{"command": unwrapShell(it.Command)}
	if len(it.Actions) != 1 {
		return "execute", input
	}
	a := it.Actions[0]
	kind := "search"
	switch {
	case a.Type == "read" && a.Path != "":
		kind = "read"
	case a.Type == "listFiles", a.Type == "search" && a.Query != "":
	default:
		return "execute", input
	}
	if a.Path != "" {
		input["path"] = a.Path
	}
	if a.Query != "" {
		input["query"] = a.Query
	}
	return kind, input
}

// resultText is what an MCP tool returned, or why it failed.
func (it *codexItem) resultText() []any {
	var failure struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(it.Error, &failure) == nil && failure.Message != "" {
		return []any{textContent(failure.Message)}
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(it.Result, &result)
	var texts []any
	for _, c := range result.Content {
		if c.Type == "text" {
			texts = append(texts, textContent(c.Text))
		}
	}
	return texts
}

func agentTitle(prompt string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	first = strings.TrimSuffix(first, "\r")
	if first == "" {
		return "Start an agent"
	}
	if utf8.RuneCountInString(first) > 60 {
		return string([]rune(first)[:59]) + "…"
	}
	return first
}

func changeTitle(changes []codexChange) string {
	if len(changes) == 0 {
		return "Edit files"
	}
	if len(changes) > 1 {
		return fmt.Sprintf("Edit %d files", len(changes))
	}
	c := changes[0]
	switch {
	case c.Kind.Type == "add":
		return "Write " + c.Path
	case c.Kind.Type == "delete":
		return "Delete " + c.Path
	case c.Kind.Move != "":
		return "Move " + c.Path + " to " + c.Kind.Move
	}
	return "Edit " + c.Path
}

// codexHunk is a changed part of a file. old is nil for a new file.
type codexHunk struct {
	line int
	old  *strings.Builder
	new  strings.Builder
}

func (c codexChange) hunks() []*codexHunk {
	switch c.Kind.Type {
	// These come as the content of the file.
	case "add":
		h := &codexHunk{line: 1}
		h.new.WriteString(c.Diff)
		return []*codexHunk{h}
	case "delete":
		h := &codexHunk{line: 1, old: new(strings.Builder)}
		h.old.WriteString(c.Diff)
		return []*codexHunk{h}
	}
	return unifiedHunks(c.Diff)
}

// unifiedHunks reads the changed parts in a unified diff.
func unifiedHunks(diff string) []*codexHunk {
	var hunks []*codexHunk
	// How many lines the current part still has, before and after the change.
	before, after := 0, 0
	last := byte(' ')
	for _, line := range strings.SplitAfter(diff, "\n") {
		if line == "" {
			continue
		}
		if before <= 0 && after <= 0 {
			if first, old, new, ok := hunkPlaces(line); ok {
				before, after = old, new
				hunks = append(hunks, &codexHunk{line: max(first, 1), old: &strings.Builder{}})
				continue
			}
			if line[0] != '\\' {
				continue
			}
		}
		if len(hunks) == 0 {
			continue
		}
		h := hunks[len(hunks)-1]
		sign, body := line[0], line
		switch sign {
		case '\\':
			// "No newline at end of file" is about the line before.
			if last != '+' {
				trimNewline(h.old)
			}
			if last != '-' {
				trimNewline(&h.new)
			}
			continue
		case ' ', '-', '+':
			body = line[1:]
		}
		if sign != '+' {
			h.old.WriteString(body)
			before--
		}
		if sign != '-' {
			h.new.WriteString(body)
			after--
		}
		last = sign
	}
	return hunks
}

func trimNewline(b *strings.Builder) {
	s := strings.TrimSuffix(b.String(), "\n")
	b.Reset()
	b.WriteString(s)
}

// hunkPlaces reads "@@ -1,2 +3,4 @@": the first line after the change, and
// the number of lines on both sides.
func hunkPlaces(line string) (first, before, after int, ok bool) {
	rest, ok := strings.CutPrefix(line, "@@ ")
	if !ok {
		return 0, 0, 0, false
	}
	side := func(part, sign string) (first, count int, ok bool) {
		part, ok = strings.CutPrefix(part, sign)
		if !ok {
			return 0, 0, false
		}
		at, n, both := strings.Cut(part, ",")
		count = 1
		first, err := strconv.Atoi(at)
		if err == nil && both {
			count, err = strconv.Atoi(n)
		}
		return first, count, err == nil && first >= 0 && count >= 0
	}
	parts := strings.Split(rest, " ")
	if len(parts) < 2 {
		return 0, 0, 0, false
	}
	_, before, okOld := side(parts[0], "-")
	first, after, okNew := side(parts[1], "+")
	return first, before, after, okOld && okNew
}
