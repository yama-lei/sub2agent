//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
	"time"
)

// setProcGroup puts the command in its own process group so a timeout or
// exit can stop everything it started.
func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminateGroup asks the process group led by pid to stop and forces it
// after grace. It never signals once done is closed: the leader has been
// reaped, so its pid may by then name an unrelated process.
func terminateGroup(pid int, done <-chan struct{}, grace time.Duration) {
	select {
	case <-done:
		return
	default:
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	time.AfterFunc(grace, func() {
		select {
		case <-done:
		default:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
}
