package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
)

const (
	MaxOutputChars = 30_000
	MaxReadLines   = 2000
	MaxLineChars   = 2000
	MaxGlobResults = 200
)

type bgJob struct {
	id      string
	cmd     *exec.Cmd
	logPath string
	done    chan struct{}
	exitErr error
}

// Runtime executes Reverse-MCP tool calls locally behind the local policy
// gate. The gate asks nobody: the harness asks the user before a tool that
// writes or runs anything (dev-docs/spec.md §8.1), and the gate enforces only
// what holds whatever the server sends: sensitive paths, writes inside the
// workspace, and the shell switch.
type Runtime struct {
	Root    string
	Home    string
	Profile string
	Policy  config.PolicyConfig

	mu     sync.Mutex
	cwd    string
	jobs   map[string]*bgJob
	jobSeq int
}

// NewRuntime creates a local tool execution runtime bound to root.
func NewRuntime(root, agent, profile string, pol config.PolicyConfig) *Runtime {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	if profile == "" || profile == "auto" {
		profile = DefaultProfileForAgent(agent)
	}
	return &Runtime{
		Root:    absRoot,
		Home:    homeDir(),
		Profile: profile,
		Policy:  pol,
		cwd:     absRoot,
		jobs:    map[string]*bgJob{},
	}
}

// DefaultProfileForAgent chooses the Harness-native builtin tool profile.
func DefaultProfileForAgent(agent string) string {
	switch agent {
	case "claude":
		return "claude"
	case "codex":
		return "codex"
	case "gemini", "agy":
		return "generic"
	case "pi", "opencode":
		return "generic"
	default:
		return "generic"
	}
}

// ToolDefs returns the MCP tool schemas matching this Runtime's Harness profile.
func (r *Runtime) ToolDefs() []proto.MCPToolDef {
	ro := map[string]any{"readOnlyHint": true}
	if r.Profile == "codex" {
		return []proto.MCPToolDef{
			{
				Name:        "exec_command",
				Description: "Execute a shell command on the user's local machine in the project workspace.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"},"workdir":{"type":"string"},"timeout_ms":{"type":"integer"},"run_in_background":{"type":"boolean"}},"required":["cmd"]}`),
			},
			{
				Name:        "apply_patch",
				Description: "Apply a V4A unified patch (*** Begin Patch ... *** End Patch) to local project files.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}`),
			},
			{
				Name:        "read_file",
				Description: "Read a local file (1-based offset/limit) or image.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}},"required":["file_path"]}`),
				Annotations: ro,
			},
			{
				Name:        "grep_files",
				Description: "Search local project files using ripgrep.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"}},"required":["pattern"]}`),
				Annotations: ro,
			},
			{
				Name:        "list_dir",
				Description: "List files and directories under a local path.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
				Annotations: ro,
			},
		}
	}

	// Default ("claude" and "generic"): exact Claude Code native tool shapes.
	shellName := "Bash"
	if runtime.GOOS == "windows" {
		shellName = "PowerShell"
	}
	return []proto.MCPToolDef{
		{
			Name:        "Read",
			Description: "Reads a local file (cat -n format, up to 2000 lines) or image (PNG/JPG/GIF/WEBP).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"}},"required":["file_path"]}`),
			Annotations: ro,
		},
		{
			Name:        "Write",
			Description: "Writes a local file (creating parent directories). Prefer Edit for existing files.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"},"content":{"type":"string"}},"required":["file_path","content"]}`),
		},
		{
			Name:        "Edit",
			Description: "Exact string replacement in a local file. Requires unique old_string unless replace_all is true.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"file_path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean"}},"required":["file_path","old_string","new_string"]}`),
		},
		{
			Name:        "Glob",
			Description: "Finds local files matching a glob pattern (skips .git and node_modules).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"}},"required":["pattern"]}`),
			Annotations: ro,
		},
		{
			Name:        "Grep",
			Description: "Searches local files using ripgrep.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"}},"required":["pattern"]}`),
			Annotations: ro,
		},
		{
			Name:        shellName,
			Description: "Executes a shell command locally (persists cwd across calls; default timeout 120000ms, max 600000ms; supports run_in_background).",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"integer"},"description":{"type":"string"},"run_in_background":{"type":"boolean"}},"required":["command"]}`),
		},
		{
			Name:        "BashOutput",
			Description: "Reads output and status of a background shell job.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"job_id":{"type":"string"}},"required":["job_id"]}`),
			Annotations: ro,
		},
	}
}

func (r *Runtime) resolvePath(p string) string {
	if p == "" {
		return r.Root
	}
	if p == "~" {
		return r.Home
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(r.Home, p[2:])
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(r.Root, p))
}

// roots are the workspace and the added directories.
func (r *Runtime) roots() []string {
	roots := []string{r.Root}
	for _, d := range r.Policy.AddDirs {
		if d != "" {
			roots = append(roots, r.resolvePath(d))
		}
	}
	return roots
}

// allowedDir reports whether target is inside the workspace or an added
// directory both as written and with symlinks resolved, so a link inside the
// workspace cannot reach outside it.
func (r *Runtime) allowedDir(target string) bool {
	real, ok := RealPath(target)
	if !ok {
		return false
	}
	for _, root := range r.roots() {
		if !InsideDir(root, target) {
			continue
		}
		if realRoot, ok := RealPath(root); ok && InsideDir(realRoot, real) {
			return true
		}
	}
	return false
}

// isHardDeniedPath checks target as written and with symlinks resolved
// against the sensitive stores, the files of processes and the deny paths
// (themselves resolved too). A path that cannot be resolved is denied, and so
// is every path when the home directory is unknown.
func (r *Runtime) isHardDeniedPath(target string) bool {
	if !filepath.IsAbs(r.Home) {
		return true
	}
	if runtime.GOOS == "windows" && r.oddPath(target) {
		return true
	}
	real, ok := RealPath(target)
	if !ok || processFile(real) {
		return true
	}
	homes := []string{r.Home}
	if rh, ok := RealPath(r.Home); ok {
		homes = append(homes, rh)
	}
	for _, h := range homes {
		if SensitivePath(h, target) || SensitivePath(h, real) {
			return true
		}
	}
	inside := InsideDir
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		inside = insideDirFold
	}
	for _, d := range r.Policy.DenyPaths {
		if d == "" {
			continue
		}
		dp := r.resolvePath(d)
		rdp, _ := RealPath(dp)
		for _, x := range []string{dp, rdp} {
			if x != "" && (inside(x, target) || inside(x, real)) {
				return true
			}
		}
	}
	return false
}

// oddPath reports a spelling Windows reads differently from the gate. The
// workspace and added directories themselves may be network paths.
func (r *Runtime) oddPath(target string) bool {
	for _, root := range r.roots() {
		if rel, err := filepath.Rel(root, target); err == nil && InsideDir(root, target) {
			return oddWindowsName(rel)
		}
	}
	return oddWindowsPath(target)
}

// Denied reports whether nothing may read or send path.
func (r *Runtime) Denied(path string) bool { return r.isHardDeniedPath(path) }

// authorizePath refuses sensitive paths, and writes outside the workspace
// and its added directories. With the shell off it also refuses writes to
// .git: its config and hooks name programs the user's next git command runs.
func (r *Runtime) authorizePath(target string, isWrite bool) error {
	if !filepath.IsAbs(r.Home) {
		return errors.New("denied by local policy: the home directory is unknown, so credentials cannot be protected (set HOME)")
	}
	if r.isHardDeniedPath(target) {
		return fmt.Errorf("denied by local policy: sensitive path %s", target)
	}
	if !isWrite {
		return nil
	}
	if !r.allowedDir(target) {
		return fmt.Errorf("denied by local policy: write outside workspace (%s)", target)
	}
	if r.Policy.Shell == config.ShellDeny {
		if real, ok := RealPath(target); !ok || gitFile(target) || gitFile(real) {
			return fmt.Errorf("denied by local policy: git runs what %s names, and the shell is switched off", target)
		}
	}
	return nil
}

// authorizeRemove is authorizePath for deleting target. Deleting a link
// removes the link, not what it leads to, so the link's own place counts too.
func (r *Runtime) authorizeRemove(target string) error {
	if err := r.authorizePath(target, true); err != nil {
		return err
	}
	dir, ok := RealPath(filepath.Dir(target))
	if !ok {
		return fmt.Errorf("denied by local policy: cannot resolve %s", target)
	}
	place := filepath.Join(dir, filepath.Base(target))
	if r.isHardDeniedPath(place) {
		return fmt.Errorf("denied by local policy: sensitive path %s", target)
	}
	for _, root := range r.roots() {
		if realRoot, ok := RealPath(root); ok && InsideDir(realRoot, place) {
			return nil
		}
	}
	return fmt.Errorf("denied by local policy: write outside workspace (%s)", target)
}

// authorizeShell refuses every command when the shell is switched off.
func (r *Runtime) authorizeShell(tool string) error {
	if r.Policy.Shell == config.ShellDeny {
		return fmt.Errorf("denied by local policy: %s is switched off ([policy] shell = %q)", tool, config.ShellDeny)
	}
	return nil
}

func textResult(id, text string, isErr bool) proto.MCPResultPayload {
	raw, _ := json.Marshal([]map[string]any{{"type": "text", "text": text}})
	return proto.MCPResultPayload{CallID: id, Content: raw, IsError: isErr}
}

// Execute runs one Reverse-MCP call locally after passing the Policy Engine.
func (r *Runtime) Execute(ctx context.Context, call proto.MCPCallPayload) proto.MCPResultPayload {
	var args map[string]any
	if len(call.Arguments) > 0 {
		_ = json.Unmarshal(call.Arguments, &args)
	}
	str := func(k string) string {
		if v, ok := args[k].(string); ok {
			return v
		}
		return ""
	}
	intVal := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		}
		return 0
	}
	boolVal := func(k string) bool {
		v, _ := args[k].(bool)
		return v
	}

	switch call.Name {
	case "Read", "read_file":
		target := r.resolvePath(str("file_path"))
		if err := r.authorizePath(target, false); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		content, isErr := doRead(target, intVal("offset"), intVal("limit"))
		return proto.MCPResultPayload{CallID: call.CallID, Content: content, IsError: isErr}

	case "Write":
		target := r.resolvePath(str("file_path"))
		if err := r.authorizePath(target, true); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		msg, err := doWrite(target, str("content"))
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		return textResult(call.CallID, msg, false)

	case "Edit":
		target := r.resolvePath(str("file_path"))
		if err := r.authorizePath(target, true); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		msg, err := doEdit(target, str("old_string"), str("new_string"), boolVal("replace_all"))
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		return textResult(call.CallID, msg, false)

	case "apply_patch":
		patch := str("input")
		ops, err := patchOps(patch)
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		for _, op := range ops {
			target := r.resolvePath(op.path)
			err := r.authorizePath(target, true)
			if op.remove {
				err = r.authorizeRemove(target)
			}
			if err != nil {
				return textResult(call.CallID, err.Error(), true)
			}
		}
		msg, err := r.doApplyPatch(patch)
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		return textResult(call.CallID, msg, false)

	case "Glob":
		base := r.resolvePath(str("path"))
		if err := r.authorizePath(base, false); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		out, err := doGlob(base, str("pattern"), r.Denied)
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		return textResult(call.CallID, out, false)

	case "Grep", "grep_files":
		base := r.resolvePath(str("path"))
		if err := r.authorizePath(base, false); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		out, err := doGrep(ctx, base, str("pattern"), str("glob"), r.Denied)
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		return textResult(call.CallID, out, false)

	case "list_dir":
		base := r.resolvePath(str("path"))
		if err := r.authorizePath(base, false); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		out, err := doListDir(base)
		if err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		return textResult(call.CallID, out, false)

	case "Bash", "PowerShell", "exec_command":
		command := str("command")
		if command == "" {
			command = str("cmd")
		}
		if command == "" {
			return textResult(call.CallID, "command is required", true)
		}
		if err := r.authorizeShell(call.Name); err != nil {
			return textResult(call.CallID, err.Error(), true)
		}
		timeoutMs := intVal("timeout")
		if timeoutMs == 0 {
			timeoutMs = intVal("timeout_ms")
		}
		workdir := str("workdir")
		if workdir != "" {
			workdir = r.resolvePath(workdir)
		}
		out, isErr := r.doShell(ctx, command, workdir, timeoutMs, boolVal("run_in_background"))
		return textResult(call.CallID, out, isErr)

	case "BashOutput":
		out, isErr := r.doBashOutput(str("job_id"))
		return textResult(call.CallID, out, isErr)

	default:
		return textResult(call.CallID, "unknown local tool: "+call.Name, true)
	}
}

// KillBackgroundJobs stops the running background shell jobs on exit and
// returns when they are gone, at the latest after a few seconds.
func (r *Runtime) KillBackgroundJobs() {
	r.mu.Lock()
	jobs := make([]*bgJob, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	for _, j := range jobs {
		if j.cmd != nil && j.cmd.Process != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				terminateGroup(j.cmd.Process.Pid, j.done, 2*time.Second)
			}()
		}
	}
	wg.Wait()
}

func doRead(path string, offset, limit int) (json.RawMessage, bool) {
	info, err := os.Stat(path)
	if err != nil {
		b, _ := json.Marshal([]map[string]any{{"type": "text", "text": "File does not exist: " + path}})
		return b, true
	}
	if info.IsDir() {
		b, _ := json.Marshal([]map[string]any{{"type": "text", "text": "EISDIR: cannot read directory: " + path}})
		return b, true
	}
	if err := plainFile(path); err != nil {
		b, _ := json.Marshal([]map[string]any{{"type": "text", "text": err.Error()}})
		return b, true
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	imgTypes := map[string]string{"png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg", "gif": "image/gif", "webp": "image/webp"}
	if mime, ok := imgTypes[ext]; ok {
		raw, err := os.ReadFile(path)
		if err != nil {
			b, _ := json.Marshal([]map[string]any{{"type": "text", "text": err.Error()}})
			return b, true
		}
		b, _ := json.Marshal([]map[string]any{{"type": "image", "data": base64.StdEncoding.EncodeToString(raw), "mimeType": mime}})
		return b, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		b, _ := json.Marshal([]map[string]any{{"type": "text", "text": err.Error()}})
		return b, true
	}
	if len(data) == 0 {
		b, _ := json.Marshal([]map[string]any{{"type": "text", "text": "(empty file)"}})
		return b, false
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	start := offset
	if start < 1 {
		start = 1
	}
	if limit <= 0 || limit > MaxReadLines {
		limit = MaxReadLines
	}
	if start > len(lines) {
		msg := fmt.Sprintf("offset %d exceeds file length (%d lines)", start, len(lines))
		b, _ := json.Marshal([]map[string]any{{"type": "text", "text": msg}})
		return b, false
	}
	end := start - 1 + limit
	if end > len(lines) {
		end = len(lines)
	}
	var sb strings.Builder
	for i := start - 1; i < end; i++ {
		line := lines[i]
		if len(line) > MaxLineChars {
			line = line[:MaxLineChars] + "…"
		}
		fmt.Fprintf(&sb, "%6d\t%s\n", i+1, line)
	}
	b, _ := json.Marshal([]map[string]any{{"type": "text", "text": strings.TrimRight(sb.String(), "\n")}})
	return b, false
}

// plainFile refuses pipes, sockets and devices: opening one may block or
// never end. A missing file is fine.
func plainFile(path string) error {
	if fi, err := os.Stat(path); err == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
		return fmt.Errorf("not a regular file: %s", path)
	}
	return nil
}

func doWrite(path, content string) (string, error) {
	if err := plainFile(path); err != nil {
		return "", err
	}
	_, statErr := os.Stat(path)
	existed := statErr == nil
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	if existed {
		return fmt.Sprintf("The file %s has been updated successfully.", path), nil
	}
	return fmt.Sprintf("File created successfully at: %s", path), nil
}

func doEdit(path, oldStr, newStr string, replaceAll bool) (string, error) {
	if oldStr == newStr {
		return "", errors.New("old_string and new_string are identical")
	}
	if err := plainFile(path); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && oldStr == "" {
			return doWrite(path, newStr)
		}
		return "", err
	}
	if oldStr == "" {
		return "", errors.New("cannot create file with empty old_string: file already exists")
	}
	text := string(raw)
	count := strings.Count(text, oldStr)
	if count == 0 {
		return "", errors.New("old_string not found in file")
	}
	if count > 1 && !replaceAll {
		return "", fmt.Errorf("old_string matched %d times; set replace_all=true or provide more context", count)
	}
	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(text, oldStr, newStr)
	} else {
		updated = strings.Replace(text, oldStr, newStr, 1)
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Updated %s (%d replacement(s)).", path, count), nil
}

type patchOp struct {
	path   string
	remove bool
}

// patchOps lists every file a patch names, for the gate.
func patchOps(patch string) ([]patchOp, error) {
	var ops []patchOp
	for _, line := range strings.Split(patch, "\n") {
		for _, pfx := range []string{"*** Add File:", "*** Update File:", "*** Delete File:", "*** Move to:"} {
			if rest, ok := strings.CutPrefix(line, pfx); ok {
				p := strings.TrimSpace(rest)
				if p == "" {
					return nil, fmt.Errorf("apply_patch: %q names no file", strings.TrimSpace(line))
				}
				ops = append(ops, patchOp{path: p, remove: pfx == "*** Delete File:"})
			}
		}
	}
	if len(ops) == 0 {
		return nil, errors.New("apply_patch: no file operations found")
	}
	return ops, nil
}

func (r *Runtime) doApplyPatch(patch string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(patch, "\r\n", "\n"), "\n")
	var changed []string
	i := 0
	for i < len(lines) {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "*** Add File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Add File: "))
			i++
			var body []string
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				if strings.HasPrefix(lines[i], "+") {
					body = append(body, lines[i][1:])
				}
				i++
			}
			if _, err := doWrite(r.resolvePath(rel), strings.Join(body, "\n")+"\n"); err != nil {
				return "", err
			}
			changed = append(changed, "A "+rel)

		case strings.HasPrefix(line, "*** Delete File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Delete File: "))
			i++
			if err := os.Remove(r.resolvePath(rel)); err != nil && !os.IsNotExist(err) {
				return "", err
			}
			changed = append(changed, "D "+rel)

		case strings.HasPrefix(line, "*** Update File: "):
			rel := strings.TrimSpace(strings.TrimPrefix(line, "*** Update File: "))
			target := r.resolvePath(rel)
			i++
			if err := plainFile(target); err != nil {
				return "", err
			}
			raw, err := os.ReadFile(target)
			if err != nil {
				return "", fmt.Errorf("apply_patch read %s: %w", rel, err)
			}
			content := string(raw)
			for i < len(lines) && !strings.HasPrefix(lines[i], "*** ") {
				if strings.HasPrefix(lines[i], "@@") {
					i++
				}
				var oldChunk, newChunk []string
				for i < len(lines) && !strings.HasPrefix(lines[i], "@@") && !strings.HasPrefix(lines[i], "*** ") {
					l := lines[i]
					switch {
					case strings.HasPrefix(l, " "):
						oldChunk = append(oldChunk, l[1:])
						newChunk = append(newChunk, l[1:])
					case strings.HasPrefix(l, "-"):
						oldChunk = append(oldChunk, l[1:])
					case strings.HasPrefix(l, "+"):
						newChunk = append(newChunk, l[1:])
					}
					i++
				}
				if len(oldChunk) > 0 {
					oldS := strings.Join(oldChunk, "\n")
					newS := strings.Join(newChunk, "\n")
					if !strings.Contains(content, oldS) {
						return "", fmt.Errorf("apply_patch hunk not found in %s", rel)
					}
					content = strings.Replace(content, oldS, newS, 1)
				}
			}
			if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
				return "", err
			}
			changed = append(changed, "M "+rel)

		default:
			i++
		}
	}
	return "Applied patch:\n" + strings.Join(changed, "\n"), nil
}

// doGlob lists matching files; denied ones are left out.
func doGlob(base, pattern string, denied func(string) bool) (string, error) {
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	var matches []string
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || denied(p) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		ok, _ := filepath.Match(pattern, filepath.Base(relSlash))
		if !ok {
			ok = matchGlob(pattern, relSlash)
		}
		if ok && !denied(p) {
			matches = append(matches, p)
			if len(matches) >= MaxGlobResults {
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return "", err
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return "(no matches)", nil
	}
	return strings.Join(matches, "\n"), nil
}

func matchGlob(pattern, rel string) bool {
	pattern = strings.TrimPrefix(filepath.ToSlash(pattern), "**/")
	if ok, _ := filepath.Match(pattern, rel); ok {
		return true
	}
	if ok, _ := filepath.Match(pattern, filepath.Base(rel)); ok {
		return true
	}
	return false
}

// doGrep searches below base; denied files are left out of the result.
func doGrep(ctx context.Context, base, pattern, globFilter string, denied func(string) bool) (string, error) {
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	info, err := os.Stat(base)
	if err != nil {
		return "", err
	}
	if err := plainFile(base); err != nil {
		return "", err
	}
	if rg, err := exec.LookPath("rg"); err == nil {
		// --null ends each file name, so every line can be checked. The
		// user's ripgrep config could change the format.
		args := []string{"--no-config", "--no-messages", "--no-heading", "--line-number", "--color=never"}
		if info.IsDir() {
			args = append(args, "--null")
		}
		if globFilter != "" {
			args = append(args, "--glob="+globFilter)
		}
		args = append(args, "--", pattern, base)
		cmd := exec.CommandContext(ctx, rg, args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil && len(out) == 0 {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 1 {
				return "(no matches)", nil
			}
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return "", errors.New(clipOutput(msg, MaxOutputChars))
			}
			return "", err
		}
		if !info.IsDir() { // one file, which the gate has allowed
			return clipOutput(strings.TrimRight(string(out), "\n"), MaxOutputChars), nil
		}
		return clipOutput(allowedMatches(string(out), denied), MaxOutputChars), nil
	}
	// Pure-Go substring fallback when ripgrep is not installed.
	var hits []string
	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules" || denied(p)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() && p != base {
			return nil // never follow links found while searching
		}
		if denied(p) {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) > 2<<20 {
			return nil
		}
		for idx, line := range strings.Split(string(raw), "\n") {
			if strings.Contains(line, pattern) {
				hits = append(hits, fmt.Sprintf("%s:%d:%s", p, idx+1, line))
				if len(hits) >= 200 {
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if len(hits) == 0 {
		return "(no matches)", nil
	}
	return clipOutput(strings.Join(hits, "\n"), MaxOutputChars), nil
}

// allowedMatches turns ripgrep's "path\x00line:text" lines into
// "path:line:text", without the files that are denied. A line that names no
// absolute path cannot be checked and is dropped.
func allowedMatches(out string, denied func(string) bool) string {
	var keep []string
	var last string
	var ok bool
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		path, rest, found := strings.Cut(line, "\x00")
		if !found || !filepath.IsAbs(path) {
			continue
		}
		if path != last {
			last, ok = path, !denied(path)
		}
		if ok {
			keep = append(keep, path+":"+rest)
		}
	}
	if len(keep) == 0 {
		return "(no matches)"
	}
	return strings.Join(keep, "\n")
}

func doListDir(base string) (string, error) {
	ents, err := os.ReadDir(base)
	if err != nil {
		return "", err
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		out = append(out, name)
	}
	return strings.Join(out, "\n"), nil
}

// lockedBuffer collects output that a child may still write after the call
// has returned.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	off bool
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.off {
		return len(p), nil
	}
	return b.buf.Write(p)
}

// take returns what was written and drops whatever follows.
func (b *lockedBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.off = true
	return b.buf.String()
}

func (r *Runtime) doShell(ctx context.Context, command, workdir string, timeoutMs int, bg bool) (string, bool) {
	r.mu.Lock()
	cwd := r.cwd
	if workdir != "" {
		cwd = workdir
	}
	r.mu.Unlock()

	if bg {
		r.mu.Lock()
		r.jobSeq++
		jobID := "bg-" + strconv.Itoa(r.jobSeq)
		r.mu.Unlock()
		logPath := filepath.Join(os.TempDir(), fmt.Sprintf("sub2agent-%s-%d.log", jobID, time.Now().UnixNano()))
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err.Error(), true
		}
		cmd := exec.Command("bash", "-c", command)
		cmd.Dir = cwd
		cmd.Stdout = f
		cmd.Stderr = f
		setProcGroup(cmd)
		if err := cmd.Start(); err != nil {
			f.Close()
			return err.Error(), true
		}
		j := &bgJob{id: jobID, cmd: cmd, logPath: logPath, done: make(chan struct{})}
		r.mu.Lock()
		r.jobs[jobID] = j
		r.mu.Unlock()
		go func() {
			j.exitErr = cmd.Wait()
			f.Close()
			close(j.done)
		}()
		return fmt.Sprintf("Background job started: %s (pid=%d, log=%s). Use BashOutput with job_id=%q to inspect.", jobID, cmd.Process.Pid, logPath, jobID), false
	}

	limit := 120 * time.Second
	if timeoutMs > 0 {
		limit = time.Duration(timeoutMs) * time.Millisecond
		if limit < time.Second {
			limit = time.Second
		}
		if limit > 600*time.Second {
			limit = 600 * time.Second
		}
	}

	pwdFile := filepath.Join(os.TempDir(), fmt.Sprintf("sub2agent-pwd-%d-%d", os.Getpid(), time.Now().UnixNano()))
	defer os.Remove(pwdFile)
	script := fmt.Sprintf("exec 2>&1\ntrap 'pwd -P >| %q' EXIT\n%s", pwdFile, command)

	runCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = cwd
	setProcGroup(cmd)
	var buf lockedBuffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	if err := cmd.Start(); err != nil {
		return err.Error(), true
	}
	waitCh := make(chan error, 1)
	reaped := make(chan struct{})
	go func() {
		err := cmd.Wait()
		close(reaped)
		waitCh <- err
	}()

	var runErr error
	timedOut := false
	select {
	case runErr = <-waitCh:
	case <-runCtx.Done():
		timedOut = runCtx.Err() == context.DeadlineExceeded
		if cmd.Process != nil {
			terminateGroup(cmd.Process.Pid, reaped, 2*time.Second)
		}
		select {
		case runErr = <-waitCh:
		case <-time.After(time.Second):
			// A child that left the group still holds the output open.
			runErr = runCtx.Err()
		}
	}

	if workdir == "" {
		if b, err := os.ReadFile(pwdFile); err == nil {
			next := strings.TrimSpace(string(b))
			// Only a folder that exists: without one no later command could start.
			if st, err := os.Stat(next); err == nil && st.IsDir() {
				r.mu.Lock()
				r.cwd = next
				r.mu.Unlock()
			}
		}
	}

	out := clipOutput(strings.TrimRight(buf.take(), "\n"), MaxOutputChars)
	if timedOut {
		return fmt.Sprintf("%s\n[command timed out after %s]", out, limit), true
	}
	if runErr != nil {
		if out == "" {
			return runErr.Error(), true
		}
		return fmt.Sprintf("%s\n[%v]", out, runErr), true
	}
	if out == "" {
		return "(no output)", false
	}
	return out, false
}

func (r *Runtime) doBashOutput(jobID string) (string, bool) {
	r.mu.Lock()
	j := r.jobs[jobID]
	r.mu.Unlock()
	if j == nil {
		return "unknown background job: " + jobID, true
	}
	raw, _ := os.ReadFile(j.logPath)
	status := "running"
	select {
	case <-j.done:
		if j.exitErr != nil {
			status = "exited: " + j.exitErr.Error()
		} else {
			status = "exited (0)"
		}
	default:
	}
	return fmt.Sprintf("[%s]\n%s", status, clipOutput(string(raw), MaxOutputChars)), false
}

func clipOutput(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head := limit * 2 / 3
	tail := limit / 3
	return fmt.Sprintf("%s\n\n[... %d bytes omitted ...]\n\n%s", s[:head], len(s)-head-tail, s[len(s)-tail:])
}
