//go:build !windows

package gitx

import "syscall"

// processAlive reports whether a process with the given PID still exists
// (test helper for the process-tree kill test).
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
