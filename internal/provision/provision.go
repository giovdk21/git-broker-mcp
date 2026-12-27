// Package provision implements the `git-broker-mcp init` wizard: guided,
// idempotent provisioning of the config directory and the broker-owned HOME
// (git identity, SSH keys, known_hosts, HTTPS credential structure).
//
// Design invariants:
//   - Stdlib only. The prompt loop runs over injected io.Reader/io.Writer,
//     so tests script stdin exactly; there is no global os.Stdin dependence.
//   - Idempotent and never clobbering: existing files, keys, and config are
//     detected and left untouched; only missing pieces are added.
//   - Every subprocess (git, ssh-keygen, ssh-keyscan) runs through the
//     hardened gitx executor: direct argv, whitelist environment, timeouts,
//     process-tree kill.
//   - Directory and file creation is followed by a POSIX permission check
//     (gitx.CheckPerms, mirroring config.checkPerms strictness); mode bits
//     are no-ops on Windows per project convention.
//
// init deliberately does NOT write config.json or scan roots (the config
// editor owns those), does not capture HTTPS tokens (manual; printed
// instructions), and does not generate Caddyfiles (it prints a pointer to
// docs/reverse-proxy.md).
package provision

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// Options configures one init run.
type Options struct {
	// ConfigPath is the config file location. Its parent directory is the
	// config directory init creates, and its existence is detected and
	// reported. init never writes the file itself. Required.
	ConfigPath string
	// HomeDir is the broker HOME to provision. Empty means the standard
	// default (gitx.DefaultHomeDir — the same directory gitx.New uses).
	// Mirrors git.home_dir; operators using a custom git.home_dir provision
	// that directory manually (documented).
	HomeDir string
	// In and Out carry the wizard conversation. Nil defaults to
	// os.Stdin/os.Stdout.
	In  io.Reader
	Out io.Writer
	// NoInput runs non-interactively: directories + structure only, then
	// printed manual instructions. For scripting.
	NoInput bool
	// KeyscanHosts lists hosts for which ssh-keyscan automation is
	// EXPLICITLY enabled (the --keyscan flag, repeatable). Honored in
	// --no-input mode: those hosts are scanned after the structure is
	// created (with the TOFU warning and fingerprint display). Interactive
	// mode ignores the list (it asks per host, default No) and prints a
	// note. Manual known_hosts provisioning remains the default everywhere.
	KeyscanHosts []string
	// Binary overrides (absolute paths; empty = PATH lookup through
	// gitx.ResolveBinary, .exe-aware on Windows). Also the test seam for
	// fake ssh tooling (internal/provision/fakessh).
	GitPath        string
	SSHKeygenPath  string
	SSHKeyscanPath string
}

// State is the detected provisioning state before the wizard runs.
type State struct {
	ConfigDir      string
	ConfigExists   bool
	HomeDir        string
	HomeExists     bool
	Gitconfig      bool // <home>/.gitconfig
	SSHDir         bool // <home>/.ssh/
	SSHConfig      bool // <home>/.ssh/config
	KnownHosts     bool // <home>/.ssh/known_hosts
	GitCredentials bool // <home>/.git-credentials
}

// Detect reads the existing provisioning state for opts. It never creates
// or modifies anything.
func Detect(opts Options) (State, error) {
	if opts.ConfigPath == "" {
		return State{}, errors.New("provision: ConfigPath is required")
	}
	home := opts.HomeDir
	if home == "" {
		var err error
		home, err = gitx.DefaultHomeDir()
		if err != nil {
			return State{}, err
		}
	}
	st := State{
		ConfigDir:      filepath.Dir(opts.ConfigPath),
		ConfigExists:   exists(opts.ConfigPath),
		HomeDir:        home,
		HomeExists:     isDir(home),
		Gitconfig:      exists(filepath.Join(home, ".gitconfig")),
		SSHDir:         isDir(filepath.Join(home, ".ssh")),
		SSHConfig:      exists(filepath.Join(home, ".ssh", "config")),
		KnownHosts:     exists(filepath.Join(home, ".ssh", "known_hosts")),
		GitCredentials: exists(filepath.Join(home, ".git-credentials")),
	}
	return st, nil
}

// Run executes the wizard (or the --no-input structure-only path).
func Run(ctx context.Context, opts Options) error {
	st, err := Detect(opts)
	if err != nil {
		return err
	}
	in := opts.In
	if in == nil {
		in = os.Stdin
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	w := &wizard{
		ctx:  ctx,
		opts: opts,
		st:   st,
		in:   bufio.NewReader(in),
		out:  out,
	}
	return w.run()
}

// wizard is one interactive init conversation.
type wizard struct {
	ctx  context.Context
	opts Options
	st   State
	in   *bufio.Reader
	out  io.Writer
	gx   *gitx.Executor
}

func (w *wizard) printf(format string, args ...any) {
	fmt.Fprintf(w.out, format, args...)
}

// executor returns the hardened gitx executor for the target broker HOME,
// constructing it lazily. gitx.New re-runs PrepareHome, so the HOME shape
// is guaranteed even when the executor is the first thing to touch it.
func (w *wizard) executor() (*gitx.Executor, error) {
	if w.gx != nil {
		return w.gx, nil
	}
	gx, err := gitx.New(gitx.Options{GitPath: w.opts.GitPath, HomeDir: w.st.HomeDir})
	if err != nil {
		return nil, fmt.Errorf("git executor (is git installed?): %w", err)
	}
	w.gx = gx
	return gx, nil
}

func (w *wizard) run() error {
	w.reportState()
	if w.opts.NoInput {
		if err := w.createStructure(); err != nil {
			return err
		}
		// ssh-keyscan automation is skipped in --no-input mode unless
		// explicitly enabled per host via --keyscan (manual-first default:
		// scanning accepts host keys over the network without verification).
		for _, host := range w.opts.KeyscanHosts {
			if err := validateHost(host); err != nil {
				w.printf("skipping --keyscan %q: %v\n", host, err)
				continue
			}
			w.printf("\n--- %s ---\n", host)
			w.printf("ssh-keyscan automation explicitly enabled for %s via --keyscan.\n", host)
			if err := w.runKeyscan(host, filepath.Join(w.st.HomeDir, ".ssh", "known_hosts")); err != nil {
				return err
			}
		}
		w.printManualInstructions()
		w.summary()
		return nil
	}
	if len(w.opts.KeyscanHosts) > 0 {
		w.printf("note: --keyscan applies to --no-input mode; interactive mode asks per host (default No).\n\n")
	}
	if err := w.createStructure(); err != nil {
		return err
	}
	if err := w.identityStep(); err != nil {
		return err
	}
	if err := w.hostsLoop(); err != nil {
		return err
	}
	w.summary()
	return nil
}

// reportState prints what already exists. Nothing is modified here.
func (w *wizard) reportState() {
	yn := func(b bool) string {
		if b {
			return "present"
		}
		return "absent"
	}
	w.printf("git-broker-mcp init — broker provisioning wizard\n\n")
	w.printf("Config file:  %s (%s; init never writes it — the config editor does)\n", w.opts.ConfigPath, yn(w.st.ConfigExists))
	w.printf("Config dir:   %s (%s)\n", w.st.ConfigDir, yn(isDir(w.st.ConfigDir)))
	w.printf("Broker HOME:  %s (%s)\n", w.st.HomeDir, yn(w.st.HomeExists))
	w.printf("  .gitconfig: %s\n", yn(w.st.Gitconfig))
	w.printf("  .ssh/:      %s\n", yn(w.st.SSHDir))
	w.printf("  .ssh/config: %s\n", yn(w.st.SSHConfig))
	w.printf("  known_hosts: %s\n", yn(w.st.KnownHosts))
	w.printf("  .git-credentials: %s\n", yn(w.st.GitCredentials))
	w.printf("\nExisting files and keys are never overwritten; only missing pieces are added.\n\n")
}

// createStructure creates the config directory, the broker HOME shape
// (via gitx.PrepareHome — the single source of truth), and the .ssh
// directory, each followed by a POSIX permission verification.
func (w *wizard) createStructure() error {
	if err := w.ensureDir(w.st.ConfigDir, "config directory"); err != nil {
		return err
	}
	if _, _, err := gitx.PrepareHome(w.st.HomeDir); err != nil {
		return err
	}
	w.printf("broker HOME ready: %s\n", w.st.HomeDir)
	if err := w.verifyPerms(w.st.HomeDir, 0o700); err != nil {
		return err
	}
	if err := w.ensureDir(filepath.Join(w.st.HomeDir, ".ssh"), "ssh directory"); err != nil {
		return err
	}
	return nil
}

// ensureDir creates path (0700) when missing and verifies permissions,
// warning loudly when the OS or filesystem defeated the mode bits.
func (w *wizard) ensureDir(path, label string) error {
	if fi, err := os.Stat(path); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("%s %s exists and is not a directory", label, path)
		}
		w.printf("%s already exists: %s\n", label, path)
		return w.verifyPerms(path, 0o700)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("create %s %s: %w", label, path, err)
	}
	w.printf("created %s: %s (0700)\n", label, path)
	return w.verifyPerms(path, 0o700)
}

// verifyPerms checks path's mode bits (POSIX; no-op on Windows). On
// mismatch it tries one corrective chmod and then warns loudly if the
// OS/umask still defeated the intended mode — init does not abort, but the
// operator is told exactly what to fix.
func (w *wizard) verifyPerms(path string, mode os.FileMode) error {
	if err := gitx.CheckPerms(path); err != nil {
		_ = os.Chmod(path, mode)
		if err2 := gitx.CheckPerms(path); err2 != nil {
			w.printf("WARNING: %v\n", err2)
			w.printf("WARNING: fix manually (e.g. chmod %o %s) — the broker refuses group/other-readable credentials\n", mode, path)
		}
	}
	return nil
}

// prompt asks one line-based question; empty input accepts def. EOF aborts
// the wizard with a clear message (re-run to continue — everything so far
// is idempotent).
func (w *wizard) prompt(label, def string) (string, error) {
	if def != "" {
		w.printf("%s [%s]: ", label, def)
	} else {
		w.printf("%s: ", label)
	}
	line, err := w.in.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", errors.New("input closed (EOF) — re-run init to continue; nothing existing was modified")
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return def, nil
	}
	return line, nil
}

// confirm asks a yes/no question; empty input accepts the default.
func (w *wizard) confirm(label string, def bool) (bool, error) {
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	for {
		ans, err := w.prompt(label+" ["+hint+"]", "")
		if err != nil {
			return false, err
		}
		switch strings.ToLower(ans) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		case "":
			return def, nil
		}
		w.printf("please answer y or n\n")
	}
}

// hostPattern validates a forge hostname: alnum at both ends, dots, dashes,
// underscores inside. No leading dash (option injection), no whitespace,
// slashes, or colons — the host flows into ssh argv and config files.
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

// validateHost checks a hostname from the wizard.
func validateHost(host string) error {
	if !hostPattern.MatchString(host) {
		return fmt.Errorf("invalid hostname %q (want letters/digits/dots/dashes, no spaces or leading dash)", host)
	}
	return nil
}

// guessForge mirrors the broker's origin heuristics for a bare hostname.
func guessForge(host string) string {
	h := strings.ToLower(host)
	switch {
	case strings.Contains(h, "github"):
		return "github"
	case strings.Contains(h, "gitlab"):
		return "gitlab"
	}
	return "none"
}

// hostsLoop asks which forge hosts the repos will use and walks each one.
func (w *wizard) hostsLoop() error {
	answer, err := w.prompt("Forge hosts your repos use (hostnames from your remote URLs, comma-separated — e.g. github.com,gitlab.com; empty to skip)", "")
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var hosts []string
	for _, h := range strings.Split(answer, ",") {
		h = strings.TrimSpace(h)
		if h == "" || seen[strings.ToLower(h)] {
			continue
		}
		seen[strings.ToLower(h)] = true
		hosts = append(hosts, h)
	}
	for _, host := range hosts {
		if err := validateHost(host); err != nil {
			w.printf("skipping %q: %v\n", host, err)
			continue
		}
		w.printf("\n--- %s ---\n", host)
		if err := w.hostStep(host); err != nil {
			return err
		}
	}
	return nil
}

// hostStep walks one forge host: forge type, SSH, HTTPS, forge CLI hint.
func (w *wizard) hostStep(host string) error {
	forge, err := w.prompt("Forge type for "+host+" (github/gitlab/none)", guessForge(host))
	if err != nil {
		return err
	}
	switch forge {
	case "github", "gitlab", "none":
	default:
		w.printf("unknown forge type %q — skipping %s\n", forge, host)
		return nil
	}
	if forge != "none" && guessForge(host) == "none" {
		w.printf("note: %s is a custom host — set forge_overrides in the config editor's\n", host)
		w.printf("      Advanced section (init does not write config.json).\n")
	}
	if err := w.sshOffer(host); err != nil {
		return err
	}
	if err := w.httpsOffer(host); err != nil {
		return err
	}
	w.printf("forge CLI: gh/glab auth is inherited from the host user's CLI config\n")
	w.printf("  (e.g. run `gh auth login --hostname %s` as the broker user), or set\n", host)
	w.printf("  forge.gh_config_dir / forge.glab_config_dir in the config editor.\n")
	return nil
}

// summary prints the next steps, including the reverse-proxy guide
// pointer for operators exposing the broker beyond localhost.
func (w *wizard) summary() {
	w.printf("\nNext steps:\n")
	w.printf("  1. Test the broker credentials and clone your repos into a folder you will\n")
	w.printf("     use as a scan root (one folder, e.g. ~/repos, or per forge, e.g.\n")
	w.printf("     ~/repos/github + ~/repos/gitlab) — the config editor scans existing\n")
	w.printf("     clones; it does not clone. Verify: HOME=%s git ls-remote <remote-url>\n", w.st.HomeDir)
	w.printf("     (must list refs without prompting). Clone methods (plain git CLI with\n")
	w.printf("     HOME above, or gh/glab repo clone as yourself):\n")
	w.printf("     docs/provisioning.md#cloning-repos-into-a-scan-root\n")
	w.printf("  2. Run `git-broker-mcp config` to create the config file (scan roots,\n")
	w.printf("     tokens, ACLs). The editor prefills host_identity from the broker\n")
	w.printf("     HOME's .gitconfig written above.\n")
	w.printf("  3. Run `git-broker-mcp serve` (or just `git-broker-mcp`).\n")
	w.printf("Exposing the broker beyond localhost? Terminate TLS at a reverse proxy —\n")
	w.printf("see docs/reverse-proxy.md (server.public_url must point at the proxy).\n")
	w.printf("Manual provisioning reference: docs/provisioning.md (linked from README\n")
	w.printf("Getting started step 1).\n")
}

// printManualInstructions is the --no-input path's guidance: everything the
// interactive wizard would have done, as manual steps.
func (w *wizard) printManualInstructions() {
	home := w.st.HomeDir
	w.printf("\nStructure created. Manual provisioning steps:\n\n")
	w.printf("  1. Git identity (used for host-side commits and the config editor's\n")
	w.printf("     host_identity prefill):\n")
	w.printf("       HOME=%s git config --global user.name \"Host Broker\"\n", home)
	w.printf("       HOME=%s git config --global user.email broker@host.local\n", home)
	w.printf("  2. SSH remotes: put per-host keys in %s (0700) — e.g. generate with\n", filepath.Join(home, ".ssh"))
	w.printf("     ssh-keygen -t ed25519 -f %s/id_ed25519_<host> -N \"\" -C \"git-broker-mcp <host>\"\n", filepath.Join(home, ".ssh"))
	w.printf("     and add a Host <host> block (IdentityFile, IdentitiesOnly yes) to\n")
	w.printf("     %s.\n", filepath.Join(home, ".ssh", "config"))
	w.printf("     known_hosts: provision MANUALLY per\n")
	w.printf("     docs/configuration.md#manually-provisioning-ssh-known_hosts — verify the host-key\n")
	w.printf("     fingerprint out of band before first use (ssh-keyscan alone is trust-on-first-use).\n")
	w.printf("     Automation is an explicit opt-in: --keyscan <host>. Without known_hosts every SSH\n")
	w.printf("     remote fails closed under BatchMode=yes.\n")
	w.printf("  3. HTTPS remotes: set credential.helper store and add one\n")
	w.printf("     https://<user>:<token>@<host> line per host to %s (0600).\n", filepath.Join(home, ".git-credentials"))
	w.printf("     Optional: '#' comment lines are skipped by git — safe as in-file templates.\n")
	w.printf("     Never leave literal placeholder credential lines: git presents them as-is.\n")
	w.printf("     Verify: HOME=%s git ls-remote https://<host>/<org>/<repo>.git (no prompt).\n", home)
	w.printf("  4. Forge CLIs: gh/glab auth is inherited from the host user's CLI config.\n")
	w.printf("  5. Clone your repos into a scan-root folder (plain git CLI with HOME above,\n")
	w.printf("     or gh/glab repo clone as yourself) — the config editor scans existing\n")
	w.printf("     clones; it does not clone. See docs/provisioning.md.\n")
	w.printf("\nThen run `git-broker-mcp config`.\n")
}

// exists reports whether path exists (any type).
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// isDir reports whether path exists and is a directory.
func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
