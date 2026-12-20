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
// Built out in phase 2; phase 1 executed no subprocesses. Later phases
// (write tools, forge CLIs) extend the env whitelist deliberately — never by
// inheriting the server's full environment.
package gitx
