package workspace

// A box is one workspace's surroundings: its two directories, the private
// sockets that are its only way out, and how to run a program inside it.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/github"
	"github.com/yama-lei/sub2agent/internal/netproxy"
	"github.com/yama-lei/sub2agent/internal/sandbox"
	"github.com/yama-lei/sub2agent/internal/server"
)

// Loopback ports inside a workspace sandbox.
const (
	gatewayAddr = "127.0.0.1:7001"
	gitAddr     = "127.0.0.1:7002"
	egressAddr  = sandbox.SandboxProxyAddr
)

// Paths inside a workspace sandbox.
const (
	viewRun       = "/run/s2a"
	viewClient    = viewRun + "/bin/sub2agent"
	viewForwarder = viewRun + "/bin/s2a-fwd"
	viewConfig    = viewRun + "/etc/config.toml"
)

type box struct {
	m *Manager

	id      string
	repoDir string // host path of the checkout
	homeDir string // host path of the sandbox HOME
	runDir  string // host: sockets and the client config, gone with the box

	// gateway, git and egress are the URLs as programs inside see them;
	// egress is "" when the environment has no network.
	gatewayURL, gitURL, egressURL string

	env      Environment
	hasRepo  bool
	name     string // folder name of the checkout
	identity controlplane.GitHubConnection
	servers  []*http.Server
	egress   *netproxy.Egress

	// Commands run in the box end, and are waited for, before it closes.
	ctx     context.Context
	stop    context.CancelFunc
	mu      sync.Mutex
	closed  bool
	running sync.WaitGroup
}

func (m *Manager) dir(id string) string { return filepath.Join(m.root, id) }

// openBox prepares the sockets for one workspace.
func (m *Manager) openBox(ws Workspace, env Environment) (*box, error) {
	dir := m.dir(ws.ID)
	b := &box{m: m, id: ws.ID, env: env, hasRepo: ws.Repo != "", name: folderName(ws.Repo),
		repoDir: filepath.Join(dir, "repo"), homeDir: filepath.Join(dir, "home")}
	for _, d := range []string{b.repoDir, b.homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	b.ctx, b.stop = context.WithCancel(context.Background())
	// Sockets need a short path (108 bytes).
	run, err := os.MkdirTemp("", "s2a-ws-")
	if err != nil {
		return nil, err
	}
	b.runDir = run
	ok := false
	defer func() {
		if !ok {
			b.close()
		}
	}()

	user := ws.UserID
	gw := m.gateway.SessionHandler(ws.Agent, filepath.Join(dir, "history"), ws.Remote, func(ctx context.Context) (*controlplane.Principal, error) {
		return m.store.PrincipalFor(ctx, user)
	})
	if b.gatewayURL, err = b.serve("gw.sock", gatewayAddr, gw); err != nil {
		return nil, err
	}
	if ws.Repo != "" {
		owner, repo, _ := strings.Cut(ws.Repo, "/")
		proxy := &github.Proxy{Client: m.github, Owner: owner, Repo: repo, PushBranch: ws.Branch,
			Token: func(ctx context.Context) (string, error) {
				if _, err := m.store.PrincipalFor(ctx, user); err != nil {
					return "", err
				}
				c, err := m.store.GitHubConnectionFor(ctx, user)
				return c.Token, err
			}}
		if b.gitURL, err = b.serve("git.sock", gitAddr, proxy); err != nil {
			return nil, err
		}
		if c, err := m.store.GitHubConnectionFor(context.Background(), user); err == nil {
			b.identity = c
		}
	}
	if env.Network != NetworkNone {
		sock := filepath.Join(run, "egress.sock")
		var allow func(string) bool
		switch env.Network {
		case NetworkTrusted:
			allow = hostList(append(slices.Clone(m.trustedHosts), env.Hosts...))
		case NetworkCustom:
			allow = hostList(env.Hosts)
		case NetworkFull:
		default:
			return nil, fmt.Errorf("unknown network level %q", env.Network)
		}
		upstream := server.HostProxyURL()
		if b.egress, err = netproxy.StartEgressFiltered(sock, upstream, !m.cfg.Sandbox.BlockPrivateNet, allow); err != nil {
			return nil, fmt.Errorf("egress proxy: %w", err)
		}
		if m.cfg.Sandbox.Engine == "none" {
			if b.egressURL, err = b.egress.ListenTCP(); err != nil {
				return nil, err
			}
		} else {
			b.egressURL = "http://" + egressAddr
		}
	}
	// The client's config: no secret, only where the relayed gateway is.
	cfg := fmt.Sprintf("server = %q\ntoken = \"workspace\"\ndefault_agent = %q\n\n[policy]\nshell = \"allow\"\n\n[transcript]\nmirror_local = false\n",
		"ws"+strings.TrimPrefix(b.gatewayURL, "http"), ws.Agent)
	if err := os.Mkdir(filepath.Join(run, "etc"), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(run, "etc", "config.toml"), []byte(cfg), 0o600); err != nil {
		return nil, err
	}
	ok = true
	return b, nil
}

// serve puts h on a private socket (engine "bwrap") or a loopback port
// (engine "none") and returns its URL as the sandbox sees it.
func (b *box) serve(sock, inside string, h http.Handler) (string, error) {
	var ln net.Listener
	var err error
	url := "http://" + inside
	if b.m.cfg.Sandbox.Engine == "none" {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err == nil {
			url = "http://" + ln.Addr().String()
		}
	} else {
		path := filepath.Join(b.runDir, sock)
		if ln, err = net.Listen("unix", path); err == nil {
			err = os.Chmod(path, 0o600)
		}
	}
	if err != nil {
		return "", err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 15 * time.Second}
	b.servers = append(b.servers, srv)
	go func() { _ = srv.Serve(ln) }()
	return url, nil
}

func (b *box) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	if b.stop != nil {
		b.stop()
	}
	b.running.Wait()
	for _, s := range b.servers {
		_ = s.Close()
	}
	if b.egress != nil {
		b.egress.Close()
	}
	if b.runDir != "" {
		_ = os.RemoveAll(b.runDir)
	}
}

func hostList(hosts []string) func(string) bool {
	return func(h string) bool {
		for _, allowed := range hosts {
			allowed = strings.ToLower(strings.TrimSpace(allowed))
			if suffix, ok := strings.CutPrefix(allowed, "*."); ok {
				if strings.HasSuffix(h, "."+suffix) {
					return true
				}
			} else if h == allowed {
				return true
			}
		}
		return false
	}
}

func (b *box) viewHome() string {
	if b.m.cfg.Sandbox.Engine == "none" {
		return b.homeDir
	}
	if h := b.m.cfg.Sandbox.Home; h != "" {
		return h
	}
	return "/home/dev"
}

func (b *box) viewRepo() string {
	if b.m.cfg.Sandbox.Engine == "none" {
		return b.repoDir
	}
	return "/workspace/" + b.name
}

func (b *box) clientPaths() (bin, config string) {
	if b.m.cfg.Sandbox.Engine == "none" {
		return b.m.clientBin, filepath.Join(b.runDir, "etc", "config.toml")
	}
	return viewClient, viewConfig
}

// environ is the whole environment of a program in the box.
func (b *box) environ() map[string]string {
	path := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	env := map[string]string{}
	for k, v := range b.env.Env {
		env[k] = v
	}
	if b.m.cfg.Sandbox.Engine == "none" {
		path = os.Getenv("PATH")
	}
	set := func(k, v string) { env[k] = v }
	set("HOME", b.viewHome())
	set("PATH", b.viewHome()+"/.local/bin:"+path)
	set("USER", "dev")
	set("SHELL", "/bin/bash")
	set("LANG", "C.UTF-8")
	set("TERM", "dumb")
	set("CI", "true")
	set("GIT_TERMINAL_PROMPT", "0")
	set("NO_PROXY", "127.0.0.1,localhost")
	set("no_proxy", "127.0.0.1,localhost")
	if b.egressURL != "" {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			set(k, b.egressURL)
		}
		set("NODE_USE_ENV_PROXY", "1")
	}
	var git [][2]string
	name, email := "sub2agent", "agent@users.noreply.sub2agent.invalid"
	if b.identity.Login != "" {
		name = b.identity.Login
		if b.identity.Name != "" {
			name = b.identity.Name
		}
		email = fmt.Sprintf("%d+%s@users.noreply.github.com", b.identity.ID, b.identity.Login)
	}
	git = append(git, [2]string{"user.name", name}, [2]string{"user.email", email}, [2]string{"safe.directory", b.viewRepo()})
	if b.gitURL != "" {
		// The checkout keeps the ordinary GitHub address; git reaches it
		// through the proxy that adds the user's token.
		web := strings.TrimRight(b.m.github.Web, "/") + "/"
		git = append(git, [2]string{"url." + b.gitURL + "/git/.insteadOf", web})
		set("GITHUB_API_URL", b.gitURL+"/api")
	}
	set("GIT_CONFIG_COUNT", strconv.Itoa(len(git)))
	for i, kv := range git {
		set("GIT_CONFIG_KEY_"+strconv.Itoa(i), kv[0])
		set("GIT_CONFIG_VALUE_"+strconv.Itoa(i), kv[1])
	}
	return env
}

// command builds argv to run inside the box, in the checkout.
func (b *box) command(argv ...string) (*exec.Cmd, error) { return b.build(false, argv) }

// agentCommand is command for the agent, the only program that gets the
// gateway: setup scripts and the user's commands have no use for it.
func (b *box) agentCommand(argv ...string) (*exec.Cmd, error) { return b.build(true, argv) }

func (b *box) build(gateway bool, argv []string) (*exec.Cmd, error) {
	w := sandbox.WorkspaceCommand{Dir: b.viewRepo(), Env: b.environ(), Argv: argv}
	if b.m.cfg.Sandbox.Engine != "none" {
		if b.m.selfExe == "" {
			return nil, errors.New("workspace: the server cannot find its own executable")
		}
		w.Hostname = "workspace"
		w.Forwarder = viewForwarder
		w.Mounts = []sandbox.Mount{
			{Host: b.homeDir, Dest: b.viewHome()},
			{Host: b.repoDir, Dest: b.viewRepo()},
			{Host: filepath.Join(b.runDir, "etc"), Dest: viewRun + "/etc", ReadOnly: true},
			{Host: b.m.clientBin, Dest: viewClient, ReadOnly: true},
			{Host: b.m.selfExe, Dest: viewForwarder, ReadOnly: true},
		}
		// Each socket is mounted by itself: a program sees only those it
		// may use.
		w.Forward = map[string]string{}
		relay := func(addr, sock string) {
			dest := viewRun + "/sock/" + sock
			w.Mounts = append(w.Mounts, sandbox.Mount{Host: filepath.Join(b.runDir, sock), Dest: dest})
			w.Forward[addr] = dest
		}
		if gateway {
			relay(gatewayAddr, "gw.sock")
		}
		if b.gitURL != "" {
			relay(gitAddr, "git.sock")
		}
		if b.egressURL != "" {
			relay(egressAddr, "egress.sock")
		}
	}
	return w.Build(b.m.cfg.Sandbox)
}

// tail keeps the last max bytes written to it.
type tail struct {
	max  int
	buf  []byte
	cut  bool
	line func([]byte) // optional: every write, as it arrives
}

func (t *tail) Write(p []byte) (int, error) {
	if t.line != nil {
		t.line(p)
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
		t.cut = true
	}
	return len(p), nil
}

// run runs argv in the box to its end or ctx's, and returns the combined
// output (its last max bytes) and the exit code.
func (b *box) run(ctx context.Context, max int, live func([]byte), argv ...string) (out string, code int, cut bool, err error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return "", -1, false, errors.New("the workspace was closed")
	}
	b.running.Add(1)
	b.mu.Unlock()
	defer b.running.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if b.ctx != nil {
		defer context.AfterFunc(b.ctx, cancel)()
	}
	cmd, err := b.command(argv...)
	if err != nil {
		return "", -1, false, err
	}
	defer sandbox.Started(cmd)
	t := &tail{max: max, line: live}
	cmd.Stdout, cmd.Stderr = t, t
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return "", -1, false, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		killGroup(cmd)
		<-done
		return string(t.buf), -1, t.cut, ctx.Err()
	}
	killGroup(cmd) // background processes it left
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(t.buf), exit.ExitCode(), t.cut, nil
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		log.Printf("workspace %s: %v", b.id, err)
		return string(t.buf), -1, t.cut, err
	}
	return string(t.buf), 0, t.cut, nil
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// folderName is the checkout's folder for "owner/name".
func folderName(repo string) string {
	_, name, ok := strings.Cut(repo, "/")
	if !ok || name == "" || name == "." || name == ".." {
		return "project"
	}
	return name
}
