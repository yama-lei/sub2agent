package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/yama-lei/sub2agent/internal/admin"
	"github.com/yama-lei/sub2agent/internal/config"
	"github.com/yama-lei/sub2agent/internal/controlplane"
	"github.com/yama-lei/sub2agent/internal/crypto"
	"github.com/yama-lei/sub2agent/internal/install"
	"github.com/yama-lei/sub2agent/internal/mcphub"
	"github.com/yama-lei/sub2agent/internal/password"
	"github.com/yama-lei/sub2agent/internal/sandbox"
	"github.com/yama-lei/sub2agent/internal/server"
	"github.com/yama-lei/sub2agent/internal/shim"
	"github.com/yama-lei/sub2agent/internal/signin"
	"github.com/yama-lei/sub2agent/internal/workspace"
)

// version is set at release time: -ldflags "-X main.version=X.Y.Z".
var version = "dev"

func main() {
	// Run as the BROWSER of a `claude auth login` the admin portal started:
	// write the sign-in page down for the portal and open nothing.
	if signin.TookOpenedURL(os.Args[1:]) {
		return
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		// Hidden shims run BEFORE loading any server config or touching disk.
		case shim.CommandMCP:
			if err := shim.RunMCP(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case sandbox.WorkspaceFwdCommand:
			if err := sandbox.RunWorkspaceFwd(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(125)
			}
			return
		case sandbox.NetFwdCommand:
			if err := sandbox.RunNetFwd(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(125)
			}
			return
		case shim.CommandEditHook:
			shim.RunEditHook(os.Args[2:], os.Stdin, os.Stdout)
			return
		case shim.CommandXclip:
			if err := shim.RunXclip(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "-v", "--version", "version":
			fmt.Printf("sub2agentd %s\n", version)
			return
		case "-h", "--help", "help":
			printUsage()
			return
		case "init":
			runInit(os.Args[2:])
			return
		case "serve":
			runServe(os.Args[2:])
			return
		case "user":
			runUser(os.Args[2:])
			return
		case "account":
			runAccount(os.Args[2:])
			return
		}
	}
	printUsage()
}

func printUsage() {
	fmt.Print(`sub2agentd — sub2agent server daemon

Usage:
  sub2agentd init    [--config config.toml]
  sub2agentd serve   [--config config.toml]
  sub2agentd user    <create|ls|role|password> [flags]
  sub2agentd account <add|ls|enable|disable> [flags]
  sub2agentd --version
`)
}

func openStore(cfgPath string) (config.ServerConfig, *controlplane.SQLiteProvider) {
	cfg, err := config.LoadServer(cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	box, err := crypto.LoadOrCreateMasterKey("SUB2AGENTD_MASTER_KEY", cfg.Security.MasterKeyFile)
	if err != nil {
		log.Fatalf("master key: %v", err)
	}
	cp, err := controlplane.OpenSQLite(cfg.Database.DSN, box)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	return cfg, cp
}

func runInit(args []string) {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
	_ = fs.Parse(args)

	cfg := config.DefaultServer()
	if err := os.MkdirAll(filepath.Dir(*cfgPath), 0o755); err != nil && filepath.Dir(*cfgPath) != "." {
		log.Fatalf("mkdir: %v", err)
	}
	f, err := os.OpenFile(*cfgPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		log.Fatalf("write %s: %v", *cfgPath, err)
	}
	defer f.Close()
	if err := toml.NewEncoder(f).Encode(cfg); err != nil {
		log.Fatalf("encode toml: %v", err)
	}
	fmt.Printf("Wrote default server config to %s\n", *cfgPath)
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
	_ = fs.Parse(args)

	cfg, cp := openStore(*cfgPath)
	defer cp.Close()
	firstAdmin(cp)
	startedAt := time.Now()
	if n, err := cp.EndStaleSessions(context.Background()); err != nil {
		log.Fatalf("session history: %v", err)
	} else if n > 0 {
		log.Printf("sub2agentd: %d session(s) from the last run marked ended", n)
	}

	gw, err := server.NewGateway(cfg, cp)
	if err != nil {
		log.Fatalf("init gateway: %v", err)
	}
	defer gw.Close()

	// Web sign-in: the admin portal adds accounts; their stored sign-ins
	// are renewed before a session uses them and kept alive when idle.
	m := signin.New(cp)
	m.DefaultProxy = server.HostProxyURL()
	m.AllowPrivate = !cfg.Sandbox.BlockPrivateNet
	if b := cfg.Binaries["claude"]; b != "" {
		m.ClaudeBin = b
	}
	if b := cfg.Binaries["agy"]; b != "" {
		m.AgyBin = b
	}
	if exe, err := os.Executable(); err == nil {
		m.Browser = exe
	}
	if cfg.DataDir != "" {
		m.ScratchDir = filepath.Join(cfg.DataDir, "signin")
	}
	gw.SetRenewer(m.Renewer(false))
	bg, stopBg := context.WithCancel(context.Background())
	defer stopBg()
	go m.Keepalive(bg, cp, time.Hour)

	// Client downloads, on both listeners: the portal's install commands
	// name the address the portal was opened at.
	publicURL := ""
	if cfg.PublicURL != "" {
		if publicURL, err = install.CheckPublicURL(cfg.PublicURL); err != nil {
			log.Fatalf("%v", err)
		}
	}
	// Machines connect to the gateway, external agents to the portal.
	var hub *mcphub.Hub
	mcpOff := "The MCP endpoint is off. Set [mcp] enabled = true and public_url in the server's config.toml."
	if cfg.MCP.Enabled {
		// Fail closed, but keep serving everything else.
		if cfg.Admin.Listen == "" {
			err = errors.New("it needs the portal ([admin] listen)")
		} else {
			hub, err = mcphub.New(mcphub.Options{PublicURL: publicURL, Store: cp, Version: version,
				Proxy: server.HostProxyURL(), ClientAddr: admin.ClientAddr, Keepalive: cfg.KeepaliveInterval()})
		}
		if err != nil {
			log.Printf("sub2agentd: WARNING: the MCP endpoint is off: %v", err)
			mcpOff = "The MCP endpoint could not start; see the server log."
		} else {
			gw.Machines = hub.ServeMachine
		}
	}
	var downloads *install.Server
	mainHandler := gw.Handler()
	if cfg.ClientDir != "" {
		if downloads, err = install.Open(cfg.ClientDir); err != nil {
			log.Fatalf("%v", err)
		}
		downloads.PublicURL = publicURL
		mux := http.NewServeMux()
		mux.Handle("/", mainHandler)
		downloads.Register(mux)
		mainHandler = mux
		log.Printf("sub2agentd: serving clients %v", downloads.Names())
	}
	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mainHandler,
		ReadHeaderTimeout: 15 * time.Second,
	}
	var adminSrv *http.Server
	var workspaces *workspace.Manager
	if cfg.Admin.Listen != "" {
		portal := admin.New(cp, m)
		portal.PublicURL = publicURL
		portal.Live = liveSessions{gw}
		portal.Quota = quotaReader{gw}
		portal.Homes = gw.Homes()
		portal.Info = admin.SystemInfo{Version: version, StartedAt: startedAt, Listen: cfg.Listen, AdminListen: cfg.Admin.Listen,
			Sandbox: cfg.Sandbox.Engine, Agents: gw.Agents(), Database: cfg.Database.DSN, DataDir: cfg.DataDir}
		if downloads != nil {
			portal.Downloads = downloads
		}
		portal.WorkspacesOff = "Cloud workspaces are off. Set [workspace] enabled = true in the server's config.toml."
		if cfg.Workspace.Enabled {
			// Fail closed, but keep serving everything else.
			if ws, err := workspace.New(cfg, cp, gw); err != nil {
				log.Printf("sub2agentd: WARNING: cloud workspaces are off: %v", err)
				portal.WorkspacesOff = "Cloud workspaces could not start; see the server log."
			} else {
				workspaces = ws
				portal.Workspaces = ws
				log.Printf("sub2agentd: cloud workspaces at /workspace")
			}
		}
		portal.MCPOff = mcpOff
		if hub != nil {
			if workspaces != nil {
				hub.Sessions = workspaces
			}
			portal.MCP = hub
			log.Printf("sub2agentd: MCP endpoint at %s/mcp", publicURL)
		}
		adminSrv = &http.Server{
			Addr:              cfg.Admin.Listen,
			Handler:           portal.Handler(),
			ReadHeaderTimeout: 15 * time.Second,
		}
		go func() {
			log.Printf("sub2agentd: admin portal on http://%s/", cfg.Admin.Listen)
			if err := adminSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("admin listen: %v", err)
			}
		}()
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Printf("sub2agentd: shutting down...")
		stopBg()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if hub != nil {
			hub.Close()
		}
		if adminSrv != nil {
			_ = adminSrv.Shutdown(ctx)
		}
		_ = httpSrv.Shutdown(ctx)
		if workspaces != nil {
			workspaces.Close()
		}
		gw.Close()
	}()

	log.Printf("sub2agentd %s listening on %s (sandbox=%s, db=%s)", version, cfg.Listen, cfg.Sandbox.Engine, cfg.Database.DSN)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("listen: %v", err)
	}
}

// firstAdmin makes the admin on a fresh database, as sub2api does: the
// password is SUB2AGENTD_ADMIN_PASSWORD, or one generated and logged
// here once, which the admin must replace at their first sign-in. The
// email (optional; the user name "admin" signs in too) is
// SUB2AGENTD_ADMIN_EMAIL.
func firstAdmin(cp *controlplane.SQLiteProvider) {
	ctx := context.Background()
	if n, err := cp.UserCount(ctx); err != nil {
		log.Fatalf("count users: %v", err)
	} else if n > 0 {
		return
	}
	pw, oneTime := os.Getenv("SUB2AGENTD_ADMIN_PASSWORD"), false
	if pw == "" {
		var err error
		if pw, err = password.Generate(); err != nil {
			log.Fatalf("admin password: %v", err)
		}
		oneTime = true
	}
	hash, err := password.Hash(pw)
	if err != nil {
		log.Fatalf("SUB2AGENTD_ADMIN_PASSWORD: %v", err)
	}
	email := os.Getenv("SUB2AGENTD_ADMIN_EMAIL")
	made, err := cp.FirstAdmin(ctx, email, hash, oneTime)
	if err != nil {
		log.Fatalf("first admin: %v", err)
	}
	if !made {
		return
	}
	login := "admin"
	if email != "" {
		login = strings.ToLower(strings.TrimSpace(email))
	}
	if oneTime {
		log.Printf("sub2agentd: first start: made the admin. Sign in to the portal (/) as %q with the one-time password %s ; you'll set your own then.", login, pw)
	} else {
		log.Printf("sub2agentd: first start: made the admin %q with the password from SUB2AGENTD_ADMIN_PASSWORD.", login)
	}
}

func runUser(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: sub2agentd user <create|ls|role|password> [flags]")
		os.Exit(2)
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("user create", flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		name := fs.String("name", "", "username (required)")
		email := fs.String("email", "", "email to sign in to the portal with (gets a one-time password)")
		agents := fs.String("agents", "claude,codex", "comma-separated allowed agents")
		budget := fs.Float64("budget", 0, "daily budget USD (0 = unlimited)")
		isAdmin := fs.Bool("admin", false, "may use the admin portal")
		_ = fs.Parse(args[1:])
		if *name == "" {
			log.Fatal("--name is required")
		}
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		var list []string
		for _, a := range strings.Split(*agents, ",") {
			if a = strings.TrimSpace(a); a != "" {
				list = append(list, a)
			}
		}
		if *email != "" {
			if _, err := controlplane.CheckEmail(*email); err != nil {
				log.Fatal(err)
			}
		}
		uid, rawKey, err := cp.CreateUser(context.Background(), *name, list, *budget)
		if err != nil {
			log.Fatalf("create user: %v", err)
		}
		if *isAdmin {
			if err := cp.SetUserRole(context.Background(), uid, "admin"); err != nil {
				log.Fatalf("make admin: %v", err)
			}
		}
		fmt.Printf("Created user %s (id=%s)\nAPI key (the user can see it again in the portal, under API keys):\n  %s\n", *name, uid, rawKey)
		if *email != "" {
			pw := setOneTimePassword(cp, uid, *email)
			fmt.Printf("Portal sign-in: %s with the one-time password %s (they set their own at first sign-in)\n", strings.ToLower(*email), pw)
		} else {
			fmt.Printf("No portal sign-in yet; give one with: sub2agentd user password --email EMAIL %s\n", *name)
		}

	case "ls":
		fs := flag.NewFlagSet("user ls", flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		_ = fs.Parse(args[1:])
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		users, err := cp.ListUsers(context.Background())
		if err != nil {
			log.Fatalf("list users: %v", err)
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tEMAIL\tROLE\tSTATUS\tPASSWORD\tAGENTS\tDAILY_BUDGET")
		for _, u := range users {
			pw := "-"
			if u.MustChangePassword {
				pw = "one-time"
			} else if u.HasPassword {
				pw = "set"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%.2f\n", u.ID, u.Name, u.Email, u.Role, u.Status, pw, strings.Join(u.AllowedAgents, ","), u.DailyBudgetUSD)
		}
		_ = w.Flush()

	case "role":
		fs := flag.NewFlagSet("user role", flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		_ = fs.Parse(args[1:])
		if fs.NArg() != 2 || (fs.Arg(1) != "admin" && fs.Arg(1) != "user") {
			log.Fatal("usage: sub2agentd user role [--config config.toml] <id|name> <admin|user>")
		}
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		if err := cp.SetUserRole(context.Background(), fs.Arg(0), fs.Arg(1)); err != nil {
			log.Fatalf("set role: %v", err)
		}
		fmt.Printf("%s is now %s\n", fs.Arg(0), fs.Arg(1))

	case "password":
		fs := flag.NewFlagSet("user password", flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		email := fs.String("email", "", "also set the email they sign in with")
		_ = fs.Parse(args[1:])
		if fs.NArg() != 1 {
			log.Fatal("usage: sub2agentd user password [--config config.toml] [--email EMAIL] <id|name|email>")
		}
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		uid, err := cp.FindUser(context.Background(), fs.Arg(0))
		if err != nil {
			log.Fatalf("%s: %v", fs.Arg(0), err)
		}
		pw := setOneTimePassword(cp, uid, *email)
		u, _ := cp.User(context.Background(), uid)
		login := u.Email
		if login == "" {
			login = u.Name
		}
		fmt.Printf("Sign in to the portal as %s with the one-time password %s (they set their own at first sign-in)\n", login, pw)

	default:
		fmt.Fprintf(os.Stderr, "unknown user subcommand %q\n", args[0])
		os.Exit(2)
	}
}

func runAccount(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: sub2agentd account <add|ls|enable|disable> [flags]")
		os.Exit(2)
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("account add", flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		agent := fs.String("agent", "", "agent name (claude|codex|gemini|pi|omp|opencode|agy)")
		name := fs.String("name", "", "account label (required when adding)")
		method := fs.String("method", "", "codex-apikey or claude-apikey (read the key from stdin)")
		replace := fs.String("replace", "", "replace the API key of this account ID")
		endpoint := fs.String("endpoint", "", "API key accounts: a custom https:// endpoint (default: the vendor's)")
		dir := fs.String("config-dir", "", "host credential directory for this account")
		proxyURL := fs.String("proxy", "", "outbound proxy URL (http:// or socks5://, encrypted at rest)")
		conc := fs.Int("concurrency", 1, "max concurrent active sessions")
		prio := fs.Int("priority", 100, "scheduling priority (higher preferred)")
		_ = fs.Parse(args[1:])
		if *agent == "" || (*replace == "" && *name == "") {
			log.Fatal("--agent is required, and --name is required unless replacing a key")
		}
		if *method != "" || *replace != "" {
			if !controlplane.IsAPIKeyMethod(*method) || *method != *agent+"-apikey" || *dir != "" {
				log.Fatal("use --agent codex --method codex-apikey or --agent claude --method claude-apikey without --config-dir")
			}
			key, err := io.ReadAll(io.LimitReader(os.Stdin, 4098))
			if err != nil || len(key) == 4098 {
				log.Fatal("could not read a single API key from stdin")
			}
			_, cp := openStore(*cfgPath)
			defer cp.Close()
			st, err := signin.New(cp).Start(*agent, *method, signin.Options{
				Name: *name, ProxyURL: *proxyURL, MaxConcurrency: *conc, Priority: *prio, Text: string(key),
				Endpoint: *endpoint, ReplaceID: *replace,
			})
			if err != nil {
				log.Fatalf("save API key: %v", err)
			}
			fmt.Printf("Saved %s (id=%s)\n", st.Method, st.Account)
			return
		}
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		id, err := cp.AddAccount(context.Background(), controlplane.AddAccountParams{
			Agent:          *agent,
			Name:           *name,
			ConfigDir:      *dir,
			ProxyURL:       *proxyURL,
			MaxConcurrency: *conc,
			Priority:       *prio,
		})
		if err != nil {
			log.Fatalf("add account: %v", err)
		}
		fmt.Printf("Added account %s (id=%s, agent=%s)\n", *name, id, *agent)

	case "ls":
		fs := flag.NewFlagSet("account ls", flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		_ = fs.Parse(args[1:])
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		accs, err := cp.ListAccounts(context.Background())
		if err != nil {
			log.Fatalf("list accounts: %v", err)
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tAGENT\tNAME\tMETHOD\tSTATUS\tCONC\tPRIO\tPROXY\tCOOLDOWN")
		for _, a := range accs {
			cd := "-"
			if time.Now().Before(a.CooldownUntil) {
				cd = time.Until(a.CooldownUntil).Round(time.Second).String()
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%v\t%s\n", a.ID, a.Agent, a.Name, a.Method, a.Status, a.MaxConcurrency, a.Priority, a.HasProxy, cd)
		}
		_ = w.Flush()

	case "enable", "disable":
		status := "active"
		if args[0] == "disable" {
			status = "disabled"
		}
		fs := flag.NewFlagSet("account "+args[0], flag.ExitOnError)
		cfgPath := fs.String("config", config.DefaultServerPath(), "path to config.toml")
		_ = fs.Parse(args[1:])
		if fs.NArg() < 1 {
			log.Fatalf("usage: sub2agentd account %s [--config config.toml] <id-or-name>", args[0])
		}
		_, cp := openStore(*cfgPath)
		defer cp.Close()
		if err := cp.SetAccountStatus(context.Background(), fs.Arg(0), status); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Account %s -> %s\n", fs.Arg(0), status)

	default:
		fmt.Fprintf(os.Stderr, "unknown account subcommand %q\n", args[0])
		os.Exit(2)
	}
}

// setOneTimePassword gives a user a generated one-time password (and the
// email, when one is given) and returns the password.
func setOneTimePassword(cp *controlplane.SQLiteProvider, uid, email string) string {
	ctx := context.Background()
	if email != "" {
		if err := cp.UpdateUser(ctx, uid, controlplane.UpdateUserParams{Email: &email}); err != nil {
			log.Fatalf("set email: %v", err)
		}
	}
	pw, err := password.Generate()
	if err != nil {
		log.Fatal(err)
	}
	hash, err := password.Hash(pw)
	if err != nil {
		log.Fatal(err)
	}
	if err := cp.SetPasswordHash(ctx, uid, hash, true); err != nil {
		log.Fatalf("set password: %v", err)
	}
	if err := cp.ResetTranscriptKey(ctx, uid); err != nil {
		log.Fatalf("reset transcript key: %v", err)
	}
	return pw
}

// liveSessions shows the portal the gateway's running sessions.
type liveSessions struct{ gw *server.Gateway }

func (l liveSessions) Sessions() []admin.LiveSession {
	var out []admin.LiveSession
	for _, s := range l.gw.LiveSessions() {
		out = append(out, admin.LiveSession{ID: s.ID, UserID: s.UserID, Attached: s.Attached})
	}
	return out
}

func (l liveSessions) Terminate(id, reason string) bool { return l.gw.TerminateSession(id, reason) }

// quotaReader lets the portal ask the gateway for quota readings.
type quotaReader struct{ gw *server.Gateway }

func (q quotaReader) Read(ctx context.Context, agent, accountID string) (int, error) {
	n, _, err := q.gw.StartQuotaReads(ctx, agent, accountID)
	if errors.Is(err, server.ErrNoQuotaAccount) {
		return 0, nil
	}
	return n, err
}

func (q quotaReader) Reading() map[string]bool { return q.gw.ReadingQuota() }
