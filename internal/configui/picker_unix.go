//go:build !windows && !darwin

package configui

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// platformPickFolder opens a native folder dialog on Linux and other Unix
// desktops: zenity first, kdialog as fallback. Both exit non-zero on
// cancel. When neither is installed the error says so — the page offers a
// typed-path fallback either way.
func platformPickFolder(ctx context.Context) (path string, cancelled bool, err error) {
	type picker struct {
		name string
		args []string
	}
	for _, p := range []picker{
		{"zenity", []string{"--file-selection", "--directory", "--title=Select a scan root folder (contains git repositories)"}},
		{"kdialog", []string{"--getexistingdirectory", "--title", "Select a scan root folder (contains git repositories)"}},
	} {
		if _, lookErr := exec.LookPath(p.name); lookErr != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, p.name, p.args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		if runErr != nil {
			// zenity/kdialog exit 1 on cancel.
			if exitErr, ok := runErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				return "", true, nil
			}
			return "", false, fmt.Errorf("folder dialog (%s): %v: %s", p.name, runErr, strings.TrimSpace(stderr.String()))
		}
		path = strings.TrimSpace(stdout.String())
		if path == "" {
			return "", false, fmt.Errorf("folder dialog (%s) returned an empty path", p.name)
		}
		return path, false, nil
	}
	return "", false, fmt.Errorf("no folder dialog available (install zenity or kdialog) — type the path in the editor instead")
}

// OpenBrowser opens url in the default browser (fire-and-forget).
func OpenBrowser(url string) error {
	cmd := exec.Command("xdg-open", url)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("open browser: %w", err)
	}
	return cmd.Process.Release()
}
