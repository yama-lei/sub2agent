package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/bayma888/sub2agent/internal/client"
	"github.com/bayma888/sub2agent/internal/config"
)

const version = "0.1.0-dev"

func main() {
	prog := filepath.Base(os.Args[0])
	if prog == "" {
		prog = "sub"
	}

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
	yolo := fs.Bool("yolo", false, "auto-approve local tool calls (hard-deny on sensitive paths still applies)")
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
	if *yolo {
		cfg.Policy.Mode = "yolo"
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
  %s [claude|codex|gemini|pi|opencode|agy] [--model <m>] [--resume <id>] [--yolo]
  %s acp [claude|codex] [--model <m>] [--cwd <dir>]   (ACP on stdio, for Zed and other editors)
  %s --version

Config:
  ~/.config/sub2agent/config.toml (override with --config or SUB2AGENT_CONFIG)
`, prog, prog, prog, prog, prog)
}
