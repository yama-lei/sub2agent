package userhome

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// PermissionsFile applies to every agent.
const PermissionsFile = ".sub2agent/permissions.json"

// settingsFiles are the settings files read, by agent. "all" is PermissionsFile.
var settingsFiles = map[string]string{
	"claude":   ".claude/settings.json",
	"codex":    ".codex/config.toml",
	"pi":       ".pi/agent/settings.json",
	"opencode": ".config/opencode/opencode.json",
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
}

var actions = []string{"ask", "allow", "deny"}

var fields = map[string][]Field{
	"all": {
		{Key: "edit", Label: "File changes", Type: "enum", Options: actions, Hint: "Write, Edit and apply_patch."},
		{Key: "shell", Label: "Shell commands", Type: "enum", Options: actions, Hint: "Bash and every other tool that is not read-only."},
	},
	"claude": {
		{Key: "permissions.defaultMode", Label: "Permission mode", Type: "enum", Options: []string{"default", "acceptEdits", "plan", "auto", "bypassPermissions"},
			Hint: "default asks about file changes and commands. In auto a classifier of Claude Code decides instead of you. bypassPermissions stops asking. Your machine's own policy still applies."},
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
		{Key: "approval_policy", Label: "Approvals", Type: "enum", Options: []string{"on-request", "never"},
			Hint: "never stops asking about file changes and commands. on-request asks for each."},
		{Key: "model", Label: "Model", Type: "text"},
		{Key: "model_reasoning_effort", Label: "Reasoning effort", Type: "enum", Options: []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"}},
		{Key: "model_verbosity", Label: "Verbosity", Type: "enum", Options: []string{"low", "medium", "high"}},
		{Key: "web_search", Label: "Web search", Type: "enum", Options: []string{"disabled", "cached", "live"}},
		{Key: "model_auto_compact_token_limit", Label: "Compact at (tokens)", Type: "int", Min: 1000},
	},
	"pi": {
		{Key: "defaultThinkingLevel", Label: "Thinking", Type: "enum", Options: []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}},
		{Key: "compaction.enabled", Label: "Compact automatically", Type: "bool"},
		{Key: "compaction.reserveTokens", Label: "Compact when fewer tokens are free", Type: "int"},
		{Key: "compaction.keepRecentTokens", Label: "Recent tokens to keep", Type: "int"},
	},
	"opencode": {
		{Key: "permission.edit", Label: "File changes", Type: "enum", Options: actions},
		{Key: "permission.bash", Label: "Shell commands", Type: "enum", Options: actions},
		{Key: "compaction.auto", Label: "Compact automatically", Type: "bool"},
		{Key: "compaction.reserved", Label: "Compact when fewer tokens are free", Type: "int"},
	},
}

// Permissions says what to do before a tool that changes files or runs
// commands: "ask", "allow", "deny", or "" when the user did not say. "auto"
// leaves it to Claude Code's classifier.
type Permissions struct {
	Edit  string `json:"edit"`
	Shell string `json:"shell"`
}

// over puts a more specific setting over p. A deny in either stays.
func (p Permissions) over(q Permissions) Permissions {
	pick := func(general, own string) string {
		if own == "" || general == "deny" {
			return general
		}
		return own
	}
	return Permissions{Edit: pick(p.Edit, q.Edit), Shell: pick(p.Shell, q.Shell)}
}

// parsed is what one settings file asks for.
type parsed struct {
	settings map[string]any // by dotted key
	perms    Permissions
	mode     string // Claude Code's "plan" or "auto"
	notes    []string
}

// checkFile validates a file before it is stored.
func checkFile(p string, data []byte) ([]string, error) {
	if len(data) > MaxFile {
		return nil, fmt.Errorf("%s is larger than 1 MiB", p)
	}
	if p == PermissionsFile {
		out, err := parseSettings("all", data)
		return out.notes, err
	}
	for agent, f := range settingsFiles {
		if p == f {
			out, err := parseSettings(agent, data)
			return out.notes, err
		}
	}
	return nil, nil
}

func fileFor(agent string) (string, bool) {
	if agent == "all" {
		return PermissionsFile, true
	}
	f, ok := settingsFiles[agent]
	return f, ok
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
		if s, ok := v.(string); !ok || !slices.Contains(f.Options, s) {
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
	file, _ := fileFor(agent)
	m, err := decode(agent, data)
	if err != nil {
		return out, fmt.Errorf("~/%s: %w", file, err)
	}
	fail := func(err error) (parsed, error) { return out, fmt.Errorf("~/%s: %w", file, err) }

	// Permissions have their own shapes; the rest is one value per key.
	permKey := map[string]string{"claude": "permissions", "opencode": "permission"}[agent]
	known := map[string]bool{}
	for _, f := range fields[agent] {
		known[f.Key] = true
		if permKey != "" && strings.HasPrefix(f.Key, permKey+".") {
			continue
		}
		v, ok := lookup(m, f.Key)
		if !ok {
			continue
		}
		if v, err = f.value(agent, v); err != nil {
			return fail(err)
		}
		out.settings[f.Key] = v
	}
	switch agent {
	case "all":
		out.perms.Edit, _ = out.settings["edit"].(string)
		out.perms.Shell, _ = out.settings["shell"].(string)
	case "codex":
		if v, ok := out.settings["approval_policy"]; ok {
			delete(out.settings, "approval_policy")
			out.perms = Permissions{Edit: "ask", Shell: "ask"}
			if v == "never" {
				out.perms = Permissions{Edit: "allow", Shell: "allow"}
			}
		}
	case "claude":
		err = out.claudePermissions(m["permissions"])
	case "opencode":
		err = out.opencodePermissions(m["permission"])
	}
	if err != nil {
		return fail(err)
	}
	for k, v := range m {
		if k == permKey || k == "$schema" || known[k] {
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

// claudeRule reads a rule that names a whole tool.
func claudeRule(rule string) (class string) {
	rule = strings.TrimSuffix(strings.TrimPrefix(rule, "mcp__remote__"), "(*)")
	switch rule {
	case "Bash", "PowerShell":
		return "shell"
	case "Edit":
		return "edit"
	}
	return ""
}

func (p *parsed) claudePermissions(v any) error {
	if v == nil {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return errors.New("permissions must be an object")
	}
	if mode, ok := m["defaultMode"]; ok {
		switch mode {
		case "default", "manual":
			p.perms = Permissions{Edit: "ask", Shell: "ask"}
		case "acceptEdits":
			p.perms = Permissions{Edit: "allow", Shell: "ask"}
		case "bypassPermissions":
			p.perms = Permissions{Edit: "allow", Shell: "allow"}
		case "plan":
			p.mode = "plan"
		case "auto":
			p.mode, p.perms = "auto", Permissions{Edit: "auto", Shell: "auto"}
		default:
			return errors.New("permissions.defaultMode must be one of default, acceptEdits, plan, auto, bypassPermissions")
		}
	}
	for _, action := range []string{"allow", "ask", "deny"} {
		raw, ok := m[action]
		if !ok {
			continue
		}
		rules, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("permissions.%s must be a list", action)
		}
		for _, r := range rules {
			rule, ok := r.(string)
			if !ok {
				return fmt.Errorf("permissions.%s must hold text", action)
			}
			class := claudeRule(rule)
			// Restricting Write alone restricts all file changes; allowing
			// it alone must not allow more than it says.
			if class == "" && action != "allow" && claudeRule(strings.Replace(rule, "Write", "Edit", 1)) == "edit" {
				class = "edit"
			}
			switch {
			case class == "edit":
				p.perms.Edit = action
			case class == "shell":
				p.perms.Shell = action
			case action == "allow":
				p.notes = append(p.notes, "permissions.allow: "+rule+" is not used; only Edit and Bash as a whole can be allowed")
			default:
				return fmt.Errorf("permissions.%s: %s cannot be enforced here; only Edit, Write and Bash as a whole can", action, rule)
			}
		}
	}
	for k := range m {
		if !slices.Contains([]string{"defaultMode", "allow", "ask", "deny"}, k) {
			p.notes = append(p.notes, "permissions."+k+" is not used")
		}
	}
	return nil
}

func (p *parsed) opencodePermissions(v any) error {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		v = map[string]any{"*": x}
	}
	m, ok := v.(map[string]any)
	if !ok {
		return errors.New("permission must be an action or an object")
	}
	for _, k := range append([]string{"*"}, sortedKeys(m)...) {
		raw, ok := m[k]
		if !ok || (k == "*" && p.perms != Permissions{}) {
			continue
		}
		action, plain := raw.(string)
		if plain && !slices.Contains(actions, action) {
			return fmt.Errorf("permission.%s must be one of %s", k, strings.Join(actions, ", "))
		}
		switch {
		case plain && k == "*":
			p.perms = Permissions{Edit: action, Shell: action}
		case plain && k == "edit":
			p.perms.Edit = action
		case plain && k == "bash":
			p.perms.Shell = action
		case plain && action == "allow":
			p.notes = append(p.notes, "permission."+k+" is not used")
		default:
			return fmt.Errorf("permission.%s cannot be enforced here; only edit and bash as a whole can", k)
		}
	}
	return nil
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
	for _, agent := range []string{"all", "claude", "codex", "pi", "opencode"} {
		file, _ := fileFor(agent)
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
	file, ok := fileFor(agent)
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
		if s, isText := m[head].(string); isText && head == "permission" {
			sub = map[string]any{"*": s} // opencode's short form
		} else if m[head] != nil {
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
