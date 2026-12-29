package userhome

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/syncpolicy"
)

// SkillTool is the read-only tool the server itself answers: it reads the
// files of the user's own skills, which are on no machine the other tools
// reach.
const SkillTool = "skill_file"

var editTools = []string{"Write", "Edit", "apply_patch", "write", "edit"}
var shellTools = []string{"Bash", "PowerShell", "exec_command", "bash"}
var readTools = []string{"Read", "Glob", "Grep", "BashOutput", "read_file", "grep_files", "list_dir", "read", "find", "grep", "ls", SkillTool}

// For returns what the user set for a tool of the remote server. A tool it
// does not know counts as one that runs something.
func (p Permissions) For(tool string) string {
	switch {
	case slices.Contains(readTools, tool):
		return ""
	case slices.Contains(editTools, tool):
		return p.Edit
	}
	return p.Shell
}

// Action is Permissions.For, and "" for a nil profile.
func (p *Profile) Action(tool string) string {
	if p == nil {
		return ""
	}
	return p.Permissions.For(tool)
}

// AllowedTools names the tools to run without asking, all of them ones that
// are safe inside a flag or a configuration key.
func (p *Profile) AllowedTools() []string {
	var out []string
	if len(p.Skills) > 0 {
		out = append(out, SkillTool)
	}
	return append(out, p.toolsSetTo("allow")...)
}

// AskedTools names the tools the user wants to be asked about.
func (p *Profile) AskedTools() []string { return p.toolsSetTo("ask") }

func (p *Profile) toolsSetTo(action string) (out []string) {
	if p.Permissions.Edit == action {
		out = append(out, editTools...)
	}
	if p.Permissions.Shell == action {
		out = append(out, shellTools...)
	}
	return out
}

// Skill is one of the user's own skills.
type Skill struct {
	Name  string // folder name the harness sees
	MD    string // SKILL.md, sanitized
	Files []string
	dir   string // in the home
}

// Profile is what one session of an agent takes from its user's home.
type Profile struct {
	Settings     map[string]any // by dotted key, checked
	Permissions  Permissions
	Mode         string // the mode Claude Code starts in: "plan", "auto" or ""
	Instructions *proto.SyncFile
	Files        []proto.SyncFile // Claude Code's commands, agents and rules
	Skills       []Skill
	// Notes say what of the home is not used.
	Notes []string

	home *Home
}

// Load reads the home for one agent. An error means the user's wishes cannot
// be read or kept, and the session must not start without them.
func (h *Home) Load(agent string) (*Profile, error) {
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	p := &Profile{Settings: map[string]any{}, home: h}
	r, err := h.open()
	if err != nil {
		return nil, err
	}
	if r == nil {
		return p, nil
	}
	defer r.Close()
	read := func(name string) ([]byte, error) {
		data, err := readFile(r, name)
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		return data, err
	}

	data, err := read(PermissionsFile)
	if err != nil {
		return nil, err
	}
	all, err := parseSettings("all", data)
	if err != nil {
		return nil, err
	}
	p.Permissions = all.perms
	if file, ok := settingsFiles[agent]; ok {
		if data, err = read(file); err != nil {
			return nil, err
		}
		own, err := parseSettings(agent, data)
		if err != nil {
			return nil, err
		}
		p.Settings, p.Mode, p.Notes = own.settings, own.mode, own.notes
		p.Permissions = p.Permissions.over(own.perms)
	}
	if file := instructionFiles[agent]; file != "" {
		if data, err = read(file); err != nil {
			return nil, err
		}
		if len(data) > 0 {
			p.Instructions = &proto.SyncFile{RelPath: file, Content: syncpolicy.SanitizeInstructions(string(data))}
		}
	}

	files, err := list(r, ".")
	if err != nil {
		return nil, err
	}
	addFile := func(rel, from string) error {
		rel, ok := syncpolicy.ExtraFileAllowed(rel)
		if !ok || len(p.Files) >= syncpolicy.MaxExtraFiles {
			p.Notes = append(p.Notes, from+" is not used")
			return nil
		}
		data, err := readFile(r, from)
		if err != nil {
			return err
		}
		p.Files = append(p.Files, proto.SyncFile{RelPath: rel, Content: syncpolicy.SanitizePromptFile(rel, string(data))})
		return nil
	}
	for _, f := range files {
		if agent == "claude" && slices.ContainsFunc(claudePrompts, func(d string) bool { return strings.HasPrefix(f.Path, d) }) {
			if err := addFile(f.Path, f.Path); err != nil {
				return nil, err
			}
			continue
		}
		dir, name := "", ""
		if root, rest, ok := folderOf(f.Path); !ok {
			continue
		} else if plugin := path.Base(root); strings.HasPrefix(root, pluginRoot) {
			part, below, _ := strings.Cut(rest, "/")
			switch part {
			case "skills":
				skill, _, _ := strings.Cut(below, "/")
				if !nameRe.MatchString(skill) {
					continue
				}
				dir, name = root+"/skills/"+skill, plugin+"-"+skill
			case "commands", "agents":
				if agent == "claude" && strings.HasSuffix(below, ".md") {
					rel := ".claude/commands/" + plugin + "/" + below
					if part == "agents" {
						rel = ".claude/agents/" + plugin + "-" + strings.ReplaceAll(below, "/", "-")
					}
					if err := addFile(rel, f.Path); err != nil {
						return nil, err
					}
				}
				continue
			default:
				continue
			}
		} else if owner := strings.TrimPrefix(strings.SplitN(root, "/", 2)[0], "."); owner == "agents" || owner == agent {
			dir, name = root, path.Base(root)
		} else {
			continue
		}
		if f.Path != dir+"/SKILL.md" {
			continue
		}
		// An agent's own skill replaces a shared one of the same name.
		at := slices.IndexFunc(p.Skills, func(s Skill) bool { return s.Name == name })
		if at < 0 && len(p.Skills) >= syncpolicy.MaxSkills {
			p.Notes = append(p.Notes, "skill "+name+" is not used: at most 64 are")
			continue
		}
		data, err := readFile(r, f.Path)
		if err != nil {
			return nil, err
		}
		sk := Skill{Name: name, dir: dir, MD: syncpolicy.SanitizePromptFile("SKILL.md", string(data))}
		for _, g := range files {
			if rel, ok := strings.CutPrefix(g.Path, dir+"/"); ok && rel != "SKILL.md" && len(sk.Files) < syncpolicy.MaxSkillFilesListed {
				sk.Files = append(sk.Files, rel)
			}
		}
		if at >= 0 {
			p.Skills[at] = sk
		} else {
			p.Skills = append(p.Skills, sk)
		}
	}
	return p, nil
}

// PluginNotes says, per plugin, which of its parts no agent gets.
func PluginNotes(files []File) map[string][]string {
	out := map[string][]string{}
	for _, f := range files {
		root, rest, ok := folderOf(f.Path)
		if !ok || !strings.HasPrefix(root, pluginRoot) {
			continue
		}
		part, _, _ := strings.Cut(rest, "/")
		upper := strings.ToUpper(part)
		if slices.Contains([]string{"skills", "commands", "agents", ".claude-plugin", ".codex-plugin"}, part) ||
			strings.HasPrefix(upper, "README") || strings.HasPrefix(upper, "LICENSE") || strings.HasPrefix(upper, "CHANGELOG") {
			continue
		}
		if !slices.Contains(out[root], part) {
			out[root] = append(out[root], part)
		}
	}
	return out
}

// Offer returns the tools to offer the agent: those the user did not deny,
// and SkillTool when there are skills.
func (p *Profile) Offer(tools []proto.MCPToolDef) []proto.MCPToolDef {
	out := make([]proto.MCPToolDef, 0, len(tools)+1)
	for _, t := range tools {
		if t.Name != SkillTool && p.Permissions.For(t.Name) != "deny" {
			out = append(out, t)
		}
	}
	if len(p.Skills) > 0 {
		out = append(out, proto.MCPToolDef{
			Name:        SkillTool,
			Description: "Read a file of one of the user's global skills. Without a path: its SKILL.md.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"skill":{"type":"string"},"path":{"type":"string"}},"required":["skill"]}`),
			Annotations: map[string]any{"readOnlyHint": true},
		})
	}
	return out
}

// ReadSkill answers a call of SkillTool.
func (p *Profile) ReadSkill(arguments json.RawMessage) (string, error) {
	var in struct{ Skill, Path string }
	if err := json.Unmarshal(arguments, &in); err != nil {
		return "", errors.New("the arguments must be an object with skill and path")
	}
	at := slices.IndexFunc(p.Skills, func(s Skill) bool { return s.Name == in.Skill })
	if at < 0 {
		return "", fmt.Errorf("there is no global skill %q", in.Skill)
	}
	if in.Path == "" {
		in.Path = "SKILL.md"
	}
	rel, ok := syncpolicy.CleanRel(strings.TrimPrefix(in.Path, "./"))
	if !ok {
		return "", errors.New("path must be relative to the skill's folder")
	}
	p.home.s.mu.RLock()
	defer p.home.s.mu.RUnlock()
	root, err := os.OpenRoot(p.home.dir)
	if err != nil {
		return "", errors.New("the skill was removed")
	}
	defer root.Close()
	data, err := readFile(root, p.Skills[at].dir+"/"+rel)
	switch {
	case errors.Is(err, ErrNotFound):
		return "", fmt.Errorf("skill %s has no file %s", in.Skill, rel)
	case err != nil:
		return "", err
	case !utf8.Valid(data):
		return "", fmt.Errorf("%s is not a text file", rel)
	}
	return string(data), nil
}
