// Package config loads, validates, and saves the git-broker-mcp configuration.
//
// The config file is JSON (stdlib only). On POSIX systems it must not be
// readable by group/other (mode 0600); Load refuses world-readable files.
// On Windows the mode-bit check is skipped (Windows ACLs don't map to mode
// bits) — keep the file inside the user profile. Save writes atomically
// (temp file + chmod 0600 + rename) and is used by the config editor.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/glob"
)

// MinSecretLength is the minimum accepted length for a token secret.
const MinSecretLength = 16

// DefaultPath returns the platform-native default config file location:
//   - Windows: %APPDATA%\git-broker-mcp\config.json
//   - macOS:   ~/Library/Application Support/git-broker-mcp/config.json
//   - Linux:   ~/.config/git-broker-mcp/config.json
//
// Both `serve` and the `config` editor default to this path so the
// operator never has to pass --config-file; the flag remains as an override.
// A user-profile location also keeps the file out of reach of other users,
// which matters because the 0600 mode-bit check is skipped on Windows.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("default config path: %w", err)
	}
	return filepath.Join(dir, "git-broker-mcp", "config.json"), nil
}

// Config is the root of the broker configuration file.
type Config struct {
	Server         ServerConfig        `json:"server"`
	Scan           ScanConfig          `json:"scan"`
	ForgeOverrides map[string]string   `json:"forge_overrides,omitempty"`
	HostIdentity   HostIdentity        `json:"host_identity"`
	Tokens         map[string]Token    `json:"tokens"`
	Audit          AuditConfig         `json:"audit"`
	Git            GitConfig           `json:"git,omitempty"`
	Forge          ForgeConfig         `json:"forge,omitempty"`
	Archive        ArchiveConfig       `json:"archive,omitempty"`
	IdentityTools  IdentityToolsConfig `json:"identity_tools,omitempty"`
}

// ServerConfig configures the MCP HTTP listener.
type ServerConfig struct {
	Listen         string   `json:"listen"`
	Endpoint       string   `json:"endpoint"`
	AllowedOrigins []string `json:"allowed_origins,omitempty"`
	// PublicURL is the base URL clients use to reach the broker, e.g.
	// "http://192.168.56.1:8765". Data-plane capability URLs
	// (uploads/downloads) are built from it. Empty means derive from
	// listen (wildcard addresses fall back to 127.0.0.1 with a warning).
	PublicURL string `json:"public_url,omitempty"`
}

// ScanConfig configures repository discovery.
type ScanConfig struct {
	Roots    []string `json:"roots"`
	MaxDepth int      `json:"max_depth"`
	Exclude  []string `json:"exclude,omitempty"`
}

// HostIdentity is the git author identity used for host-side commits.
type HostIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (h HostIdentity) String() string { return h.Name + " <" + h.Email + ">" }

// Token is one bearer credential and its grants. The map key in Config.Tokens
// is the token ID recorded in the audit log; the secret is the bearer
// credential presented by clients.
type Token struct {
	Secret string            `json:"secret"`
	Repos  map[string]string `json:"repos"`
	Push   *PushRules        `json:"push,omitempty"`
}

// PushRules configures per-token branch push rules (enforced by the push tool).
// Glob semantics: see internal/glob. Defaults apply per field: an omitted
// deny list falls back to protecting main and master (an explicit "deny": []
// protects nothing) and an omitted allow list allows every branch.
// Force-push is not configurable: the broker never rewrites published
// history.
type PushRules struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// MarshalJSON preserves the semantic difference between an absent deny list
// (nil → the main/master default applies) and an explicitly empty one
// (non-nil → protects nothing). A plain `omitempty` tag would drop the
// explicit empty list on save and silently re-enable the default.
func (p PushRules) MarshalJSON() ([]byte, error) {
	type alias PushRules
	if p.Deny != nil && len(p.Deny) == 0 {
		return json.Marshal(struct {
			alias
			Deny []string `json:"deny"`
		}{alias(p), p.Deny})
	}
	return json.Marshal(alias(p))
}

// AuditConfig configures the append-only JSONL audit log.
type AuditConfig struct {
	Path string `json:"path"`
}

// GitConfig configures the hardened subprocess executor (internal/gitx).
// All durations are seconds; zero or omitted means the default applies.
type GitConfig struct {
	// Binary overrides the git binary path (must be absolute). Empty means
	// resolve via PATH lookup.
	Binary string `json:"binary,omitempty"`
	// HomeDir overrides the broker-owned HOME for git subprocesses (must be
	// absolute). Empty means a directory under the user config dir, next to
	// the default config.json. Point it at a directory provisioned with the
	// broker's credentials (ssh keys, known_hosts, gitconfig with any
	// credential helper and the host identity) so that fetch and later write
	// tools can authenticate to remotes; the isolated default HOME
	// deliberately cannot see the operator's real home directory.
	HomeDir string `json:"home_dir,omitempty"`
	// TimeoutSeconds is the default per-command timeout (default 30).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// FetchTimeoutSeconds is the timeout for fetch (default 120).
	FetchTimeoutSeconds int `json:"fetch_timeout_seconds,omitempty"`
	// FetchThrottleSeconds is the minimum interval between fetches of one
	// repo (default 30); faster repeat calls are answered from cached state.
	FetchThrottleSeconds int `json:"fetch_throttle_seconds,omitempty"`
	// FetchPrune is the default for the fetch tool's prune input: when true
	// (the default), fetch runs git fetch --prune and remote-tracking refs
	// for branches deleted on origin are removed. Nil means the default
	// (true); the tool input overrides it per call.
	FetchPrune *bool `json:"fetch_prune,omitempty"`
}

// Default git executor settings.
const (
	DefaultGitTimeout       = 30 * time.Second
	DefaultGitFetchTimeout  = 120 * time.Second
	DefaultGitFetchThrottle = 30 * time.Second
)

// Timeout returns the configured default command timeout or the default.
func (g GitConfig) Timeout() time.Duration {
	if g.TimeoutSeconds <= 0 {
		return DefaultGitTimeout
	}
	return time.Duration(g.TimeoutSeconds) * time.Second
}

// FetchTimeout returns the configured fetch timeout or the default.
func (g GitConfig) FetchTimeout() time.Duration {
	if g.FetchTimeoutSeconds <= 0 {
		return DefaultGitFetchTimeout
	}
	return time.Duration(g.FetchTimeoutSeconds) * time.Second
}

// FetchThrottle returns the configured fetch throttle interval or the default.
func (g GitConfig) FetchThrottle() time.Duration {
	if g.FetchThrottleSeconds <= 0 {
		return DefaultGitFetchThrottle
	}
	return time.Duration(g.FetchThrottleSeconds) * time.Second
}

// FetchPruneOr returns the configured fetch prune default, or true when
// unconfigured: fetch prunes stale remote-tracking refs unless the operator
// opts out.
func (g GitConfig) FetchPruneOr() bool {
	if g.FetchPrune == nil {
		return true
	}
	return *g.FetchPrune
}

// ForgeConfig configures the merge-tier forge CLIs (internal/forge): gh for
// GitHub repos, glab for GitLab repos. All fields are optional; omitted
// means the default applies. The broker inherits the host CLIs' existing
// auth — credentials stay on the host and are never exposed to clients.
type ForgeConfig struct {
	// GHBinary / GLABBinary override the forge CLI binary paths (must be
	// absolute). Empty means PATH lookup on first use.
	GHBinary   string `json:"gh_binary,omitempty"`
	GLABBinary string `json:"glab_binary,omitempty"`
	// GHConfigDir / GLABConfigDir point the CLIs at their host credential
	// configuration (must be absolute). Empty means the broker user's
	// standard per-CLI config directory, so the host's existing CLI auth
	// (gh hosts.yml / glab config.yml) is inherited.
	GHConfigDir   string `json:"gh_config_dir,omitempty"`
	GLABConfigDir string `json:"glab_config_dir,omitempty"`
	// MergeMethod is the default merge method for merge_pr: "merge",
	// "squash", or "rebase" (default "merge"). The tool input overrides it
	// per call.
	MergeMethod string `json:"merge_method,omitempty"`
	// DeleteBranch is the default for merge_pr's delete_branch input
	// (default false: source branches are kept after merging).
	DeleteBranch bool `json:"delete_branch,omitempty"`
	// TimeoutSeconds is the per-command timeout for forge CLI calls
	// (default 60).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// DefaultForgeTimeout is the forge CLI per-command timeout when unconfigured.
const DefaultForgeTimeout = 60 * time.Second

// ArchiveConfig configures archive transfer caps. One set is shared by the
// bootstrap archive UPLOAD and the clone archive DOWNLOAD. Size fields are
// in MB (operators think in MB, not bytes); MaxEntries is a plain count.
// Zero or omitted means the default applies. Caps bound disk usage, not
// memory: extraction and transfer stream, but a small compressed archive
// can expand to many GB (decompression bomb) from an untrusted client,
// filling a shared host disk.
// IdentityToolsConfig gates the repo-identity convenience tools
// (set_repo_identity and rewrite_unpushed_identity). Disabled by default:
// the operator enables them deliberately, only when needed, and disables
// them again when done.
type IdentityToolsConfig struct {
	Enabled bool `json:"enabled"`
}

type ArchiveConfig struct {
	// UploadMaxMB caps the compressed archive size — both for client
	// uploads (bootstrap_import declares its size against this cap) and
	// for broker-generated downloads (clone refuses to generate an
	// archive larger than this).
	UploadMaxMB int `json:"upload_max_mb,omitempty"`
	// FileMaxMB caps one extracted file's expanded size.
	FileMaxMB int `json:"file_max_mb,omitempty"`
	// TotalMaxMB caps the total expanded size of one extraction.
	TotalMaxMB int `json:"total_max_mb,omitempty"`
	// MaxEntries caps the number of tar entries one extraction accepts
	// (files, directories, symlinks and metadata headers alike). The size
	// caps do not see empty entries — they add zero content bytes — so
	// the count is bounded separately: each entry still costs path
	// checks, a file creation and bookkeeping.
	MaxEntries int `json:"max_entries,omitempty"`
}

// Archive cap defaults when the config fields are omitted.
const (
	DefaultArchiveUploadMaxMB = 128
	DefaultArchiveFileMaxMB   = 64
	DefaultArchiveTotalMaxMB  = 512
	DefaultArchiveMaxEntries  = 100000
)

// UploadMaxBytes returns the compressed archive cap in bytes.
func (a ArchiveConfig) UploadMaxBytes() int64 {
	mb := a.UploadMaxMB
	if mb <= 0 {
		mb = DefaultArchiveUploadMaxMB
	}
	return int64(mb) << 20
}

// FileMaxBytes returns the per-file expanded cap in bytes.
func (a ArchiveConfig) FileMaxBytes() int64 {
	mb := a.FileMaxMB
	if mb <= 0 {
		mb = DefaultArchiveFileMaxMB
	}
	return int64(mb) << 20
}

// TotalMaxBytes returns the total expanded cap in bytes.
func (a ArchiveConfig) TotalMaxBytes() int64 {
	mb := a.TotalMaxMB
	if mb <= 0 {
		mb = DefaultArchiveTotalMaxMB
	}
	return int64(mb) << 20
}

// EntryCap returns the archive entry-count cap.
func (a ArchiveConfig) EntryCap() int {
	n := a.MaxEntries
	if n <= 0 {
		n = DefaultArchiveMaxEntries
	}
	return n
}

// Timeout returns the configured forge CLI timeout or the default.
func (f ForgeConfig) Timeout() time.Duration {
	if f.TimeoutSeconds <= 0 {
		return DefaultForgeTimeout
	}
	return time.Duration(f.TimeoutSeconds) * time.Second
}

// MergeMethodOr returns the configured default merge method or "merge".
func (f ForgeConfig) MergeMethodOr() string {
	if f.MergeMethod == "" {
		return "merge"
	}
	return f.MergeMethod
}

// Load reads, permission-checks, parses, and validates the config at path.
func Load(path string) (*Config, error) {
	if err := checkPerms(path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := Validate(&cfg); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return &cfg, nil
}

// checkPerms refuses world-readable config files on POSIX.
func checkPerms(path string) error {
	if runtime.GOOS == "windows" {
		return nil // Windows ACLs don't map to mode bits; keep the file in the user profile.
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat config: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("config file %s has mode %04o: group/other permissions must be zero; run `chmod 600 %s`",
			path, fi.Mode().Perm(), path)
	}
	return nil
}

// Validate checks the config and returns all problems found at once.
func Validate(cfg *Config) error {
	var errs []string
	add := func(format string, args ...any) { errs = append(errs, fmt.Sprintf(format, args...)) }

	// server
	if cfg.Server.Listen == "" {
		add("server.listen is required")
	} else if host, port, err := net.SplitHostPort(cfg.Server.Listen); err != nil {
		add("server.listen %q: %v (want host:port)", cfg.Server.Listen, err)
	} else {
		_ = host
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			add("server.listen %q: port must be 1-65535", cfg.Server.Listen)
		}
	}
	if cfg.Server.Endpoint == "" {
		add("server.endpoint is required")
	} else if !strings.HasPrefix(cfg.Server.Endpoint, "/") || strings.Contains(cfg.Server.Endpoint, "..") {
		add("server.endpoint %q must be an absolute path starting with /", cfg.Server.Endpoint)
	}
	for _, o := range cfg.Server.AllowedOrigins {
		if _, err := auth.NormalizeOrigin(o); err != nil {
			add("server.allowed_origins: %v", err)
		}
	}
	if cfg.Server.PublicURL != "" {
		u, err := url.Parse(cfg.Server.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" {
			add("server.public_url %q: must be an http(s)://host[:port] base URL with no path", cfg.Server.PublicURL)
		}
	}

	// scan
	if len(cfg.Scan.Roots) == 0 {
		add("scan.roots must list at least one directory")
	}
	for _, root := range cfg.Scan.Roots {
		fi, err := os.Stat(root)
		if err != nil {
			add("scan root %q: %v", root, err)
		} else if !fi.IsDir() {
			add("scan root %q is not a directory", root)
		}
	}
	if cfg.Scan.MaxDepth < 0 {
		add("scan.max_depth must be >= 0")
	}
	for _, pat := range cfg.Scan.Exclude {
		if _, err := glob.Compile(pat); err != nil {
			add("scan.exclude: %v", err)
		}
	}

	// forge overrides
	for host, forge := range cfg.ForgeOverrides {
		switch forge {
		case "github", "gitlab", "none":
		default:
			add("forge_overrides[%q] = %q: must be github, gitlab, or none", host, forge)
		}
	}

	// host identity
	if cfg.HostIdentity.Name == "" {
		add("host_identity.name is required")
	}
	if !strings.Contains(cfg.HostIdentity.Email, "@") {
		add("host_identity.email %q is invalid", cfg.HostIdentity.Email)
	}

	// tokens
	if len(cfg.Tokens) == 0 {
		add("tokens must define at least one token")
	}
	for id, tok := range cfg.Tokens {
		if id == "" {
			add("token with empty ID")
			continue
		}
		if len(tok.Secret) < MinSecretLength {
			add("token %q: secret must be at least %d characters", id, MinSecretLength)
		}
		if len(tok.Repos) == 0 {
			add("token %q: repos must grant at least one repo", id)
		}
		for repo, tier := range tok.Repos {
			if _, err := acl.ParseTier(tier); err != nil {
				add("token %q repo %q: %v", id, repo, err)
			}
		}
		if tok.Push != nil {
			for _, pat := range tok.Push.Allow {
				if _, err := glob.Compile(pat); err != nil {
					add("token %q push.allow: %v", id, err)
				}
			}
			for _, pat := range tok.Push.Deny {
				if _, err := glob.Compile(pat); err != nil {
					add("token %q push.deny: %v", id, err)
				}
			}
		}
	}

	// audit
	if cfg.Audit.Path == "" {
		add("audit.path is required")
	}

	// git executor
	if cfg.Git.Binary != "" && !filepath.IsAbs(cfg.Git.Binary) {
		add("git.binary %q must be an absolute path", cfg.Git.Binary)
	}
	if cfg.Git.HomeDir != "" && !filepath.IsAbs(cfg.Git.HomeDir) {
		add("git.home_dir %q must be an absolute path", cfg.Git.HomeDir)
	}
	for name, v := range map[string]int{
		"timeout_seconds":        cfg.Git.TimeoutSeconds,
		"fetch_timeout_seconds":  cfg.Git.FetchTimeoutSeconds,
		"fetch_throttle_seconds": cfg.Git.FetchThrottleSeconds,
	} {
		if v < 0 {
			add("git.%s must be >= 0 (0 means the default applies)", name)
		}
	}

	// forge CLIs
	for name, v := range map[string]string{
		"gh_binary":       cfg.Forge.GHBinary,
		"glab_binary":     cfg.Forge.GLABBinary,
		"gh_config_dir":   cfg.Forge.GHConfigDir,
		"glab_config_dir": cfg.Forge.GLABConfigDir,
	} {
		if v != "" && !filepath.IsAbs(v) {
			add("forge.%s %q must be an absolute path", name, v)
		}
	}
	switch cfg.Forge.MergeMethod {
	case "", "merge", "squash", "rebase":
	default:
		add("forge.merge_method %q: must be merge, squash, or rebase", cfg.Forge.MergeMethod)
	}
	if cfg.Forge.TimeoutSeconds < 0 {
		add("forge.timeout_seconds must be >= 0 (0 means the default applies)")
	}

	// archive transfer caps (bootstrap upload + clone download
	// share one set)
	for name, v := range map[string]int{
		"upload_max_mb": cfg.Archive.UploadMaxMB,
		"file_max_mb":   cfg.Archive.FileMaxMB,
		"total_max_mb":  cfg.Archive.TotalMaxMB,
		"max_entries":   cfg.Archive.MaxEntries,
	} {
		if v < 0 {
			add("archive.%s must be >= 0 (0 means the default applies)", name)
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid config:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

// Save validates cfg and writes it to path atomically: temp file in the same
// directory, chmod 0600, then rename over the target.
func Save(path string, cfg *Config) error {
	if err := Validate(cfg); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp config: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod temp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}
