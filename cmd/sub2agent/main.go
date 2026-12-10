package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/yama-lei/sub2agent/internal/client"
	"github.com/yama-lei/sub2agent/internal/config"
	"golang.org/x/term"
)

// version is set at release time: -ldflags "-X main.version=X.Y.Z".
var version = "dev"

func main() {
	prog := progName(os.Args[0], os.Getenv("SUB2AGENT_PROG"))

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-v", "--version", "version":
			fmt.Printf("%s %s\n", prog, version)
			return
		case "-h", "--help", "help":
			printUsage(prog)
			return
		case "init":
			runInit(prog, os.Args[2:])
			return
		case "acp":
			runACP(prog, os.Args[2:])
			return
		case "acpc":
			runACPC(prog, os.Args[2:])
			return
		case "login":
			runLogin(prog, os.Args[2:])
			return
		}
	}

	args := os.Args[1:]
	agentArg := ""
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		agentArg = args[0]
		args = args[1:]
	}

	fs := flag.NewFlagSet(prog, flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultClientPath(), "path to config.toml")
	serverURL := fs.String("server", "", "override server WebSocket URL")
	token := fs.String("token", "", "override API token (or set SUB2AGENT_TOKEN)")
	model := fs.String("model", "", "model override")
	resumeID := fs.String("resume", "", "resume session ID")
	cwd := fs.String("cwd", "", "local workspace directory (default: current dir)")
	steal := fs.Bool("steal", false, "take over an already-attached remote session")
	_ = fs.Parse(args)

	if agentArg == "" && fs.NArg() > 0 {
		agentArg = fs.Arg(0)
	}

	cfg, err := config.LoadClient(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", prog, err)
		os.Exit(1)
	}
	if *serverURL != "" {
		cfg.Server = *serverURL
	}
	if *token != "" {
		cfg.Token = *token
	}

	code, err := client.Run(context.Background(), cfg, client.RunOptions{
		Agent:    agentArg,
		Model:    *model,
		Cwd:      *cwd,
		ResumeID: *resumeID,
		Steal:    *steal,

		ConfigPath: *cfgPath,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", prog, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// runACP serves ACP on stdio for an editor (Zed, acpc, ...), which starts
// it as its agent command: `sub acp claude`. Stdout carries only protocol
// messages; diagnostics go to stderr.
func runACP(prog string, args []string) {
	agentArg := ""
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		agentArg = args[0]
		args = args[1:]
	}
	fs := flag.NewFlagSet("acp", flag.ExitOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", config.DefaultClientPath(), "path to config.toml")
	serverURL := fs.String("server", "", "override server address")
	token := fs.String("token", "", "override API token (or set SUB2AGENT_TOKEN)")
	model := fs.String("model", "", "model override")
	cwd := fs.String("cwd", "", "local workspace directory (default: current dir)")
	_ = fs.Parse(args)
	if agentArg == "" && fs.NArg() > 0 {
		agentArg = fs.Arg(0)
	}
	cfg, err := config.LoadClient(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s acp: %v\n", prog, err)
		os.Exit(1)
	}
	if *serverURL != "" {
		cfg.Server = *serverURL
	}
	if *token != "" {
		cfg.Token = *token
	}
	if err := client.RunACP(context.Background(), cfg, client.ACPOptions{Agent: agentArg, Model: *model, Cwd: *cwd, ConfigPath: *cfgPath}); err != nil {
		fmt.Fprintf(os.Stderr, "%s acp: %v\n", prog, err)
		os.Exit(1)
	}
}

// runACPC opens the optional acpc terminal UI on `sub acp <agent>`.
// Arguments after "--" go to acpc itself (--yolo, a first prompt, resume).
func runACPC(prog string, args []string) {
	agentArg := ""
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		agentArg = args[0]
		args = args[1:]
	}
	var acpcArgs []string
	for i, a := range args {
		if a == "--" {
			acpcArgs = args[i+1:]
			args = args[:i]
			break
		}
	}
	fs := flag.NewFlagSet("acpc", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultClientPath(), "path to config.toml")
	serverURL := fs.String("server", "", "override server address")
	token := fs.String("token", "", "override API token (or set SUB2AGENT_TOKEN)")
	model := fs.String("model", "", "model override")
	cwd := fs.String("cwd", "", "local workspace directory (default: current dir)")
	bin := fs.String("acpc", "", "acpc executable (default: $SUB2AGENT_ACPC, next to sub, or PATH)")
	_ = fs.Parse(args)
	if agentArg == "" && fs.NArg() > 0 {
		agentArg = fs.Arg(0)
	}
	cfg, err := config.LoadClient(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s acpc: %v\n", prog, err)
		os.Exit(1)
	}
	// acpc starts `sub acp` as its agent, which reads the config file again:
	// overrides reach it through the environment, not its command line.
	if *serverURL != "" {
		cfg.Server = *serverURL
		os.Setenv("SUB2AGENT_SERVER", *serverURL)
	}
	if *token != "" {
		cfg.Token = *token
		os.Setenv("SUB2AGENT_TOKEN", *token)
	}
	code, err := client.RunACPC(cfg, client.ACPCOptions{
		Agent: agentArg, Model: *model, Cwd: *cwd, Binary: *bin,
		Args: acpcArgs, ConfigPath: *cfgPath,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s acpc: %v\n", prog, err)
	}
	os.Exit(code)
}

// runInit points the client at a server with a key, changing only what
// it is given: run again with another key to switch keys. The key comes
// from --token or, kept off the command line, SUB2AGENT_TOKEN.
func runInit(prog string, args []string) {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultClientPath(), "path to config.toml")
	serverURL := fs.String("server", "", "sub2agentd address, e.g. https://sub2agent.example.com")
	token := fs.String("token", "", "API key (sub_k_...); default $SUB2AGENT_TOKEN")
	agent := fs.String("agent", "", "default agent")
	_ = fs.Parse(args)
	if *token == "" {
		*token = os.Getenv("SUB2AGENT_TOKEN")
	}
	if *serverURL != "" {
		if _, err := client.SessionURL(*serverURL); err != nil {
			fmt.Fprintf(os.Stderr, "%s init: %v\n", prog, err)
			os.Exit(2)
		}
	}
	err := config.UpdateClient(*cfgPath, func(c *config.ClientConfig) {
		if *serverURL != "" {
			c.Server = *serverURL
		}
		if *token != "" {
			c.Token = *token
		}
		if *agent != "" {
			c.DefaultAgent = *agent
		}
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s init: %v\n", prog, err)
		os.Exit(1)
	}
	fmt.Printf("Wrote 0600 client config to %s\n", *cfgPath)
}

func printUsage(prog string) {
	fmt.Printf(`%s — sub2agent client (remote real-CLI PTY + local Reverse-MCP)

Usage:
  %s init [--server https://host] [--token sub_k_...] [--agent claude]
  %s [claude|codex|gemini|pi|opencode|agy] [--model <m>] [--resume <id>]
  %s acp [claude|codex] [--model <m>] [--cwd <dir>]   (ACP on stdio, for Zed and other editors)
  %s acpc [claude|codex] [--model <m>] [--cwd <dir>] [-- <acpc args>]   (optional acpc terminal UI)
  %s login   (portal password -> transcript key: sync sessions with the server, encrypted)
  %s --version

Config:
  ~/.config/sub2agent/config.toml (override with --config or SUB2AGENT_CONFIG)
`, prog, prog, prog, prog, prog, prog, prog)
}

// runLogin saves the transcript key the portal password derives, so the
// server can keep this user's transcripts encrypted (dev-docs/spec.md
// §7.2). The password itself is not saved.
func runLogin(prog string, args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultClientPath(), "path to config.toml")
	_ = fs.Parse(args)
	cfg, err := config.LoadClient(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s login: %v\n", prog, err)
		os.Exit(1)
	}
	fmt.Fprint(os.Stderr, "Portal password: ")
	var pass []byte
	if term.IsTerminal(int(os.Stdin.Fd())) {
		pass, err = term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
	} else {
		line, rerr := bufio.NewReader(os.Stdin).ReadString('\n')
		pass, err = []byte(strings.TrimRight(line, "\r\n")), rerr
		if err == io.EOF && len(pass) > 0 {
			err = nil
		}
	}
	if err != nil || len(pass) == 0 {
		fmt.Fprintf(os.Stderr, "%s login: no password read\n", prog)
		os.Exit(1)
	}
	key, err := client.FetchTranscriptKey(context.Background(), cfg.Server, cfg.Token, string(pass))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s login: %v\n", prog, err)
		os.Exit(1)
	}
	if err := config.UpdateClient(*cfgPath, func(c *config.ClientConfig) { c.Transcript.Key = key }); err != nil {
		fmt.Fprintf(os.Stderr, "%s login: %v\n", prog, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "Transcript key saved to %s: this project's sessions now sync with the server.\n", *cfgPath)
}

// progName is the name the user typed. The npm launcher runs the binary by
// its full path and passes the command name in SUB2AGENT_PROG, since Windows
// cannot set argv[0] for a child.
func progName(argv0, fromLauncher string) string {
	if fromLauncher != "" {
		return fromLauncher
	}
	prog := strings.TrimSuffix(filepath.Base(argv0), ".exe")
	if prog == "" || prog == "." {
		prog = "sub"
	}
	return prog
}
