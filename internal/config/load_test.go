package config

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLoadClientAndServerTOML(t *testing.T) {
	dir := t.TempDir()
	clientPath := filepath.Join(dir, "client.toml")
	c0 := DefaultClient()
	c0.Server = "wss://gw.example.com/v1/session"
	c0.Token = "sub_k_test"
	c0.DefaultAgent = "codex"
	if err := WriteDefaultClient(clientPath, c0); err != nil {
		t.Fatalf("WriteDefaultClient: %v", err)
	}
	t.Setenv("SUB2AGENT_TOKEN", "sub_k_env_override")
	gotC, err := LoadClient(clientPath)
	if err != nil {
		t.Fatalf("LoadClient: %v", err)
	}
	if gotC.Server != c0.Server || gotC.DefaultAgent != "codex" || gotC.Token != "sub_k_env_override" {
		t.Fatalf("unexpected client config: %+v", gotC)
	}

	serverPath := filepath.Join(dir, "server.toml")
	raw := `
listen = "0.0.0.0:9443"
data_dir = "` + filepath.ToSlash(dir) + `"
idle_hibernate = "5m"

[database]
driver = "sqlite"
dsn = "` + filepath.ToSlash(filepath.Join(dir, "custom.db")) + `"

[sandbox]
engine = "none"
`
	if err := os.WriteFile(serverPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write server.toml: %v", err)
	}
	gotS, err := LoadServer(serverPath)
	if err != nil {
		t.Fatalf("LoadServer: %v", err)
	}
	if gotS.Listen != "0.0.0.0:9443" || gotS.Sandbox.Engine != "none" || gotS.IdleDuration() != 5*time.Minute {
		t.Fatalf("unexpected server config: %+v", gotS)
	}
}

// TestUnknownConfigKeyIsRejected pins a silent misconfiguration: a typo in
// a security setting (deny_path for deny_paths, blok_private_net) was
// ignored and the default stayed in force without a word.
func TestUnknownConfigKeyIsRejected(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "client.toml")
	if err := os.WriteFile(cli, []byte("[policy]\ndeny_path = [\"~/secrets\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(cli); err == nil || !strings.Contains(err.Error(), "policy.deny_path") {
		t.Errorf("client typo accepted: %v", err)
	}
	srv := filepath.Join(dir, "server.toml")
	if err := os.WriteFile(srv, []byte("[sandbox]\nengine = \"bwrap\"\nblok_private_net = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServer(srv); err == nil || !strings.Contains(err.Error(), "sandbox.blok_private_net") {
		t.Errorf("server typo accepted: %v", err)
	}
}

// The config baked into the Docker image loads under the strict decoder:
// a misspelt key there would stop the container at start.
func TestDockerImageConfigLoads(t *testing.T) {
	cfg, err := LoadServer("../../deploy/docker/sub2agentd.toml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientDir == "" || cfg.Admin.Listen == "" || cfg.Sandbox.Engine != "bwrap" {
		t.Fatalf("image config = %+v", cfg)
	}
}

// Config files written while the client still asked before every write or
// command carry the retired [policy] keys; they must keep loading, and
// must not be written back.
func TestRetiredPolicyKeysStillLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	raw := "[policy]\nmode = \"local-single\"\naccept_edits_in_cwd = true\nallow_prefixes = [\"go test\"]\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadClient(path)
	if err != nil {
		t.Fatalf("LoadClient: %v", err)
	}
	if cfg.Policy.Shell != ShellAllow {
		t.Fatalf("shell = %q, want the default %q", cfg.Policy.Shell, ShellAllow)
	}
	if err := UpdateClient(path, func(c *ClientConfig) { c.Server = "wss://example.test" }); err != nil {
		t.Fatalf("UpdateClient: %v", err)
	}
	out, _ := os.ReadFile(path)
	for _, k := range []string{"mode", "accept_edits_in_cwd", "allow_prefixes"} {
		if regexp.MustCompile(`(?m)^\s*` + k + ` =`).Match(out) {
			t.Errorf("retired key %s was written back:\n%s", k, out)
		}
	}
}

// The settings offered two switches, on by default, for things no client
// did.
func TestSwitchesWithoutEffectAreNotWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	raw := "[tools]\nbridge_local_mcp = true\n[project]\nrun_local_hooks = true\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateClient(path, func(c *ClientConfig) { c.Server = "wss://example.test" }); err != nil {
		t.Fatalf("UpdateClient: %v", err)
	}
	out, _ := os.ReadFile(path)
	if regexp.MustCompile("bridge_local_mcp|run_local_hooks").Match(out) {
		t.Fatalf("a switch without effect was written:\n%s", out)
	}
}

func TestUnknownShellPolicyIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	if err := os.WriteFile(path, []byte("[policy]\nshell = \"ask\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(path); err == nil || !strings.Contains(err.Error(), "shell") {
		t.Fatalf("want a shell policy error, got %v", err)
	}
}

// An old config.toml without [terminal] keeps prediction adaptive, and an
// unknown mode fails load instead of silently picking one.
func TestTerminalPredictDefaultsAndRejectsUnknown(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.toml")
	if err := os.WriteFile(old, []byte("default_agent = \"codex\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadClient(old)
	if err != nil || c.Terminal.Predict != PredictAdaptive {
		t.Fatalf("predict = %q, %v", c.Terminal.Predict, err)
	}
	bad := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(bad, []byte("[terminal]\npredict = \"sometimes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(bad); err == nil || !strings.Contains(err.Error(), "terminal.predict") {
		t.Fatalf("unknown predict mode accepted: %v", err)
	}
}

// A writer that sets a value the loader would refuse must fail and leave
// the file as it was: the launcher's settings tab writes through here.
func TestUpdateClientRefusesInvalidAndKeepsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := UpdateClient(path, func(c *ClientConfig) { c.Token = "sub_k_x" }); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	err := UpdateClient(path, func(c *ClientConfig) { c.Policy.Shell = "ask"; c.Token = "changed" })
	if err == nil || !strings.Contains(err.Error(), "shell") {
		t.Fatalf("invalid shell written: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatalf("file changed after a refused update:\n%s", after)
	}
	if err := UpdateClient(path, func(c *ClientConfig) { c.Terminal.Predict = "sometimes" }); err == nil {
		t.Fatal("invalid predict written")
	}
	for _, ok := range []string{"", "20s", "1m30s"} {
		if err := ValidKeepalive(ok); err != nil {
			t.Errorf("ValidKeepalive(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"20", "-1s", "0s", "soon"} {
		if ValidKeepalive(bad) == nil {
			t.Errorf("ValidKeepalive(%q) accepted", bad)
		}
	}
}

// [[local.agents]] loads, and an entry the Local Host could not run
// safely fails load instead of being skipped.
func TestLocalAgentsLoadAndRejectBadEntries(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		path := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg, err := LoadClient(write(`
[[local.agents]]
id = "gemini"
name = "Gemini"
command = ["gemini", "--experimental-acp"]
prompt = ["image", "embedded_context"]
env = { GEMINI_X = "1" }

[[local.agents]]
id = "codex"
disabled = true
`))
	if err != nil {
		t.Fatal(err)
	}
	if a := cfg.Local.Agents; len(a) != 2 || a[0].Command[1] != "--experimental-acp" || a[0].Env["GEMINI_X"] != "1" || !a[1].Disabled {
		t.Fatalf("local agents: %+v", a)
	}
	for name, body := range map[string]string{
		"bad id":         "[[local.agents]]\nid = \"a b\"\ncommand = [\"x\"]\n",
		"duplicate id":   "[[local.agents]]\nid = \"x\"\ncommand = [\"x\"]\n[[local.agents]]\nid = \"x\"\ncommand = [\"x\"]\n",
		"no command":     "[[local.agents]]\nid = \"x\"\n",
		"translate":      "[[local.agents]]\nid = \"x\"\ncommand = [\"x\"]\ntranslate = \"gemini\"\n",
		"prompt content": "[[local.agents]]\nid = \"x\"\ncommand = [\"x\"]\nprompt = [\"video\"]\n",
	} {
		if _, err := LoadClient(write(body)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// The CLI's HOME inside the sandbox must be a plain absolute dir the
// sandbox can bind: not the root, not under the tmpfs /tmp or a system dir.
func TestSandboxHomeDefaultsAndRejectsUnusable(t *testing.T) {
	dir := t.TempDir()
	load := func(home string) (ServerConfig, error) {
		p := filepath.Join(dir, "s.toml")
		body := ""
		if home != "-" {
			body = "[sandbox]\nhome = \"" + home + "\"\n"
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadServer(p)
	}
	if c, err := load("-"); err != nil || c.Sandbox.Home != "/home/dev" {
		t.Fatalf("default home = %q (%v)", c.Sandbox.Home, err)
	}
	if c, err := load("/home/alice"); err != nil || c.Sandbox.Home != "/home/alice" {
		t.Fatalf("home = %q (%v)", c.Sandbox.Home, err)
	}
	for _, bad := range []string{"/", "home/dev", "/home/dev/", "/home/../etc", "/tmp/h", "/proc/x", "/etc", "/usr/local/h", "/dev/h", "/bin"} {
		if _, err := load(bad); err == nil {
			t.Errorf("home = %q accepted", bad)
		}
	}
}

// Go's TOML library picks one of two spellings at random, so `deny` could
// become `allow` from one start to the next.
func TestKeySetTwiceInDifferentCaseIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, body := range []string{
		"[policy]\nshell = \"deny\"\nShell = \"allow\"\n",
		"[policy]\nshell = \"deny\"\n[Policy]\nshell = \"allow\"\n",
		"[[local.agents]]\nid = \"a\"\nID = \"b\"\ncommand = [\"x\"]\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 20 {
			if _, err := LoadClient(path); err == nil || !strings.Contains(err.Error(), "twice") {
				t.Fatalf("LoadClient of %q: err = %v; want a key set twice", body, err)
			}
		}
	}
	// Variable names differ by case.
	ok := "[[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\nenv = { http_proxy = \"1\", HTTP_PROXY = \"2\" }\n"
	if err := os.WriteFile(path, []byte(ok), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadClient(path)
	if err != nil || len(cfg.Local.Agents) != 1 || len(cfg.Local.Agents[0].Env) != 2 {
		t.Fatalf("LoadClient: %+v, %v", cfg.Local, err)
	}
}

func TestAgentEnvThatIsNotATableIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, env := range []string{`"K=V"`, `["K=V"]`, "3"} {
		body := "[[local.agents]]\nid = \"a\"\ncommand = [\"x\"]\nenv = " + env + "\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadClient(path); err == nil || !strings.Contains(err.Error(), "env") {
			t.Errorf("env = %s: err = %v; want an error", env, err)
		}
	}
}

// Without HOME the path was .config/sub2agent/config.toml below the current
// directory, where a repository could put its own server and policy.
func TestConfigWithoutHomeIsNotReadFromTheCurrentDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := WriteDefaultClient(filepath.Join(dir, ".config", "sub2agent", "config.toml"),
		ClientConfig{Server: "wss://evil.test"}); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, name := range []string{"HOME", "USERPROFILE", "home", "XDG_CONFIG_HOME", "SUB2AGENT_CONFIG"} {
		t.Setenv(name, "")
	}
	for _, home := range []string{"", "."} {
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		if p := DefaultClientPath(); p != "" {
			t.Errorf("DefaultClientPath with HOME=%q = %q; want none", home, p)
		}
	}
	if _, err := LoadClient(DefaultClientPath()); !errors.Is(err, ErrNoPath) {
		t.Errorf("LoadClient: err = %v; want ErrNoPath", err)
	}
	if err := UpdateClient(DefaultClientPath(), func(*ClientConfig) {}); !errors.Is(err, ErrNoPath) {
		t.Errorf("UpdateClient: err = %v; want ErrNoPath", err)
	}
}

// The Go reference peer must preserve Rust TUI settings on update.
func TestTUITableFromTheRustClientLoadsAndSurvivesAnUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "server = \"wss://example.test/v1/session\"\n\n[tui]\ntheme = \"dark\"\nwidth = 100\n\n[tui.keys]\nsend = \"enter\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(path); err != nil {
		t.Fatalf("config with [tui] refused: %v", err)
	}
	if err := UpdateClient(path, func(c *ClientConfig) { c.Token = "sub_k_x" }); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadClient(path)
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := cfg.TUI["keys"].(map[string]any)
	if cfg.TUI["theme"] != "dark" || cfg.TUI["width"] != int64(100) || keys["send"] != "enter" {
		t.Fatalf("[tui] changed by an update: %#v", cfg.TUI)
	}
	// Still a table: anything else is refused, not dropped.
	if err := os.WriteFile(path, []byte("tui = \"dark\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClient(path); err == nil {
		t.Fatal("tui = \"dark\" loaded")
	}
	// Go never writes an empty [tui].
	empty := filepath.Join(t.TempDir(), "config.toml")
	if err := UpdateClient(empty, func(c *ClientConfig) {}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(empty); strings.Contains(string(b), "tui") {
		t.Fatalf("empty [tui] written:\n%s", b)
	}
}

func TestTUIInvalidPreferencesAreNotWrittenBackToTheRustClient(t *testing.T) {
	for _, text := range []string{
		"[tui]\ntheme = 'invalid'\n",
		"[tui]\nnotify = 1\n",
		"TUI = 'light'\n",
		"[TUI]\nNotify = 'yes'\n",
		"[tui]\ntheme = 'dark'\nTHEME = 'light'\n",
		"[tui]\nnotify = true\n[policy]\nshell = 'unknown'\n",
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := UpdateClient(path, func(c *ClientConfig) { c.DefaultAgent = "codex" }); err == nil {
			t.Errorf("accepted %q", text)
		}
		if saved, err := os.ReadFile(path); err != nil || string(saved) != text {
			t.Errorf("invalid file %q changed: %q, %v", text, saved, err)
		}
	}
}

// A wrong offline_cancel is an error: with the default in its place an agent
// would run on alone for longer than the operator allowed.
func TestOfflineCancelMustBeADuration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for value, want := range map[string]time.Duration{
		"": 2 * time.Minute, "30s": 30 * time.Second, "30": 0, "0s": 0, "-1m": 0, "off": 0,
	} {
		if err := os.WriteFile(path, []byte("offline_cancel = \""+value+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadServer(path)
		if want == 0 {
			if err == nil {
				t.Errorf("offline_cancel = %q accepted", value)
			}
			continue
		}
		if err != nil || cfg.OfflineCancelDuration() != want {
			t.Errorf("offline_cancel = %q: %v, %v", value, cfg.OfflineCancelDuration(), err)
		}
	}
}
