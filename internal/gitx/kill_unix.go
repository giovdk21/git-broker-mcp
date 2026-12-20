//go:build !windows

package gitx

import (
	"os/exec"
	"syscall"
)

// setProcAttr places the child in its own process group so killTree can
// signal the whole tree (git spawns ssh, remote helpers, hooks).
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killTree kills the child's entire process group, falling back to the
// single process if the group signal fails (e.g. it already exited).
func killTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}
