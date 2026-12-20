// Package gitx is the hardened subprocess executor for git, gh, and glab:
// direct argv (never shell interpolation), an isolated whitelist environment,
// non-interactive settings (GIT_TERMINAL_PROMPT=0, askpass disabled, ssh
// BatchMode), subprocess timeouts, and explicit binary resolution
// (configurable paths + LookPath fallback, .exe aware on Windows).
//
// It also provides the per-repo keyed mutex (Locker) that serializes all
// operations touching one repo, and Error — the broker-wide structured error
// type (code, message, retryable flag) used by every tool.
//
// The env whitelist grows only by deliberate, reviewed additions (write
// tools, forge CLIs) — never by inheriting the server's full environment.
package gitx
