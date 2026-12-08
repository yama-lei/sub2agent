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
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", prog, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func runInit(prog string, args []string) {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	cfgPath := fs.String("config", config.DefaultClientPath(), "path to config.toml")
	serverURL := fs.String("server", "ws://127.0.0.1:8443/v1/session", "sub2agentd WebSocket URL")
	token := fs.String("token", "", "API key from sub2agentd user create")
	agent := fs.String("agent", "claude", "default agent")
	_ = fs.Parse(args)

	cfg := config.DefaultClient()
	cfg.Server = *serverURL
	cfg.Token = *token
	cfg.DefaultAgent = *agent
	if err := config.WriteDefaultClient(*cfgPath, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "%s init: %v\n", prog, err)
		os.Exit(1)
	}
	fmt.Printf("Wrote 0600 client config to %s\n", *cfgPath)
}

func printUsage(prog string) {
	fmt.Printf(`%s — sub2agent client (remote real-CLI PTY + local Reverse-MCP)

Usage:
  %s init [--server ws://...] [--token sub_k_...] [--agent claude]
  %s [claude|codex|gemini|pi|opencode|agy] [--model <m>] [--resume <id>] [--yolo]
  %s --version

Config:
  ~/.config/sub2agent/config.toml (override with --config or SUB2AGENT_CONFIG)
`, prog, prog, prog, prog)
}
