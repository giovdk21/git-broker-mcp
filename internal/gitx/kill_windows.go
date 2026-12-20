//go:build windows

package gitx

import (
	"os/exec"
	"strconv"
	"syscall"
)

// setProcAttr places the child in a new process group so taskkill /T can
// terminate the whole tree (git spawns ssh, remote helpers, hooks).
func setProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// killTree terminates the child and all its descendants via taskkill,
// falling back to killing just the direct process.
func killTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	if err != nil {
		_ = cmd.Process.Kill()
	}
}
