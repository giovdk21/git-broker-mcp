// Command git-broker-mcp runs the git broker: an MCP server that exposes
// operator-placed clones on a hardened host to agent clients, with per-token
// ACLs, host-side forge routing, and an audit log.
//
// Subcommands:
//
//	git-broker-mcp serve  --config-file config.json   (default; long-running server)
//	git-broker-mcp config [--config-file config.json] [--no-browser] [--port port]  (one-shot config UI)
//	git-broker-mcp rotate-token [--config-file config.json] <token-id>  (confirmed secret rotation)
//	git-broker-mcp init   [--config-file config.json] [--home-dir dir] [--no-input] [--keyscan host]  (provisioning wizard)
//	git-broker-mcp help                                 (top-level usage)
//	git-broker-mcp --version                            (print version and exit)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/acl"
	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/auth"
	"github.com/giovdk21/git-broker-mcp/internal/config"
	"github.com/giovdk21/git-broker-mcp/internal/configui"
	"github.com/giovdk21/git-broker-mcp/internal/dataplane"
	"github.com/giovdk21/git-broker-mcp/internal/forge"
	"github.com/giovdk21/git-broker-mcp/internal/gitx"
	"github.com/giovdk21/git-broker-mcp/internal/provision"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
	"github.com/giovdk21/git-broker-mcp/internal/tools"
)

// Version is set at build time via -ldflags "-X main.Version=..."
// (GoReleaser injects the release tag); a plain go build keeps the
// "dev" default.
var Version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "-help", "help":
			printUsage(os.Stdout)
			return 0
		case "--version", "-version", "version":
			fmt.Fprintf(os.Stdout, "git-broker-mcp %s\n", Version)
			return 0
		}
	}
	cmd := "serve"
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		cmd = args[0]
		args = args[1:]
	}
	switch cmd {
	case "serve":
		return runServe(args)
	case "config":
		return runConfig(args)
	case "init":
		return runInit(args)
	case "rotate-token":
		return runRotateToken(args, os.Stdin, os.Stdout, os.Stderr)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q (want: serve, config, init, rotate-token)\n", cmd)
		return 2
	}
}

// printUsage writes the top-level usage: all subcommands, the serve
// default, and the init-first hint.
func printUsage(w io.Writer) {
	fmt.Fprint(w, `git-broker-mcp — MCP broker exposing host-side git clones to AI agents.

Usage:
  git-broker-mcp [serve] [--config-file <path>]      run the broker (serve is the default subcommand)
  git-broker-mcp config [--config-file <path>] [--no-browser] [--port <n>]
                                                     one-shot web config editor; creates the
                                                     config file on save when it is missing
  git-broker-mcp rotate-token [--config-file <path>] <token-id>
                                                     rotate a token secret after confirmation;
                                                     requires an existing config file
  git-broker-mcp init [--config-file <path>] [--home-dir <dir>] [--no-input] [--keyscan <host>]
                                                     provisioning wizard: creates the config dir +
                                                     broker HOME (permissions, git identity, SSH
                                                     keys); run it before config on a fresh host
                                                     (--keyscan explicitly enables ssh-keyscan
                                                     automation per host in --no-input mode)
  git-broker-mcp help                                show this help
  git-broker-mcp --version                           print the version and exit

On a fresh host, run "git-broker-mcp init" first, then "git-broker-mcp config".
See "git-broker-mcp serve --help", "git-broker-mcp config --help",
"git-broker-mcp init --help", and "git-broker-mcp rotate-token --help"
for subcommand flags.
`)
}

// stringListFlag collects a repeatable string flag (e.g. --keyscan <host>).
type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }

func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// runInit runs the provisioning wizard: create the config directory and the
// broker-owned HOME with verified permissions, write the git identity, offer
// per-host SSH keys / known_hosts, and print manual next steps. It never
// writes config.json — the config editor owns that.
func runInit(args []string) int {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	defaultPath, err := config.DefaultPath()
	if err != nil {
		defaultPath = "config.json"
	}
	configPath := flags.String("config-file", defaultPath, "path to the JSON config file (derives the config directory and detects an existing config; init never writes it)")
	homeDir := flags.String("home-dir", "", "broker HOME to provision (default: the standard broker HOME; mirrors git.home_dir)")
	noInput := flags.Bool("no-input", false, "non-interactive: create directories + structure only, print manual instructions")
	var keyscanHosts stringListFlag
	flags.Var(&keyscanHosts, "keyscan", "explicitly enable ssh-keyscan automation for <host> (repeatable; --no-input mode only — interactive mode asks per host, default No; scanning is trust-on-first-use)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	err = provision.Run(context.Background(), provision.Options{
		ConfigPath:   *configPath,
		HomeDir:      *homeDir,
		In:           os.Stdin,
		Out:          os.Stdout,
		NoInput:      *noInput,
		KeyscanHosts: keyscanHosts,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: init: %v\n", err)
		return 1
	}
	return 0
}

// configListenAddr validates an optional config-editor port. The bind address
// stays loopback-only; port zero preserves the ephemeral default.
func configListenAddr(port int) (string, error) {
	if port < 0 || port > 65535 {
		return "", fmt.Errorf("invalid --port %d: must be between 0 and 65535", port)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
}

// runConfig runs the one-shot web config editor: bind 127.0.0.1 on an
// ephemeral port by default (or a fixed port with --port), print + auto-open
// the tokened URL, and exit after save, ~10 minutes idle (extendable from the
// page), or Ctrl-C.
func runConfig(args []string) int {
	flags := flag.NewFlagSet("config", flag.ContinueOnError)
	defaultPath, err := config.DefaultPath()
	if err != nil {
		defaultPath = "config.json"
	}
	configPath := flags.String("config-file", defaultPath, "path to the JSON config file (created on save when missing)")
	noBrowser := flags.Bool("no-browser", false, "do not auto-open the browser; print the URL instead")
	port := flags.Int("port", 0, "port on 127.0.0.1 (0 = ephemeral, default); a fixed port allows a pre-configured SSH tunnel")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	listenAddr, err := configListenAddr(*port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: config: %v\n", err)
		return 2
	}

	// Audit log: the existing config's audit.path when present, else the
	// default sibling of the config file. Config changes are audit events.
	auditPath := filepath.Join(filepath.Dir(*configPath), "audit.jsonl")
	author := "config-editor"
	var existing *config.Config
	configMissing := false
	if cfg, err := config.Load(*configPath); err == nil {
		existing = cfg
		if cfg.Audit.Path != "" {
			auditPath = cfg.Audit.Path
		}
		author = cfg.HostIdentity.String()
	} else if errors.Is(err, fs.ErrNotExist) {
		configMissing = true
	}

	// Soft hint (non-blocking): a missing config file AND an unprovisioned
	// broker HOME means the operator probably skipped provisioning. Manual
	// provisioning remains a documented, valid path, so this only prints a
	// notice — it never blocks the editor.
	if configMissing {
		if home, err := gitx.DefaultHomeDir(); err == nil {
			if notice := initHint(home, true); notice != "" {
				fmt.Fprint(os.Stderr, notice)
			}
		}
	}
	auditLog, err := audit.Open(auditPath, author)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: warning: audit log unavailable (%v); config changes will not be audited\n", err)
		auditLog = audit.New(io.Discard, author)
	}
	defer auditLog.Close()

	// Prefill host_identity for a NEW config from the broker HOME's
	// gitconfig: the isolated executor runs `git config --global` with
	// HOME = broker HOME, so it reads <broker-home>/.gitconfig — the file
	// the getting-started guide asks the operator to provision. Skipped
	// entirely when the config file already exists (the hint is ignored
	// there, so the subprocess calls would be wasted). Best effort: any
	// failure leaves the built-in placeholder. Side effect: gitx.New
	// creates the broker HOME (0700 + no-op askpass) if missing.
	hint := config.HostIdentity{}
	if existing == nil {
		if gx, err := gitx.New(gitx.Options{}); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			hint = gitIdentityHint(ctx, gx)
		} else {
			fmt.Fprintf(os.Stderr, "git-broker-mcp: config: identity prefill unavailable (%v); using placeholder identity\n", err)
		}
	}

	editor, err := configui.New(configui.Options{ConfigPath: *configPath, Audit: auditLog, HostIdentityHint: hint})
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: config: %v\n", err)
		return 1
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: config: listen: %v\n", err)
		return 1
	}
	url := "http://" + ln.Addr().String() + "/" + editor.PathToken() + "/"
	fmt.Fprintf(os.Stderr, "config editor: %s\n", url)
	fmt.Fprintf(os.Stderr, "editing %s — the editor exits after save, ~%d minutes idle (extendable from the page), or Ctrl-C\n", *configPath, int(configui.DefaultIdleTimeout/time.Minute))
	if !*noBrowser {
		if err := configui.OpenBrowser(url); err != nil {
			fmt.Fprintf(os.Stderr, "could not open a browser automatically (%v) — open the URL above manually\n", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reason, err := editor.Run(ctx, ln)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: config: %v\n", err)
		return 1
	}
	switch reason {
	case "saved":
		fmt.Printf("configuration saved to %s — restart the broker to apply\n", *configPath)
	case "idle":
		fmt.Fprintf(os.Stderr, "no activity for %d minutes — exiting without saving\n", int(configui.DefaultIdleTimeout/time.Minute))
	default:
		fmt.Fprintln(os.Stderr, "exiting without saving")
	}
	return 0
}

// brokerHomeUnprovisioned reports whether the broker HOME has neither a
// .gitconfig nor a .ssh/ directory — the sign of a never-provisioned setup.
func brokerHomeUnprovisioned(home string) bool {
	_, gcErr := os.Stat(filepath.Join(home, ".gitconfig"))
	_, sshErr := os.Stat(filepath.Join(home, ".ssh"))
	return os.IsNotExist(gcErr) && os.IsNotExist(sshErr)
}

// initHint returns the soft "run init first" notice for a missing config
// file with an unprovisioned broker HOME, or "" when no hint is warranted.
// Non-blocking: manual provisioning remains a documented, valid path.
func initHint(home string, configMissing bool) string {
	if !configMissing || !brokerHomeUnprovisioned(home) {
		return ""
	}
	return fmt.Sprintf("git-broker-mcp: note: config file missing and broker HOME %s is unprovisioned\n", home) +
		"run `git-broker-mcp init` first to provision it (or provision manually per the README)\n"
}

// gitIdentityHint reads the broker HOME's git identity (user.name /
// user.email) through the isolated executor, for prefilling host_identity
// in a new config. Best effort: unset keys yield empty fields.
func gitIdentityHint(ctx context.Context, gx *gitx.Executor) config.HostIdentity {
	var hint config.HostIdentity
	if r, err := gx.Git(ctx, gx.Home, "config", "--global", "user.name"); err == nil {
		hint.Name = strings.TrimSpace(r.Stdout)
	}
	if r, err := gx.Git(ctx, gx.Home, "config", "--global", "user.email"); err == nil {
		hint.Email = strings.TrimSpace(r.Stdout)
	}
	return hint
}

// publicURLForLog returns only scheme://host[:port], excluding userinfo,
// paths, queries, and fragments that could carry credentials.
func publicURLForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<invalid>"
	}
	return u.Scheme + "://" + u.Host
}

// logServeStartup logs the listener and the effective data-plane URL. The
// source distinguishes an explicitly configured public_url from the fallback
// derived from server.listen, so a loopback default is visible at startup.
func logServeStartup(server config.ServerConfig, publicURL string) {
	slog.Info("serving MCP", "listen", server.Listen, "endpoint", server.Endpoint)
	source := "config"
	if server.PublicURL == "" {
		source = "derived"
	}
	slog.Info("data-plane URL", "public_url", publicURLForLog(publicURL), "source", source)
}

func runServe(args []string) int {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	defaultPath, err := config.DefaultPath()
	if err != nil {
		defaultPath = "config.json"
	}
	configPath := flags.String("config-file", defaultPath, "path to the JSON config file")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "git-broker-mcp: config file not found: %s\n", *configPath)
			fmt.Fprintln(os.Stderr, "run `git-broker-mcp init` to provision the broker HOME, then `git-broker-mcp config` to create the config file (one-shot editor; saves create the file), or pass --config-file <path>")
			return 1
		}
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}

	author := cfg.HostIdentity.String()
	auditLog, err := audit.Open(cfg.Audit.Path, author)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}
	defer auditLog.Close()

	scanner, err := repos.NewScanner(cfg.Scan.Roots, cfg.Scan.MaxDepth, cfg.Scan.Exclude, cfg.ForgeOverrides)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}
	if err := scanner.Rescan(); err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: repo discovery: %v\n", err)
		return 1
	}
	slog.Info("repo discovery complete", "repos", len(scanner.Repos()))
	for _, r := range scanner.Repos() {
		slog.Info("discovered repo", "id", r.ID, "forge", r.Forge, "path", r.Path)
	}

	var tokenConfigs []acl.TokenConfig
	secrets := map[string]string{}
	for id, tok := range cfg.Tokens {
		secrets[id] = tok.Secret
		tc := acl.TokenConfig{ID: id, Repos: tok.Repos}
		if tok.Push != nil {
			tc.Push = &acl.PushConfig{
				Allow: tok.Push.Allow,
				Deny:  tok.Push.Deny,
			}
		}
		tokenConfigs = append(tokenConfigs, tc)
	}
	aclDB, err := acl.New(tokenConfigs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}

	authenticator, err := auth.New(secrets, cfg.Server.AllowedOrigins)
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}

	executor, err := gitx.New(gitx.Options{
		GitPath:      cfg.Git.Binary,
		HomeDir:      cfg.Git.HomeDir,
		Timeout:      cfg.Git.Timeout(),
		FetchTimeout: cfg.Git.FetchTimeout(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}

	// Git floor (ADR 0022): delete_local_branch needs `git merge-tree
	// --write-tree` (git ≥ 2.38). Fail loud at startup rather than mid-session.
	if err := executor.CheckMinVersion(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}

	// Forge CLIs (gh/glab) for the merge tier and forge extras. Binary
	// resolution is lazy per CLI, so a missing gh never blocks a
	// GitLab-only broker. Auth is inherited from the host CLIs' config
	// dirs (forge.*_config_dir overrides).
	forgeExec, err := forge.New(forge.Options{
		Gitx:          executor,
		GHPath:        cfg.Forge.GHBinary,
		GLABPath:      cfg.Forge.GLABBinary,
		GHConfigDir:   cfg.Forge.GHConfigDir,
		GLABConfigDir: cfg.Forge.GLABConfigDir,
		Timeout:       cfg.Forge.Timeout(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}

	// Forge CLI auto-discovery: resolve gh/glab now (configured override or
	// PATH lookup) so availability is logged at startup and advertised per
	// repo in list_repos. A missing CLI never blocks the broker — repos of
	// the other forge (or git-only) keep working.
	for _, cli := range []forge.CLI{forge.CLIGH, forge.CLIGLab} {
		if path, err := forgeExec.Binary(cli); err == nil {
			slog.Info("forge CLI discovered", "cli", cli, "path", path)
		} else {
			slog.Info("forge CLI not found", "cli", cli, "note", "merge-tier tools for repos of the matching forge will refuse until it is installed on PATH or set via forge."+string(cli)+"_binary")
		}
	}

	// Data plane: out-of-band upload/download endpoints for bulk data
	// (patches, file contents, diffs). Capability URLs are built from the
	// public URL so client harnesses can reach them.
	publicURL := cfg.Server.PublicURL
	if publicURL == "" {
		host, port, err := net.SplitHostPort(cfg.Server.Listen)
		if err != nil {
			// Config validation already requires host:port; fail fast
			// rather than hand out unusable relative capability URLs.
			fmt.Fprintf(os.Stderr, "git-broker-mcp: server.listen %q is not host:port: %v\n", cfg.Server.Listen, err)
			return 1
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
			slog.Warn("server.listen is a wildcard address; data-plane URLs will point at 127.0.0.1 — set server.public_url so remote clients can reach them")
		}
		publicURL = "http://" + net.JoinHostPort(host, port)
	}
	dpStore, err := dataplane.NewStore(dataplane.Options{
		PublicURL: publicURL,
		Audit:     auditLog,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "git-broker-mcp: %v\n", err)
		return 1
	}
	defer dpStore.Close()

	handler := tools.NewHandler(&tools.Deps{
		ACL:                      aclDB,
		Scanner:                  scanner,
		Audit:                    auditLog,
		Auth:                     authenticator,
		Author:                   author,
		AuthorName:               cfg.HostIdentity.Name,
		AuthorEmail:              cfg.HostIdentity.Email,
		Version:                  Version,
		Git:                      executor,
		Locks:                    gitx.NewLocker(),
		Fetch:                    tools.NewFetchThrottle(cfg.Git.FetchThrottle()),
		DataPlane:                dpStore,
		Archive:                  cfg.Archive,
		IdentityTools:            cfg.IdentityTools,
		Endpoint:                 cfg.Server.Endpoint,
		Forge:                    forgeExec,
		DefaultMergeMethod:       cfg.Forge.MergeMethodOr(),
		DefaultMergeDeleteBranch: cfg.Forge.DeleteBranch,
		DefaultFetchPrune:        cfg.Git.FetchPrune,
	})

	// The handler dispatches between the MCP endpoint and the data-plane
	// endpoints internally, so it is mounted at the root.
	mux := http.NewServeMux()
	mux.Handle("/", handler)

	// ReadHeaderTimeout and IdleTimeout guard against slow clients holding
	// connections open. Read/WriteTimeout are deliberately unset: Streamable
	// HTTP keeps responses (and SSE streams) open for the duration of long
	// tool calls, so a write deadline would kill legitimate work.
	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}

	auditLog.Log(audit.Event{
		Tool:   "serve",
		Status: "ok",
		Params: map[string]any{"listen": cfg.Server.Listen, "endpoint": cfg.Server.Endpoint, "version": Version},
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logServeStartup(cfg.Server, publicURL)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			slog.Error("graceful shutdown failed", "error", err)
			return 1
		}
		slog.Info("shut down")
		return 0
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "git-broker-mcp: serve: %v\n", err)
			return 1
		}
		return 0
	}
}
