// Package gitx will contain the hardened subprocess executor for git, gh,
// and glab: direct argv (never shell interpolation), an isolated whitelist
// environment, non-interactive settings (GIT_TERMINAL_PROMPT=0, askpass
// disabled), subprocess timeouts, and explicit binary resolution
// (configurable paths + LookPath fallback, .exe aware on Windows).
//
// It is built out in phase 2; phase 1 does not execute any subprocesses.
package gitx
