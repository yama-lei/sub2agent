package sandbox

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sort"
	"strings"
	"syscall"

	"github.com/yama-lei/sub2agent/internal/config"
)

// Mount is one directory or file of a workspace sandbox.
type Mount struct {
	Host, Dest string
	ReadOnly   bool
}

// WorkspaceCommand is one program to run in a cloud workspace's sandbox:
// the tools of an agent, git, or a setup script. The sandbox holds only the
// mounts, has no network of its own and reaches the server only through the
// relayed sockets; it is given no credential of any kind.
type WorkspaceCommand struct {
	Mounts []Mount
	// Forward maps loopback listen addresses inside the sandbox to unix
	// sockets on the host. The sockets must live under a mount.
	Forward map[string]string
	// Forwarder is the sub2agentd binary as the sandbox sees it.
	Forwarder string
	Hostname  string
	Dir       string
	// Env is the whole environment; nothing is inherited from the server.
	Env  map[string]string
	Argv []string
}

// Build makes the command for cfg's engine. With engine "none" there is no
// isolation: the mounts and forwards are ignored, and the caller passes host
// paths and addresses.
func (w WorkspaceCommand) Build(cfg config.SandboxConfig) (*exec.Cmd, error) {
	if len(w.Argv) == 0 {
		return nil, errors.New("sandbox: empty workspace command")
	}
	env := make([]string, 0, len(w.Env))
	for k, v := range w.Env {
		env = append(env, k+"="+v)
	}
	sort.Strings(env)
	var cmd *exec.Cmd
	var argsFile *os.File
	switch cfg.Engine {
	case "none":
		log.Print(NoSandboxWarning)
		cmd = exec.Command(w.Argv[0], w.Argv[1:]...)
		cmd.Dir = w.Dir
	case "bwrap":
		if err := ProbeBwrap(cfg.BwrapPath); err != nil {
			return nil, fmt.Errorf("sandbox unavailable, refusing to run %s: %w", w.Argv[0], err)
		}
		bwrap := cfg.BwrapPath
		if bwrap == "" {
			bwrap = "bwrap"
		}
		resolved, err := exec.LookPath(bwrap)
		if err != nil {
			return nil, err
		}
		args := append(bwrapBaseArgs(), "--new-session")
		if w.Hostname != "" {
			args = append(args, "--hostname", w.Hostname)
		}
		for _, m := range w.Mounts {
			if _, err := os.Stat(m.Host); err != nil {
				return nil, fmt.Errorf("sandbox mount: %w", err)
			}
			flag := "--bind"
			if m.ReadOnly {
				flag = "--ro-bind"
			}
			args = append(args, flag, m.Host, m.Dest)
		}
		args = append(args, "--chdir", w.Dir, "--", w.Forwarder, WorkspaceFwdCommand)
		addrs := make([]string, 0, len(w.Forward))
		for a := range w.Forward {
			addrs = append(addrs, a)
		}
		sort.Strings(addrs)
		for _, a := range addrs {
			args = append(args, a+"="+w.Forward[a])
		}
		args = append(append(args, "--"), w.Argv...)
		// The variables are the tenant's: they must never be the environment
		// of bwrap itself, which runs on the host (LD_PRELOAD would load
		// there), nor show in its argument list.
		if argsFile, err = envArgs(w.Env); err != nil {
			return nil, err
		}
		cmd = exec.Command(resolved, append([]string{"--args", "3"}, args...)...)
		cmd.ExtraFiles = []*os.File{argsFile}
		env = []string{"PATH=/usr/bin:/bin"}
	default:
		return nil, CheckEngine(cfg)
	}
	cmd.Env = env
	// Its own group, so the caller can signal every process in it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, nil
}

// envArgs writes the sandbox's environment as bwrap arguments to an unlinked
// file for --args.
func envArgs(env map[string]string) (*os.File, error) {
	f, err := os.CreateTemp("", "s2a-env-")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	var b strings.Builder
	b.WriteString("--clearenv\x00")
	for k, v := range env {
		if strings.ContainsRune(k, 0) || strings.ContainsRune(v, 0) {
			f.Close()
			return nil, fmt.Errorf("sandbox: variable %q holds a NUL", k)
		}
		fmt.Fprintf(&b, "--setenv\x00%s\x00%s\x00", k, v)
	}
	if _, err = f.WriteString(b.String()); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Started releases what Build opened for cmd; call it once cmd started or
// will not.
func Started(cmd *exec.Cmd) {
	for _, f := range cmd.ExtraFiles {
		_ = f.Close()
	}
}
