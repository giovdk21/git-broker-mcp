package configui

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// platformPickFolder opens the native macOS folder dialog via osascript
// (choose folder). Cancel makes osascript exit non-zero with a
// "User canceled" error.
func platformPickFolder(ctx context.Context) (path string, cancelled bool, err error) {
	cmd := exec.CommandContext(ctx, "osascript",
		"-e", `POSIX path of (choose folder with prompt "Select a scan root folder (contains git repositories)")`)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr != nil {
		if strings.Contains(stderr.String(), "User canceled") {
			return "", true, nil
		}
		return "", false, fmt.Errorf("folder dialog: %v: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	path = strings.TrimSpace(stdout.String())
	if path == "" {
		return "", false, fmt.Errorf("folder dialog returned an empty path")
	}
	return path, false, nil
}

// OpenBrowser opens url in the default browser (fire-and-forget).
func OpenBrowser(url string) error {
	cmd := exec.Command("open", url)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("open browser: %w", err)
	}
	return cmd.Process.Release()
}
