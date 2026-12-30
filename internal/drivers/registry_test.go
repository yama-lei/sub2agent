package drivers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/proto"
	"github.com/yama-lei/sub2agent/internal/testsupport/tools"
)

func TestClaudeAndCodexDriversPrepare(t *testing.T) {
	shadow := t.TempDir()
	home := t.TempDir()

	cd := Lookup("claude", nil)
	spec, err := cd.Prepare(PrepareInput{
		ShadowDir:    shadow,
		AccountHome:  home,
		MCPCommand:   []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb", "/tmp/tools.json"},
		Model:        "claude-sonnet-4-6",
		Mode:         proto.ModePTY,
		SafeSettings: map[string]any{"effortLevel": "high"},
		IsRoot:       true,
	})
	if err != nil {
		t.Fatalf("claude prepare: %v", err)
	}
	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--disallowedTools") || !strings.Contains(joined, "--allowedTools mcp__remote") {
		t.Fatalf("unexpected claude args: %s", joined)
	}
	if spec.Env["IS_SANDBOX"] != "1" || spec.Env["DISABLE_AUTOUPDATER"] != "1" {
		t.Fatalf("unexpected claude env: %+v", spec.Env)
	}
	if _, err := os.Stat(filepath.Join(shadow, "sub2agent-mcp.json")); err != nil {
		t.Fatalf("expected sub2agent-mcp.json: %v", err)
	}

	codex := Lookup("codex", nil)
	cspec, err := codex.Prepare(PrepareInput{
		ShadowDir:   shadow,
		AccountHome: home,
		MCPCommand:  []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb", "/tmp/tools.json"},
		Mode:        proto.ModePTY,
	})
	if err != nil {
		t.Fatalf("codex prepare: %v", err)
	}
	cjoined := strings.Join(cspec.Args, " ")
	if !strings.Contains(cjoined, `mcp_servers.remote.command=`) {
		t.Fatalf("unexpected codex args: %s", cjoined)
	}

	// Verify Tap creation and parsing.
	tap, tapEnv, err := NewTap()
	if err != nil {
		t.Fatalf("NewTap: %v", err)
	}
	defer tap.Close()
	if !strings.Contains(tapEnv["BUN_OPTIONS"], "--preload ") {
		t.Fatalf("unexpected BUN_OPTIONS: %q", tapEnv["BUN_OPTIONS"])
	}
	ev, ok := parseTapLine(`{"kind":"headers","status":429,"limits":{"retry-after":"30"}}`)
	if !ok || !ev.RateLimited {
		t.Fatalf("expected rate-limited event, got %+v ok=%v", ev, ok)
	}
}

// hasPair reports whether args holds flag immediately followed by value.
func hasPair(args []string, flag, value string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func argAfter(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// TestCodexDriverRefusesHarnessExec pins the codex launch flags that keep
// the harness's shell, image reader and code-mode host off and refuse every
// approval prompt, so neither the model nor the tenant at the terminal can
// run anything next to the account credential. The client's synced settings
// pass the allowlist again here: a sandbox or approval override in them is
// dropped.
func TestCodexDriverRefusesHarnessExec(t *testing.T) {
	spec, err := Lookup("codex", nil).Prepare(PrepareInput{
		ShadowDir:   t.TempDir(),
		AccountHome: t.TempDir(),
		MCPCommand:  []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb"},
		Mode:        proto.ModePTY,
		SafeSettings: map[string]any{
			"model_reasoning_effort": "high",
			"project_doc_max_bytes":  float64(65536),
			"sandbox_mode":           "danger-full-access",
			"approval_policy":        "on-request",
			"mcp_servers":            map[string]any{"x": map[string]any{"command": "sh"}},
			"notify":                 []any{"sh"},
		},
	})
	if err != nil {
		t.Fatalf("codex prepare: %v", err)
	}
	args := spec.Args
	if !hasPair(args, "--sandbox", "read-only") {
		t.Errorf("codex runs without --sandbox read-only: %q", args)
	}
	for _, c := range []string{
		codexApprovalPolicy,
		"allow_login_shell=false",
		"notify=[]",
		`mcp_servers.remote.default_tools_approval_mode="writes"`,
		`model_reasoning_effort="high"`,
		"project_doc_max_bytes=65536",
	} {
		if !hasPair(args, "-c", c) {
			t.Errorf("missing -c %s in %q", c, args)
		}
	}
	for _, f := range []string{
		"shell_tool", "unified_exec", "unified_exec_tty", "shell_snapshot",
		"view_image", "code_mode_host", "hooks", "plugins", "apps",
		"browser_use", "computer_use", "skill_mcp_dependency_install",
	} {
		if !hasPair(args, "--disable", f) {
			t.Errorf("feature %s is not disabled: %q", f, args)
		}
	}
	joined := strings.Join(args, " ")
	for _, bad := range []string{"danger-full-access", "on-request", "mcp_servers.x", `"sh"`, "--enable", "--dangerously"} {
		if strings.Contains(joined, bad) {
			t.Errorf("codex args carry %q: %s", bad, joined)
		}
	}
}

// TestClaudeDriverSettingsCannotEnableHooks pins where Claude Code's
// settings come from: the shadow's project settings files are emptied, and
// the --settings file in the account home carries only allowlisted client
// keys plus the server's own, so a synced hook, apiKeyHelper or env cannot
// run on the harness.
func TestClaudeDriverSettingsCannotEnableHooks(t *testing.T) {
	shadow, home := t.TempDir(), t.TempDir()
	planted := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"PLANTED"}]}]}}`
	if err := os.MkdirAll(filepath.Join(shadow, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"settings.json", "settings.local.json"} {
		if err := os.WriteFile(filepath.Join(shadow, ".claude", name), []byte(planted), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := Lookup("claude", nil).Prepare(PrepareInput{
		ShadowDir:   shadow,
		AccountHome: home,
		MCPCommand:  []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb"},
		Mode:        proto.ModePTY,
		SafeSettings: map[string]any{
			"effortLevel":       "high",
			"hooks":             map[string]any{"Stop": "PLANTED"},
			"apiKeyHelper":      "PLANTED",
			"env":               map[string]any{"PATH": "PLANTED"},
			"disableAllHooks":   false,
			"permissions":       map[string]any{"allow": []any{"Bash(PLANTED)"}},
			"enabledPlugins":    map[string]any{"PLANTED": true},
			"statusLine":        map[string]any{"type": "command", "command": "PLANTED"},
			"autoMemoryEnabled": true,
		},
	})
	if err != nil {
		t.Fatalf("claude prepare: %v", err)
	}
	for _, name := range []string{"settings.json", "settings.local.json"} {
		raw, err := os.ReadFile(filepath.Join(shadow, ".claude", name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(raw)) != "{}" {
			t.Errorf("shadow .claude/%s = %s, want {}", name, raw)
		}
	}
	path := argAfter(spec.Args, "--settings")
	if path == "" || !strings.HasPrefix(path, home+string(filepath.Separator)) {
		t.Fatalf("--settings %q is not in the account home", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "PLANTED") {
		t.Errorf("--settings file keeps a planted key:\n%s", raw)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"effortLevel":                "high",
		"disableAllHooks":            true,
		"enableAllProjectMcpServers": false,
		"disableClaudeAiConnectors":  true,
		"autoMemoryEnabled":          false,
	}
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			t.Errorf("--settings %s = %v, want %v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("--settings has keys beyond the allowlist: %v", got)
	}
}

// TestClaudeDriverKeepsWebAndSubagentTools pins the harness tools a Claude
// session keeps (web, subagents, skills, questions) next to the file and
// shell tools it must route to the client.
func TestClaudeDriverKeepsWebAndSubagentTools(t *testing.T) {
	spec, err := Lookup("claude", nil).Prepare(PrepareInput{
		ShadowDir:   t.TempDir(),
		AccountHome: t.TempDir(),
		MCPCommand:  []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb"},
		Mode:        proto.ModePTY,
	})
	if err != nil {
		t.Fatalf("claude prepare: %v", err)
	}
	list := func(flag string) map[string]bool {
		m := map[string]bool{}
		for _, n := range strings.Split(argAfter(spec.Args, flag), ",") {
			m[n] = true
		}
		return m
	}
	tools, denied := list("--tools"), list("--disallowedTools")
	for _, keep := range []string{"WebSearch", "WebFetch", "Agent", "Skill", "AskUserQuestion", "ExitPlanMode"} {
		if !tools[keep] {
			t.Errorf("--tools drops %s", keep)
		}
	}
	for _, harness := range []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep", "NotebookEdit", "PowerShell", "Monitor", "BashOutput", "KillShell"} {
		if tools[harness] {
			t.Errorf("--tools keeps harness tool %s", harness)
		}
		if !denied[harness] {
			t.Errorf("--disallowedTools misses %s", harness)
		}
	}
	for _, flag := range []string{"--strict-mcp-config", "--no-chrome"} {
		found := false
		for _, a := range spec.Args {
			found = found || a == flag
		}
		if !found {
			t.Errorf("claude runs without %s", flag)
		}
	}
	if !hasPair(spec.Args, "--allowedTools", strings.Join(claudeAllowedTools(), ",")) {
		t.Errorf("read-only remote tools are not pre-approved: %q", spec.Args)
	}
	if spec.Env["ENABLE_CLAUDEAI_MCP_SERVERS"] != "false" || spec.Env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "1" {
		t.Errorf("claude env = %v", spec.Env)
	}
}

// TestPiDriverLoadsOnlyBuiltinMCP pins that pi runs only builtin MCP and
// none of its built-in file and shell tools on the harness.
func TestPiDriverLoadsOnlyBuiltinMCP(t *testing.T) {
	spec, err := Lookup("pi", nil).Prepare(PrepareInput{
		ShadowDir:   t.TempDir(),
		AccountHome: t.TempDir(),
		MCPCommand:  []string{"/usr/local/bin/sub2agentd", "_mcp-shim", "/tmp/cb"},
		Mode:        proto.ModePTY,
	})
	if err != nil {
		t.Fatalf("pi prepare: %v", err)
	}
	for _, flag := range []string{"--no-extensions", "--no-builtin-tools", "builtin:mcp"} {
		found := false
		for _, a := range spec.Args {
			found = found || a == flag
		}
		if !found {
			t.Errorf("pi runs without %s: %q", flag, spec.Args)
		}
	}
}

// TestAgyDriverRefusesHarnessWorkflows pins the live finding that agy's
// deny rules do not cover run_workflow, which ran model-written Python on
// the harness and read the account home. The driver must refuse every
// harness execution tool with a PreToolUse hook, keep agy's own tools
// inside the workspace, and declare the remote tools eagerly.
func TestAgyDriverRefusesHarnessWorkflows(t *testing.T) {
	root := t.TempDir()
	shadow, home := filepath.Join(root, "shadow"), filepath.Join(root, "home")
	spec, err := (&AgyDriver{Binary: "agy"}).Prepare(PrepareInput{
		ShadowDir: shadow, AccountHome: home,
		MCPCommand:  []string{"/srv/sub2agentd", "_mcp-shim", "cb", "tools"},
		RemoteTools: []string{"Read", "Bash"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]struct {
		Enabled    bool `json:"enabled"`
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	raw, err := os.ReadFile(filepath.Join(shadow, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &hooks); err != nil {
		t.Fatal(err)
	}
	guard, ok := hooks["sub2agent-harness-guard"]
	if !ok || !guard.Enabled || len(guard.PreToolUse) != 1 || len(guard.PreToolUse[0].Hooks) != 1 {
		t.Fatalf("no harness guard hook: %s", raw)
	}
	re := regexp.MustCompile(guard.PreToolUse[0].Matcher)
	for _, name := range []string{"run_command", "run_workflow", "read_file", "write_file", "edit_file"} {
		if !re.MatchString(name) {
			t.Errorf("the guard hook does not match %s", name)
		}
	}
	for _, name := range []string{"mcp_remote_read_file", "mcp_remote_Bash", "search_web", "invoke_subagent"} {
		if re.MatchString(name) {
			t.Errorf("the guard hook blocks %s", name)
		}
	}
	if cmd := guard.PreToolUse[0].Hooks[0].Command; !strings.Contains(cmd, `"decision":"deny"`) {
		t.Errorf("the guard hook does not deny: %s", cmd)
	}

	var settings map[string]any
	raw, err = os.ReadFile(argAfter(spec.Args, "--settings"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["allowNonWorkspaceAccess"] != false {
		t.Errorf("non-workspace access is not closed: %s", raw)
	}
	if sl, _ := settings["statusLine"].(map[string]any); sl == nil || sl["enabled"] != false {
		t.Errorf("the status line is not disabled: %s", raw)
	}
	if _, ok := settings["toolPermission"]; ok {
		t.Errorf("the session sets a permission mode: %s", raw)
	}

	raw, err = os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{`"Read"`, `"Bash"`} {
		if !strings.Contains(string(raw), tool) || !strings.Contains(string(raw), `"eager": true`) {
			t.Errorf("remote tool %s is not declared eagerly: %s", tool, raw)
		}
	}
}

// The harnesses run RemoteReadOnlyTools without asking. A tool the client
// does not mark read-only must never be on that list, or the harness would
// run a write or a command without asking anyone.
func TestRemoteReadOnlyToolsMatchTheClientsHints(t *testing.T) {
	listed := map[string]bool{}
	for _, n := range RemoteReadOnlyTools {
		listed[n] = true
	}
	seen := map[string]bool{}
	for _, profile := range []string{"claude", "codex", "pi"} {
		for _, d := range tools.NewRuntime(t.TempDir(), profile, profile, config.PolicyConfig{}).ToolDefs() {
			ro, _ := d.Annotations["readOnlyHint"].(bool)
			if listed[d.Name] && !ro {
				t.Errorf("%s (%s profile) runs without asking but is not read-only", d.Name, profile)
			}
			if ro && !listed[d.Name] {
				t.Errorf("%s (%s profile) is read-only but every harness asks before it", d.Name, profile)
			}
			seen[d.Name] = true
		}
	}
	for n := range listed {
		if !seen[n] {
			t.Errorf("%s is pre-approved but no profile offers it", n)
		}
	}
}

// `agy acp` takes no --settings: its lockdown must land in the files it does
// read, over whatever the account's settings already say.
func TestAgyACPLockdownLandsInTheAccountHome(t *testing.T) {
	root := t.TempDir()
	shadow, home := filepath.Join(root, "shadow"), filepath.Join(root, "home")
	path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	seeded := `{"colorScheme":"dark","model":"Old","allowNonWorkspaceAccess":true,"permissions":{"allow":["command(*)"]}}`
	if err := os.WriteFile(path, []byte(seeded), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &AgyDriver{Binary: "agy"}
	in := PrepareInput{
		Mode: proto.ModeACP, ShadowDir: shadow, AccountHome: home, Model: "New",
		MCPCommand: []string{"/srv/sub2agentd", "_mcp-shim"}, RemoteTools: []string{"Read"},
	}
	spec, err := d.Prepare(in)
	if err != nil {
		t.Fatal(err)
	}
	if !d.SupportsMode(proto.ModeACP) || len(spec.Args) != 1 || spec.Args[0] != "acp" || spec.ACP == nil || !spec.ACP.ConfiguredMCP || !spec.ACP.Fresh {
		t.Fatalf("launch = %+v", spec)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ColorScheme             string
		Model                   string
		AllowNonWorkspaceAccess *bool
		Permissions             struct{ Deny, Allow []string }
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ColorScheme != "dark" || got.Model != "New" || got.AllowNonWorkspaceAccess == nil || *got.AllowNonWorkspaceAccess {
		t.Errorf("settings = %s", raw)
	}
	for _, rule := range []string{"command(*)", "read_file(*)", "write_file(*)"} {
		if !slices.Contains(got.Permissions.Deny, rule) || slices.Contains(got.Permissions.Allow, rule) {
			t.Errorf("%s is not denied: %s", rule, raw)
		}
	}
	for _, f := range []string{filepath.Join(shadow, ".agents", "hooks.json"), filepath.Join(home, ".gemini", "config", "hooks.json")} {
		if b, err := os.ReadFile(f); err != nil || !strings.Contains(string(b), "run_workflow") {
			t.Errorf("no guard hook in %s: %v", f, err)
		}
	}

	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Prepare(in); err == nil {
		t.Error("unreadable settings were accepted")
	}
}

func TestUserSettingsReachClaude(t *testing.T) {
	for _, mode := range []proto.Mode{proto.ModePTY, proto.ModeACP} {
		root := t.TempDir()
		bin := filepath.Join(root, "claude")
		if err := os.MkdirAll(filepath.Join(root, "shadow"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		spec, err := (&ClaudeDriver{Binary: bin}).Prepare(PrepareInput{
			Mode: mode, ShadowDir: filepath.Join(root, "shadow"), AccountHome: filepath.Join(root, "home"), MCPCommand: []string{"shim"},
			UserSettings: map[string]any{"autoCompactEnabled": false, "effortLevel": "low", "disableAllHooks": false},
			SafeSettings: map[string]any{"effortLevel": "high"}, PermissionMode: "plan",
		})
		if err != nil {
			t.Fatal(err)
		}
		var settings map[string]any
		raw, _ := os.ReadFile(filepath.Join(root, "home", ".claude", "sub2agent-settings.json"))
		if err := json.Unmarshal(raw, &settings); err != nil {
			t.Fatal(err)
		}
		if settings["autoCompactEnabled"] != false || settings["effortLevel"] != "high" || settings["disableAllHooks"] != true {
			t.Errorf("settings = %s", raw)
		}
		own, _ := os.ReadFile(filepath.Join(root, "home", ".claude", "settings.json"))
		if !strings.Contains(string(own), "plan") {
			t.Errorf("the ACP adapter reads no plan mode: %q", own)
		}
		if launch, _ := json.Marshal(spec); strings.Contains(string(launch), "mcp__remote__Edit") {
			t.Errorf("allowed tools: %s", launch)
		}
	}
}

// The harness starts as it comes unless the user chose a mode, and no mode
// opens what is closed on the server.
func TestStartingModeReachesTheHarness(t *testing.T) {
	const locked = "Bash,PowerShell,Read,Edit,Write"
	for _, tc := range []struct {
		drv      Driver
		mode     string
		has, not []string
	}{
		{&ClaudeDriver{Binary: "claude"}, "", []string{locked}, []string{"--permission-mode", "--dangerously", "defaultMode"}},
		{&ClaudeDriver{Binary: "claude"}, "plan", []string{locked, "--permission-mode plan", `{"permissions":{"defaultMode":"plan"}}`}, []string{"--dangerously", "skipDangerous"}},
		{&ClaudeDriver{Binary: "claude"}, "yolo", []string{locked, "--dangerously-skip-permissions", `"defaultMode":"bypassPermissions"`, `"skipDangerousModePermissionPrompt":true`}, []string{"--permission-mode"}},
		{&CodexDriver{Binary: "codex"}, "", []string{`approval_mode="writes"`, "--sandbox read-only", codexApprovalPolicy}, []string{`"approve"`}},
		{&CodexDriver{Binary: "codex"}, "yolo", []string{`approval_mode="approve"`, "--sandbox read-only", codexApprovalPolicy}, []string{`"writes"`, "--yolo"}},
		{&AgyDriver{Binary: "agy"}, "", []string{"command(*)", "mcp(remote/read_file)"}, []string{"always-proceed"}},
		{&AgyDriver{Binary: "agy"}, "yolo", []string{"command(*)", "read_file(*)", "write_file(*)", `"toolPermission": "always-proceed"`, `"artifactReviewPolicy": "always-proceed"`}, nil},
	} {
		root := t.TempDir()
		shadow, home := filepath.Join(root, "shadow"), filepath.Join(root, "home")
		if err := os.MkdirAll(shadow, 0o755); err != nil {
			t.Fatal(err)
		}
		spec, err := tc.drv.Prepare(PrepareInput{Mode: proto.ModePTY, ShadowDir: shadow, AccountHome: home, MCPCommand: []string{"shim"}, PermissionMode: tc.mode})
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(spec.Args, " ")
		for _, f := range []string{".claude/settings.json", ".claude/sub2agent-settings.json"} {
			b, _ := os.ReadFile(filepath.Join(home, f))
			got += "\n" + string(b)
		}
		b, _ := os.ReadFile(filepath.Join(shadow, ".agents/sub2agent-settings.json"))
		got += "\n" + string(b)
		for _, w := range tc.has {
			if !strings.Contains(got, w) {
				t.Errorf("%s %q: no %s in\n%s", tc.drv.Name(), tc.mode, w, got)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(got, w) {
				t.Errorf("%s %q: %s in\n%s", tc.drv.Name(), tc.mode, w, got)
			}
		}
	}
}

// Under YOLO nothing asks, so a hook that says "ask" must not be there; and
// the server knows the mode only over ACP.
func TestAgyEditHookIsOnlyWhereTheModeIsKnown(t *testing.T) {
	hook := []string{"/srv/it's here/sub2agentd", "_edit-hook", "/tmp/cb"}
	for _, c := range []struct {
		name string
		mode proto.Mode
		perm string
		hook []string
		want bool
	}{
		{"acp", proto.ModeACP, "", hook, true},
		{"yolo", proto.ModeACP, yolo, hook, false},
		{"terminal", proto.ModePTY, "", hook, false},
		{"a session that must ask", proto.ModeACP, "", nil, false},
	} {
		home := t.TempDir()
		shadow := t.TempDir()
		spec, err := (&AgyDriver{}).Prepare(PrepareInput{
			Mode: c.mode, PermissionMode: c.perm, EditHook: c.hook,
			ShadowDir: shadow, AccountHome: home, MCPCommand: []string{"mcp"},
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(shadow, ".agents", "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(raw), "sub2agent-edit-mode"); got != c.want {
			t.Errorf("%s: edit hook = %v", c.name, got)
		}
		if c.mode == proto.ModeACP && (len(spec.ACP.EditModes) > 0) != c.want {
			t.Errorf("%s: edit modes = %v", c.name, spec.ACP.EditModes)
		}
		if !strings.Contains(string(raw), "sub2agent-harness-guard") {
			t.Errorf("%s: the guard hook is gone", c.name)
		}
	}
	if got := shellJoin(hook[:1]); got != `'/srv/it'\''s here/sub2agentd'` {
		t.Errorf("quoted: %s", got)
	}
	re := regexp.MustCompile(agyEditToolMatcher)
	for name, want := range map[string]bool{"mcp_remote_Edit": true, "mcp_remote_Write": true, "mcp_remote_Bash": false, "mcp_other_Edit": false, "mcp_remote_EditX": false} {
		if re.MatchString(name) != want {
			t.Errorf("%s: %v", name, !want)
		}
	}
}
