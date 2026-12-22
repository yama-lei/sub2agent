package sandbox

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
)

// NetFwdCommand is the sub2agentd subcommand that runs first inside the
// sandbox. The sandbox has its own network namespace with only a loopback
// interface; the forwarder listens on SandboxProxyAddr there, relays each
// connection to the session's egress proxy socket (bind-mounted in), then
// runs the CLI.
const NetFwdCommand = "_netns-fwd"

// SandboxProxyAddr is where the CLI finds its HTTP proxy inside the sandbox.
const SandboxProxyAddr = "127.0.0.1:3128"

// Network describes the sandboxed CLI's route out.
type Network struct {
	// SelfExe is sub2agentd, run inside the sandbox as the forwarder.
	SelfExe string
	// EgressSocket is the host path of the session's egress proxy socket.
	EgressSocket string
	// HostProxyURL is the egress proxy's TCP URL for engine "none", where
	// the CLI shares the host network.
	HostProxyURL string
	// View is where the session's own dirs appear inside the sandbox and
	// its hostname; the zero View keeps host paths (engine "none" always).
	View View
}

// RunNetFwd implements NetFwdCommand: <egress-socket> <listen-addr> -- <cli> [args...].
// It exits with the CLI's status.
func RunNetFwd(args []string) error {
	if len(args) < 4 || args[2] != "--" {
		return errors.New("usage: " + NetFwdCommand + " <egress-socket> <listen-addr> -- <command> [args...]")
	}
	sock, addr := args[0], args[1]
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("forwarder listen %s: %w", addr, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go relay(c, sock)
		}
	}()
	return runForwarded(args[3:])
}

// runForwarded runs argv on this process's stdio and exits with its status.
func runForwarded(argv []string) error {
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// The terminal already delivers SIGINT/SIGQUIT to the CLI (same process
	// group); passing them on again would turn one Ctrl-C into two. SIGTERM
	// and SIGHUP are relayed in case only this process was signalled.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		for s := range sigs {
			if s == syscall.SIGTERM || s == syscall.SIGHUP {
				_ = cmd.Process.Signal(s)
			}
		}
	}()
	err = cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			os.Exit(128 + int(ws.Signal()))
		}
		os.Exit(ee.ExitCode())
	}
	if err != nil {
		return err
	}
	os.Exit(0)
	return nil
}

func relay(c net.Conn, sock string) {
	defer c.Close()
	up, err := net.Dial("unix", sock)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); closeWrite(up); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); closeWrite(c); done <- struct{}{} }()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

// WorkspaceFwdCommand is the sub2agentd subcommand that runs first inside a
// workspace sandbox: <listen-addr>=<unix-socket>... -- <command> [args...].
// It relays each loopback port to its socket, then runs the command.
const WorkspaceFwdCommand = "_ws-fwd"

// RunWorkspaceFwd implements WorkspaceFwdCommand. It exits with the
// command's status.
func RunWorkspaceFwd(args []string) error {
	i := 0
	for ; i < len(args) && args[i] != "--"; i++ {
		addr, sock, ok := strings.Cut(args[i], "=")
		if !ok {
			return errors.New("usage: " + WorkspaceFwdCommand + " <addr>=<socket>... -- <command> [args...]")
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("forwarder listen %s: %w", addr, err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go relay(c, sock)
			}
		}()
	}
	if i+1 >= len(args) {
		return errors.New(WorkspaceFwdCommand + ": no command")
	}
	return runForwarded(args[i+1:])
}
