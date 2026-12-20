//go:build windows

package gitx

import "golang.org/x/sys/windows"

// processAlive reports whether a process with the given PID still exists
// (test helper for the process-tree kill test).
func processAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	_ = windows.CloseHandle(h)
	return true
}
