package provision

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// sshToolTimeout bounds one ssh-keygen / ssh-keyscan run. Key generation is
// instant; keyscan contacts the network, so the timeout is the outer bound
// (ssh-keyscan has its own per-host timeout inside).
const sshToolTimeout = 60 * time.Second

// sshOffer is the per-host SSH flow: guided key generation with the settled
// safety defaults, an append-only .ssh/config Host block, and an optional
// ssh-keyscan known_hosts step with a trust-on-first-use warning. Every
// step can be skipped, in which case manual instructions are printed — the
// manual path stays a fully supported alternative.
func (w *wizard) sshOffer(host string) error {
	yes, err := w.confirm("Set up SSH access for "+host+"?", false)
	if err != nil {
		return err
	}
	if !yes {
		w.printManualSSH(host)
		return nil
	}
	keyPath := filepath.Join(w.st.HomeDir, ".ssh", "id_ed25519_"+sanitizeHost(host))
	switch {
	case exists(keyPath) || exists(keyPath+".pub"):
		w.printf("key %s already exists — leaving it untouched (init never overwrites keys)\n", keyPath)
	default:
		gen, err := w.confirm("Generate a new ed25519 key for "+host+"?", false)
		if err != nil {
			return err
		}
		if gen {
			if err := w.generateKey(host, keyPath); err != nil {
				return err
			}
		} else {
			w.printManualSSH(host)
		}
	}
	if exists(keyPath) {
		if err := w.ensureHostBlock(host, keyPath); err != nil {
			return err
		}
	}
	return w.knownHostsOffer(host)
}

// printManualSSH prints the do-it-yourself SSH instructions for one host.
func (w *wizard) printManualSSH(host string) {
	sshDir := filepath.Join(w.st.HomeDir, ".ssh")
	w.printf("SSH for %s (manual):\n", host)
	w.printf("  ssh-keygen -t ed25519 -f %s -N \"\" -C \"git-broker-mcp %s\"\n",
		filepath.Join(sshDir, "id_ed25519_"+sanitizeHost(host)), host)
	w.printf("  add a Host %s block (IdentityFile, IdentitiesOnly yes) to %s\n",
		host, filepath.Join(sshDir, "config"))
	w.printf("  populate %s (ssh-keyscan %s) — without known_hosts every SSH\n",
		filepath.Join(sshDir, "known_hosts"), host)
	w.printf("  remote fails closed under BatchMode=yes.\n")
}

// generateKey runs ssh-keygen with the settled safety defaults: binary
// resolved via gitx.ResolveBinary (configured path or PATH, .exe-aware),
// direct argv (never a shell), context timeout, the executor's whitelist
// env, -t ed25519, per-host filename, -N "" (empty passphrase — broker
// subprocesses are non-interactive: GIT_TERMINAL_PROMPT=0, askpass exits 1,
// BatchMode=yes, and SSH_AUTH_SOCK is deliberately not in the env
// whitelist, so a passphrase-protected key would be unusable; protection
// comes from the 0700 broker HOME + 0600 key file + the host trust
// boundary), -C comment, -q. It refuses to overwrite an existing key and
// verifies the resulting private-key permissions.
func (w *wizard) generateKey(host, keyPath string) error {
	if exists(keyPath) || exists(keyPath+".pub") {
		return fmt.Errorf("refusing to overwrite existing key %s", keyPath)
	}
	gx, err := w.executor()
	if err != nil {
		return err
	}
	keygen, err := gitx.ResolveBinary(w.opts.SSHKeygenPath, "ssh-keygen")
	if err != nil {
		return fmt.Errorf("ssh-keygen not found (install OpenSSH or skip SSH setup): %w", err)
	}
	args := []string{"-t", "ed25519", "-f", keyPath, "-N", "", "-C", "git-broker-mcp " + host, "-q"}
	if _, err := gx.RunExternal(w.ctx, gx.Home, sshToolTimeout, keygen, nil, args...); err != nil {
		return fmt.Errorf("ssh-keygen: %w", err)
	}
	if err := w.verifyPerms(keyPath, 0o600); err != nil {
		return err
	}
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return fmt.Errorf("read public key: %w", err)
	}
	w.printf("generated %s (private key 0600)\n", keyPath)
	w.printf("public key — add it as a deploy/user key on %s with the scopes you need:\n%s", host, pub)
	return nil
}

// ensureHostBlock appends a Host block for host to .ssh/config (created
// 0600 when missing). Append-only: when a Host block for the host is
// already present, the file is left untouched. The IdentityFile is an
// absolute path so it resolves identically regardless of how the local
// ssh expands ~.
func (w *wizard) ensureHostBlock(host, keyPath string) error {
	configPath := filepath.Join(w.st.HomeDir, ".ssh", "config")
	if data, err := os.ReadFile(configPath); err == nil && hasHostBlock(string(data), host) {
		w.printf("%s already has a Host %s block — leaving it untouched\n", configPath, host)
		return nil
	}
	block := fmt.Sprintf("\nHost %s\n    IdentityFile %s\n    IdentitiesOnly yes\n", host, keyPath)
	f, err := os.OpenFile(configPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", configPath, err)
	}
	defer f.Close()
	if _, err := f.WriteString(block); err != nil {
		return fmt.Errorf("write %s: %w", configPath, err)
	}
	w.printf("appended Host %s block to %s\n", host, configPath)
	return w.verifyPerms(configPath, 0o600)
}

// hasHostBlock reports whether an ssh config already carries a Host line
// naming host (keyword and pattern match are case-insensitive in ssh).
func hasHostBlock(config, host string) bool {
	for _, line := range strings.Split(config, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.EqualFold(fields[0], "Host") {
			continue
		}
		for _, pattern := range fields[1:] {
			if strings.EqualFold(pattern, host) {
				return true
			}
		}
	}
	return false
}

// knownHostsOffer offers to populate known_hosts via ssh-keyscan. The
// default is No (manual-first): scanning accepts host keys over the network
// without verification, so automation requires an explicit Yes. Declining
// prints the full manual procedure with out-of-band fingerprint
// verification. Without known_hosts every SSH remote fails closed under
// BatchMode=yes.
func (w *wizard) knownHostsOffer(host string) error {
	khPath := filepath.Join(w.st.HomeDir, ".ssh", "known_hosts")
	w.printf("known_hosts: without an entry for %s every SSH remote fails closed under BatchMode=yes.\n", host)
	yes, err := w.confirm("Populate known_hosts for "+host+" via ssh-keyscan (network; trust-on-first-use — a MITM on first contact becomes trusted)", false)
	if err != nil {
		return err
	}
	if !yes {
		w.printManualKnownHosts(host)
		return nil
	}
	return w.runKeyscan(host, khPath)
}

// printManualKnownHosts prints the manual known_hosts procedure for one
// host: out-of-band fingerprint verification first, then the commands, with
// the TOFU/MITM risk stated and a link to the canonical docs section.
func (w *wizard) printManualKnownHosts(host string) {
	khPath := filepath.Join(w.st.HomeDir, ".ssh", "known_hosts")
	w.printf("known_hosts for %s — provision MANUALLY (recommended over automation):\n", host)
	w.printf("  1. Get %s's host-key fingerprint OUT OF BAND — from the forge's\n", host)
	w.printf("     published fingerprints page or docs, over a channel you already trust.\n")
	w.printf("     Never trust a fingerprint fetched over the same network path you are\n")
	w.printf("     about to trust.\n")
	w.printf("  2. Add the host key to %s (created 0600):\n", khPath)
	w.printf("       ssh-keyscan %s >> %s\n", host, khPath)
	w.printf("     or copy a verified entry from another machine you trust.\n")
	w.printf("  3. Verify BEFORE first use: ssh-keygen -lf %s\n", khPath)
	w.printf("     and compare the SHA256 fingerprint with the out-of-band value.\n")
	w.printf("Why manual-first: ssh-keyscan alone is trust-on-first-use — a man-in-the-middle\n")
	w.printf("on first contact becomes trusted permanently (TOFU/MITM risk).\n")
	w.printf("Full procedure: docs/configuration.md#manually-provisioning-ssh-known_hosts\n")
}

// runKeyscan scans host's host keys, displays the SHA256 fingerprint via
// ssh-keygen -lf, and appends the result to known_hosts (created 0600).
// The trust-on-first-use warning is printed before scanning — automation
// must never run silently. Idempotent: a host that already has an entry is
// left untouched (hashed |1| entries cannot be matched — documented
// limitation).
func (w *wizard) runKeyscan(host, khPath string) error {
	if data, err := os.ReadFile(khPath); err == nil && knownHostsHas(string(data), host) {
		w.printf("%s already has an entry for %s — leaving it untouched\n", khPath, host)
		return nil
	}
	w.printf("WARNING: ssh-keyscan is trust-on-first-use — the scanned key is accepted without\n")
	w.printf("verification; a man-in-the-middle on first contact becomes trusted permanently.\n")
	w.printf("Check the fingerprint below against %s's published fingerprints (out of band).\n", host)
	gx, err := w.executor()
	if err != nil {
		return err
	}
	keyscan, err := gitx.ResolveBinary(w.opts.SSHKeyscanPath, "ssh-keyscan")
	if err != nil {
		return fmt.Errorf("ssh-keyscan not found (install OpenSSH or skip): %w", err)
	}
	r, err := gx.RunExternal(w.ctx, gx.Home, sshToolTimeout, keyscan, nil, host)
	if err != nil {
		return fmt.Errorf("ssh-keyscan %s: %w", host, err)
	}
	out := strings.TrimSpace(r.Stdout)
	if out == "" {
		return fmt.Errorf("ssh-keyscan %s produced no output (host unreachable or no keys offered)", host)
	}

	// Fingerprint display via ssh-keygen -lf on a temp file (0600).
	keygen, kerr := gitx.ResolveBinary(w.opts.SSHKeygenPath, "ssh-keygen")
	if kerr == nil {
		tmp, terr := os.CreateTemp(filepath.Dir(khPath), ".keyscan-*.tmp")
		if terr == nil {
			tmpName := tmp.Name()
			defer os.Remove(tmpName)
			if _, terr = tmp.WriteString(out + "\n"); terr == nil {
				terr = tmp.Close()
			} else {
				tmp.Close()
			}
			if terr == nil {
				if fp, ferr := gx.RunExternal(w.ctx, gx.Home, sshToolTimeout, keygen, nil, "-lf", tmpName); ferr == nil {
					w.printf("fingerprint: %s\n", strings.TrimSpace(fp.Stdout))
					w.printf("verify it against %s's published fingerprints before trusting this host.\n", host)
				} else {
					w.printf("WARNING: fingerprint display failed (%v) — verify the host key manually.\n", ferr)
				}
			}
		}
	}

	f, err := os.OpenFile(khPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", khPath, err)
	}
	defer f.Close()
	if _, err := f.WriteString(out + "\n"); err != nil {
		return fmt.Errorf("write %s: %w", khPath, err)
	}
	w.printf("appended %s host key(s) to %s\n", host, khPath)
	return w.verifyPerms(khPath, 0o600)
}

// knownHostsHas reports whether known_hosts data already carries a
// plaintext entry for host. Hashed (|1|...) entries cannot be matched
// lexically — a documented limitation; re-scanning then appends a second
// plaintext entry, which ssh tolerates.
func knownHostsHas(data, host string) bool {
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == host {
			return true
		}
	}
	return false
}

// sanitizeHost maps a validated hostname to a filename-safe string for
// per-host key files (id_ed25519_<host>).
func sanitizeHost(host string) string {
	out := make([]rune, 0, len(host))
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	return string(out)
}
