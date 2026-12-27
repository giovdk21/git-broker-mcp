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
// an operator's existing helper is never overridden), a 0600
// .git-credentials file (created only when missing), and one inert comment
// line per host holding the credential-line template (appended only when no
// line for that host exists yet — all hosts share the one file). The
// template and the edit instructions are produced only when the helper is
// `store` — the file's sole consumer; with any other helper the wizard says
// so instead of pointing at a file that helper never reads. The token
// itself is deliberately NOT captured in the wizard (settled decision:
// manual).
//
// The template is a '#' comment on purpose: git's credential store skips
// lines that do not parse as URLs, so the comment stays inert until the
// operator replaces it with a real credential line, while a literal
// placeholder credential line would be presented to the remote verbatim
// (verified on git 2.56.1: `git credential fill` returns
// `https://<user>:<token>@host` exactly as written).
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
	// .git-credentials: create empty 0600 when missing (never clobber).
	credPath := filepath.Join(gx.Home, ".git-credentials")
	if !exists(credPath) {
		if err := os.WriteFile(credPath, nil, 0o600); err != nil {
			return fmt.Errorf("create .git-credentials: %w", err)
		}
		w.printf("created empty %s (0600)\n", credPath)
		if err := w.verifyPerms(credPath, 0o600); err != nil {
			return err
		}
	}
	if cur == "" || cur == "store" {
		// Per-host template comment — idempotent, and what host #2+ was
		// missing. Only meaningful when the helper is store: it is the one
		// consumer of .git-credentials.
		if err := w.ensureHostTemplate(credPath, host); err != nil {
			return err
		}
		w.printf("edit %s: replace the %s comment line with your real credential line (keep 0600).\n", credPath, host)
		w.printf("  warning: git presents any https:// line in this file literally — never leave\n")
		w.printf("  placeholder credential lines in it. Tokens are never typed into init.\n")
		w.printf("  verify: HOME=%s git ls-remote https://%s/<org>/<repo>.git\n", gx.Home, host)
		w.printf("  (must list refs without prompting). Full guide: docs/provisioning.md\n")
		return nil
	}
	// Any other helper never reads .git-credentials — say so instead of
	// pointing the operator at a file their setup does not use.
	w.printf("note: credential.helper is %q, which does not read %s — provision the\n", cur, credPath)
	w.printf("  %s credential through that helper instead (tokens are never typed into init).\n", host)
	w.printf("  verify: HOME=%s git ls-remote https://%s/<org>/<repo>.git (must list refs without prompting).\n", gx.Home, host)
	return nil
}

// ensureHostTemplate appends the inert per-host template comment to
// .git-credentials unless a line for that host already exists (a real
// credential line or a previous template). Lines match on "@host" or
// "://host" so one host's line never satisfies another's. The file's
// existing line ending is preserved, and a missing trailing newline on the
// last line is respected (the template never glues onto it).
func (w *wizard) ensureHostTemplate(credPath, host string) error {
	data, err := os.ReadFile(credPath)
	if err != nil {
		return fmt.Errorf("read .git-credentials: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "@"+host) || strings.Contains(line, "://"+host) {
			w.printf("%s already has a line for %s — leaving it untouched\n", credPath, host)
			return nil
		}
	}
	eol := "\n"
	if strings.Contains(string(data), "\r\n") {
		eol = "\r\n"
	}
	prefix := ""
	if len(data) > 0 && !strings.HasSuffix(string(data), "\n") {
		prefix = eol
	}
	tmpl := prefix + "# " + host + ": replace this line with https://<your-username>:<your-token>@" + host + eol
	f, err := os.OpenFile(credPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("append %s template: %w", host, err)
	}
	defer f.Close()
	if _, err := f.WriteString(tmpl); err != nil {
		return fmt.Errorf("append %s template: %w", host, err)
	}
	w.printf("appended inert %s template comment to %s (git skips '#' lines until replaced)\n", host, credPath)
	return w.verifyPerms(credPath, 0o600)
}
