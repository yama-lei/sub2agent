//go:build windows

package tools

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// setProcGroup starts the command in a new process group, so console
// interrupts aimed at the client do not reach it.
func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// terminateGroup ends the process tree rooted at pid. Windows has no
// graceful group signal for console programs, so grace is unused. It never
// acts once done is closed: the pid may then name an unrelated process.
func terminateGroup(pid int, done <-chan struct{}, grace time.Duration) {
	_ = grace
	select {
	case <-done:
		return
	default:
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
}
