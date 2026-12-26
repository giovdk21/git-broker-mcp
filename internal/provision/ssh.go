package provision

import (
	"path/filepath"
)

// sshOffer is the per-host SSH guidance. Guided key generation
// (ssh-keygen/ssh-keyscan through the hardened executor) lands on top of
// this; the manual path stays the documented alternative either way.
func (w *wizard) sshOffer(host string) error {
	sshDir := filepath.Join(w.st.HomeDir, ".ssh")
	w.printf("SSH for %s (manual):\n", host)
	w.printf("  ssh-keygen -t ed25519 -f %s -N \"\" -C \"git-broker-mcp %s\"\n",
		filepath.Join(sshDir, "id_ed25519_"+sanitizeHost(host)), host)
	w.printf("  add a Host %s block (IdentityFile, IdentitiesOnly yes) to %s\n",
		host, filepath.Join(sshDir, "config"))
	w.printf("  populate %s (ssh-keyscan %s) — without known_hosts every SSH\n",
		filepath.Join(sshDir, "known_hosts"), host)
	w.printf("  remote fails closed under BatchMode=yes.\n")
	return nil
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
