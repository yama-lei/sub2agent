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

// terminateGroup asks the process group led by pid to stop, forces it after
// grace, and returns when the group is gone. It never signals once done is
// closed: the leader has been reaped, so its pid may by then name an unrelated
// process. After the first signal the group is watched closely, because the
// pid cannot be reused while the group still has a member.
func terminateGroup(pid int, done <-chan struct{}, grace time.Duration) {
	select {
	case <-done:
		return
	default:
	}
	gone := func(limit time.Duration) bool {
		for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if syscall.Kill(-pid, 0) == syscall.ESRCH {
				return true
			}
		}
		return false
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if gone(grace) {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	gone(time.Second)
}
