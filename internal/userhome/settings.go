package userhome

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// YOLO is the starting mode of an agent that asks nothing.
const YOLO = "yolo"

// settingsFiles are the settings files read, by agent. omp keeps its own in
// YAML, which is not read here.
var settingsFiles = map[string]string{
	"claude":   ".claude/settings.json",
	"codex":    ".codex/config.toml",
	"pi":       ".pi/agent/settings.json",
	"opencode": ".config/opencode/opencode.json",
	"agy":      ".gemini/antigravity-cli/settings.json",
	"omp":      ".sub2agent/omp.json",
}

// Field is a setting that agents get, for a form. Key is dotted for a
// nested setting.
type Field struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"` // "bool", "enum", "int" or "text"
	Options []string `json:"options,omitempty"`
	Min     int64    `json:"min,omitempty"`
	Hint    string   `json:"hint,omitempty"`
	// Labels name options whose value says too little.
	Labels map[string]string `json:"labels,omitempty"`

	also []string // values taken from a file but not offered
	yolo string   // of the permission mode: the value that means YOLO
}

const defaultMode = "Default starts the agent as it comes. "

var fields = map[string][]Field{
	"claude": {
		{Key: "permissions.defaultMode", Label: "Permission mode", Type: "enum", Options: []string{"default", "acceptEdits", "plan", "auto", "dontAsk", "bypassPermissions"},
			Labels: map[string]string{"default": "Manual (always ask)", "bypassPermissions": "YOLO (--dangerously-skip-permissions)"}, also: []string{"manual"}, yolo: "bypassPermissions",
			Hint: defaultMode + "Shift+Tab switches it in a session."},
		{Key: "model", Label: "Model", Type: "text"},
		{Key: "effortLevel", Label: "Effort", Type: "enum", Options: []string{"low", "medium", "high", "xhigh", "max"}},
		{Key: "alwaysThinkingEnabled", Label: "Always think", Type: "bool"},
		{Key: "autoCompactEnabled", Label: "Compact automatically", Type: "bool"},
		{Key: "autoCompactWindow", Label: "Compact at (tokens)", Type: "int", Min: 100000},
		{Key: "idleCompaction", Label: "Compact while idle", Type: "bool"},
		{Key: "outputStyle", Label: "Output style", Type: "text"},
		{Key: "language", Label: "Language", Type: "text"},
	},
	"codex": {
		{Key: "approval_policy", Label: "Permission mode", Type: "enum", Options: []string{"never"},
			Labels: map[string]string{"never": "YOLO (--yolo)"}, also: []string{"on-request"}, yolo: "never", Hint: defaultMode},
		{Key: "model", Label: "Model", Type: "text"},
		{Key: "model_reasoning_effort", Label: "Reasoning effort", Type: "enum", Options: []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}},
		{Key: "model_verbosity", Label: "Verbosity", Type: "enum", Options: []string{"low", "medium", "high"}},
		{Key: "web_search", Label: "Web search", Type: "enum", Options: []string{"disabled", "cached", "live"}},
		{Key: "model_auto_compact_token_limit", Label: "Compact at (tokens)", Type: "int", Min: 1000},
	},
	"pi": {
		{Key: "approvalMode", Label: "Permission mode", Type: "enum", Options: []string{"yolo"},
			Labels: map[string]string{"yolo": "YOLO"}, yolo: "yolo", Hint: "pi never asks in a terminal. Elsewhere sub2agent asks for it, unless this is YOLO."},
		{Key: "defaultThinkingLevel", Label: "Thinking", Type: "enum", Options: []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}},
		{Key: "compaction.enabled", Label: "Compact automatically", Type: "bool"},
		{Key: "compaction.reserveTokens", Label: "Compact when fewer tokens are free", Type: "int"},
		{Key: "compaction.keepRecentTokens", Label: "Recent tokens to keep", Type: "int"},
	},
	"opencode": {
		{Key: "permission", Label: "Permission mode", Type: "enum", Options: []string{"allow"},
			Labels: map[string]string{"allow": "YOLO"}, also: []string{"ask"}, yolo: "allow", Hint: "By default sub2agent asks about file changes and commands."},
		{Key: "compaction.auto", Label: "Compact automatically", Type: "bool"},
		{Key: "compaction.reserved", Label: "Compact when fewer tokens are free", Type: "int"},
	},
	"agy": {
		{Key: "toolPermission", Label: "Permission mode", Type: "enum", Options: []string{"always-proceed"},
			Labels: map[string]string{"always-proceed": "YOLO (--dangerously-skip-permissions)"}, also: []string{"request-review"}, yolo: "always-proceed", Hint: defaultMode},
	},
	"omp": {
		{Key: "approvalMode", Label: "Permission mode", Type: "enum", Options: []string{"yolo"},
			Labels: map[string]string{"yolo": "YOLO"}, yolo: "yolo", Hint: "By default sub2agent asks about file changes and commands."},
	},
}

// parsed is what one settings file asks for.
type parsed struct {
	settings map[string]any // by dotted key
	mode     string         // YOLO, a mode of Claude Code, or "" for the default
	notes    []string
}

// checkFile validates a file before it is stored.
func checkFile(p string, data []byte) ([]string, error) {
	if len(data) > MaxFile {
		return nil, fmt.Errorf("%s is larger than 1 MiB", p)
	}
	for agent, f := range settingsFiles {
		if p == f {
			out, err := parseSettings(agent, data)
			return out.notes, err
		}
	}
	return nil, nil
}

func decode(agent string, data []byte) (map[string]any, error) {
	m := map[string]any{}
	if len(bytes.TrimSpace(data)) == 0 {
		return m, nil
	}
	if agent == "codex" {
		_, err := toml.Decode(string(data), &m)
		return m, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("it must hold an object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("there is text after the object")
	}
	return m, nil
}

func lookup(m map[string]any, key string) (any, bool) {
	head, rest, nested := strings.Cut(key, ".")
	v, ok := m[head]
	if !ok || !nested {
		return v, ok
	}
	sub, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	return lookup(sub, rest)
}

// value checks v against f and returns it as the drivers write it.
func (f Field) value(agent string, v any) (any, error) {
	if n, ok := v.(json.Number); ok {
		i, err := n.Int64()
		if err != nil {
			return nil, fmt.Errorf("%s must be a whole number", f.Key)
		}
		v = i
	}
	if x, ok := v.(float64); ok && x == math.Trunc(x) && math.Abs(x) < 1<<53 {
		v = int64(x)
	}
	switch f.Type {
	case "bool":
		if _, ok := v.(bool); !ok {
			return nil, fmt.Errorf("%s must be true or false", f.Key)
		}
	case "int":
		if n, ok := v.(int64); !ok || n < f.Min || n > 100_000_000 {
			return nil, fmt.Errorf("%s must be a whole number from %d to 100000000", f.Key, f.Min)
		}
	case "enum":
		if s, ok := v.(string); !ok || !slices.Contains(f.Options, s) && !slices.Contains(f.also, s) {
			return nil, fmt.Errorf("%s must be one of %s", f.Key, strings.Join(f.Options, ", "))
		}
	default:
		// Text settings are ones a project may set too, under the same rule.
		if len(syncpolicy.FilterSafeSettings(agent, map[string]any{f.Key: v})) == 0 {
			return nil, fmt.Errorf("%s has a value that is not allowed", f.Key)
		}
	}
	return v, nil
}

func parseSettings(agent string, data []byte) (parsed, error) {
	out := parsed{settings: map[string]any{}}
	file := settingsFiles[agent]
	m, err := decode(agent, data)
	if err != nil {
		return out, fmt.Errorf("~/%s: %w", file, err)
	}
	fail := func(err error) (parsed, error) { return out, fmt.Errorf("~/%s: %w", file, err) }

	known := map[string]bool{}
	for _, f := range fields[agent] {
		known[f.Key] = true
		v, ok := lookup(m, f.Key)
		if !ok {
			continue
		}
		if v, err = f.value(agent, v); err != nil {
			return fail(err)
		}
		if f.yolo == "" {
			out.settings[f.Key] = v
			continue
		}
		// The mode is for the driver to apply: some of these keys would
		// loosen the server's own lockdown.
		switch {
		case v == f.yolo:
			out.mode = YOLO
		case v == "manual":
			out.mode = "default"
		case agent == "claude":
			out.mode = v.(string)
		}
	}
	if agent == "claude" {
		for _, k := range []string{"ask", "deny"} {
			if v, ok := lookup(m, "permissions."+k); ok && !reflect.DeepEqual(v, []any{}) {
				return fail(fmt.Errorf("permissions.%s cannot be enforced here", k))
			}
		}
	}
	for k, v := range m {
		if k == "$schema" || known[k] {
			continue
		}
		sub, ok := v.(map[string]any)
		nested := ok && slices.ContainsFunc(fields[agent], func(f Field) bool { return strings.HasPrefix(f.Key, k+".") })
		if !nested {
			out.notes = append(out.notes, k+" is not used")
			continue
		}
		for s := range sub {
			if !known[k+"."+s] {
				out.notes = append(out.notes, k+"."+s+" is not used")
			}
		}
	}
	sort.Strings(out.notes)
	return out, nil
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Form is one agent's settings for the portal.
type Form struct {
	Agent  string         `json:"agent"`
	File   string         `json:"file"`
	Fields []Field        `json:"fields"`
	Values map[string]any `json:"values"`
	Notes  []string       `json:"notes"`
	Error  string         `json:"error,omitempty"`
}

// Forms describes the settings of every agent and their present values.
func (h *Home) Forms() ([]Form, error) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	var out []Form
	for _, agent := range []string{"claude", "codex", "agy", "pi", "omp", "opencode"} {
		file := settingsFiles[agent]
		form := Form{Agent: agent, File: file, Fields: fields[agent], Values: map[string]any{}, Notes: []string{}}
		data, err := h.read(file)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if got, err := parseSettings(agent, data); err != nil {
			form.Error = err.Error()
		} else {
			form.Notes = append(form.Notes, got.notes...)
		}
		if m, err := decode(agent, data); err == nil {
			for _, f := range form.Fields {
				if v, ok := lookup(m, f.Key); ok {
					form.Values[f.Key] = v
				}
			}
		}
		out = append(out, form)
	}
	return out, nil
}

// Set changes some settings of an agent's file and leaves the rest of the
// file alone. A nil value removes the key.
func (h *Home) Set(agent string, values map[string]any) ([]string, error) {
	file, ok := settingsFiles[agent]
	if !ok {
		return nil, fmt.Errorf("%s has no settings here", agent)
	}
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	data, err := h.read(file)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	m, err := decode(agent, data)
	if err != nil {
		return nil, fmt.Errorf("~/%s: %w", file, err)
	}
	for _, key := range sortedKeys(values) {
		i := slices.IndexFunc(fields[agent], func(f Field) bool { return f.Key == key })
		if i < 0 {
			return nil, fmt.Errorf("%s is not a setting of %s", key, agent)
		}
		v := values[key]
		if v != nil {
			if v, err = fields[agent][i].value(agent, v); err != nil {
				return nil, err
			}
		}
		if agent == "codex" {
			data = setTOML(data, key, v)
		} else if err := setNested(m, key, v); err != nil {
			return nil, err
		}
	}
	if agent != "codex" {
		if data, err = json.MarshalIndent(m, "", "  "); err != nil {
			return nil, err
		}
		data = append(data, '\n')
	}
	return h.write(file, data)
}

func setNested(m map[string]any, key string, v any) error {
	head, rest, nested := strings.Cut(key, ".")
	if !nested {
		if v == nil {
			delete(m, head)
		} else {
			m[head] = v
		}
		return nil
	}
	sub, ok := m[head].(map[string]any)
	if !ok {
		if m[head] != nil {
			return fmt.Errorf("%s is not an object", head)
		} else if v == nil {
			return nil
		} else {
			sub = map[string]any{}
		}
		m[head] = sub
	}
	if err := setNested(sub, rest, v); err != nil {
		return err
	}
	if len(sub) == 0 {
		delete(m, head)
	}
	return nil
}

var tomlTableRe = regexp.MustCompile(`(?m)^[ \t]*\[`)

// setTOML sets one top-level key, keeping comments and everything else. The
// caller parses the result again, so a file this misreads is refused.
func setTOML(data []byte, key string, v any) []byte {
	top, rest := string(data), ""
	if at := tomlTableRe.FindStringIndex(top); at != nil {
		top, rest = top[:at[0]], top[at[0]:]
	}
	line := ""
	switch x := v.(type) {
	case string:
		b, _ := json.Marshal(x)
		line = key + " = " + string(b) + "\n"
	case int64:
		line = key + " = " + strconv.FormatInt(x, 10) + "\n"
	case bool:
		line = key + " = " + strconv.FormatBool(x) + "\n"
	}
	re := regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(key) + `[ \t]*=.*(\n|$)`)
	if at := re.FindStringIndex(top); at != nil {
		return []byte(top[:at[0]] + line + top[at[1]:] + rest)
	}
	if top != "" && !strings.HasSuffix(top, "\n") {
		top += "\n"
	}
	return []byte(top + line + rest)
}
