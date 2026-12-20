package configui

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// platformPickFolder opens the native Windows folder dialog from this
// process (browsers cannot reveal absolute paths to a page): a STA
// PowerShell running System.Windows.Forms.FolderBrowserDialog. The selected
// path is written to stdout; cancel exits with code 3.
func platformPickFolder(ctx context.Context) (path string, cancelled bool, err error) {
	const script = `Add-Type -AssemblyName System.Windows.Forms; ` +
		`$d = New-Object System.Windows.Forms.FolderBrowserDialog; ` +
		`$d.Description = 'Select a scan root folder (contains git repositories)'; ` +
		`$d.ShowNewFolderButton = $false; ` +
		`if ($d.ShowDialog() -eq [System.Windows.Forms.DialogResult]::OK) { ` +
		`[Console]::Out.Write($d.SelectedPath) } else { exit 3 }`
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-STA", "-Command", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr != nil {
		if exitErr, ok := runErr.(*exec.ExitError); ok && exitErr.ExitCode() == 3 {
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
	// rundll32 avoids flashing a console window.
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("open browser: %w", err)
	}
	return cmd.Process.Release()
}
