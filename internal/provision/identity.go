package provision

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// identityStep asks for the host identity and writes it to the broker
// HOME's .gitconfig via `git config --global` through the isolated executor
// — the same file the config editor's host_identity prefill
// (gitIdentityHint) reads. Existing values become the prompt defaults, and
// only changed values are written, so re-runs never clobber.
func (w *wizard) identityStep() error {
	gx, err := w.executor()
	if err != nil {
		return err
	}
	var curName, curEmail string
	if r, err := gx.Git(w.ctx, gx.Home, "config", "--global", "user.name"); err == nil {
		curName = strings.TrimSpace(r.Stdout)
	}
	if r, err := gx.Git(w.ctx, gx.Home, "config", "--global", "user.email"); err == nil {
		curEmail = strings.TrimSpace(r.Stdout)
	}
	defName := curName
	if defName == "" {
		defName = "Host Broker"
	}
	defEmail := curEmail
	if defEmail == "" {
		defEmail = "broker@host.local"
	}

	name, err := w.prompt("Host identity name", defName)
	if err != nil {
		return err
	}
	email, err := w.prompt("Host identity email", defEmail)
	if err != nil {
		return err
	}
	for !strings.Contains(email, "@") {
		w.printf("email %q looks invalid (want name@host)\n", email)
		email, err = w.prompt("Host identity email", defEmail)
		if err != nil {
			return err
		}
	}

	if name != curName {
		if _, err := gx.Git(w.ctx, gx.Home, "config", "--global", "user.name", name); err != nil {
			return fmt.Errorf("write user.name: %w", err)
		}
		w.printf("wrote user.name to %s\n", filepath.Join(gx.Home, ".gitconfig"))
	}
	if email != curEmail {
		if _, err := gx.Git(w.ctx, gx.Home, "config", "--global", "user.email", email); err != nil {
			return fmt.Errorf("write user.email: %w", err)
		}
		w.printf("wrote user.email to %s\n", filepath.Join(gx.Home, ".gitconfig"))
	}
	if name == curName && email == curEmail {
		w.printf("identity unchanged (already provisioned)\n")
	}
	return w.verifyPerms(filepath.Join(gx.Home, ".gitconfig"), 0o600)
}

// httpsOffer ensures the HTTPS credential structure for one host: the
// [credential] helper stanza in .gitconfig (only when no helper is set —
// an operator's existing helper is never overridden) and an empty 0600
// .git-credentials file (created only when missing). The token itself is
// deliberately NOT captured in the wizard (settled decision: manual); exact
// instructions are printed.
func (w *wizard) httpsOffer(host string) error {
	yes, err := w.confirm("Set up HTTPS credential structure for "+host+"?", false)
	if err != nil {
		return err
	}
	if !yes {
		return nil
	}
	gx, err := w.executor()
	if err != nil {
		return err
	}
	// Credential helper: set `store` only when no helper is configured.
	var cur string
	if r, err := gx.Git(w.ctx, gx.Home, "config", "--global", "credential.helper"); err == nil {
		cur = strings.TrimSpace(r.Stdout)
	}
	if cur == "" {
		if _, err := gx.Git(w.ctx, gx.Home, "config", "--global", "credential.helper", "store"); err != nil {
			return fmt.Errorf("write credential.helper: %w", err)
		}
		w.printf("set credential.helper=store in %s\n", filepath.Join(gx.Home, ".gitconfig"))
	} else {
		w.printf("credential.helper is already set to %q — leaving it untouched\n", cur)
	}
	// Empty .git-credentials, created only when missing (never clobber).
	credPath := filepath.Join(gx.Home, ".git-credentials")
	if !exists(credPath) {
		if err := os.WriteFile(credPath, nil, 0o600); err != nil {
			return fmt.Errorf("create .git-credentials: %w", err)
		}
		w.printf("created empty %s (0600)\n", credPath)
		if err := w.verifyPerms(credPath, 0o600); err != nil {
			return err
		}
	} else {
		w.printf("%s already exists — leaving it untouched\n", credPath)
	}
	w.printf("manual step: add https://<user>:<token>@%s lines to %s (keep it 0600),\n", host, credPath)
	w.printf("  or configure a different credential helper. Tokens are never typed into init.\n")
	return nil
}
