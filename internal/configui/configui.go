// Package configui implements the one-shot `git-broker-mcp config` web
// editor: a throwaway HTTP server on 127.0.0.1 (ephemeral port, random
// unguessable URL path token) that lets the operator edit config.json in a
// browser and save atomically. Stdlib only (html/template + net/http).
//
// Design:
//   - The initial page is server-rendered with the editor state embedded as
//     JSON (existing secrets are NOT embedded); editing runs client-side;
//     Save POSTs the full state and the server is authoritative: it merges
//     edits onto the loaded config, validates, and writes via config.Save
//     (temp file → 0600 → rename).
//   - The native folder dialog is opened by this Go process (os/exec) —
//     browsers cannot reveal absolute paths to a page.
//   - Scanning is server-side via repos.Scanner, so repo IDs and forge
//     badges match serve exactly.
//   - Idle timeout (~10 min, paused while a request is in flight; the page
//     shows a live countdown + Extend button that reset it), Ctrl-C
//     exits without saving, save shuts the server down immediately.
package configui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/config"
	"github.com/giovdk21/git-broker-mcp/internal/repos"
)

// DefaultIdleTimeout is how long the editor waits without any request
// before exiting without saving. The page shows a live countdown plus an
// Extend button (POST /api/extend); any request resets the timer.
const DefaultIdleTimeout = 10 * time.Minute

// maxRequestBytes caps JSON request bodies (save state, scan roots, …).
const maxRequestBytes = 1 << 20

// pickerTimeout bounds the native folder dialog. Generous: the operator may
// take a while to choose; the idle watcher is paused while the request is
// in flight anyway.
const pickerTimeout = 30 * time.Minute

// Options configures a Server.
type Options struct {
	// ConfigPath is the config.json to edit (created on save when missing).
	ConfigPath string
	// Audit receives config-editor events (config_save, config_secret_reveal).
	// Nil discards events.
	Audit *audit.Logger
	// IdleTimeout overrides DefaultIdleTimeout (tests).
	IdleTimeout time.Duration
	// PickFolder opens the native folder dialog. Nil uses the platform
	// default (PowerShell FolderBrowserDialog on Windows, osascript on
	// macOS, zenity/kdialog elsewhere).
	PickFolder func(ctx context.Context) (path string, cancelled bool, err error)
	// HostIdentityHint prefills host_identity when the config file does not
	// exist yet (e.g. read from the broker HOME's gitconfig via
	// `git config --global`). Empty fields fall back to the built-in
	// placeholder. Ignored when the config file already exists.
	HostIdentityHint config.HostIdentity
}

// Server is the one-shot config editor.
type Server struct {
	opts      Options
	pathToken string
	audit     *audit.Logger

	mu       sync.Mutex
	cfg      *config.Config // loaded config, or defaults when the file is missing
	existed  bool
	inflight int
	lastAct  time.Time

	done       chan struct{}
	shutdownCh chan string // buffered 1: shutdown reason
	shutdown   sync.Once
}

// New loads the config at opts.ConfigPath (or starts from defaults when the
// file does not exist) and builds the editor. A corrupt or invalid existing
// config is refused — the editor never overwrites a file it could not parse.
func New(opts Options) (*Server, error) {
	if opts.ConfigPath == "" {
		return nil, fmt.Errorf("config path is required")
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}
	if opts.PickFolder == nil {
		opts.PickFolder = platformPickFolder
	}
	tokenBytes := make([]byte, 16)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, fmt.Errorf("random path token: %w", err)
	}
	s := &Server{
		opts:       opts,
		pathToken:  hex.EncodeToString(tokenBytes),
		audit:      opts.Audit,
		done:       make(chan struct{}),
		shutdownCh: make(chan string, 1),
		lastAct:    time.Now(),
	}
	if s.audit == nil {
		s.audit = audit.New(io.Discard, "config-editor")
	}
	cfg, err := config.Load(opts.ConfigPath)
	switch {
	case err == nil:
		s.cfg = cfg
		s.existed = true
	case errors.Is(err, fs.ErrNotExist):
		s.cfg = defaultsFor(opts.ConfigPath, opts.HostIdentityHint)
	default:
		return nil, fmt.Errorf("existing config %s is unusable (fix it or remove it): %w", opts.ConfigPath, err)
	}
	return s, nil
}

// defaultsFor builds the starting point for a missing config file. Save
// still validates, so the operator must add at least one root, one token,
// and one grant before the first save succeeds (fail closed). A non-empty
// hint prefills host_identity (e.g. from the broker HOME's gitconfig);
// empty hint fields keep the built-in placeholder.
func defaultsFor(path string, hint config.HostIdentity) *config.Config {
	identity := config.HostIdentity{Name: "Host Broker", Email: "broker@host.local"}
	if hint.Name != "" {
		identity.Name = hint.Name
	}
	if hint.Email != "" {
		identity.Email = hint.Email
	}
	return &config.Config{
		Server:       config.ServerConfig{Listen: "127.0.0.1:8765", Endpoint: "/mcp"},
		Scan:         config.ScanConfig{MaxDepth: 3},
		HostIdentity: identity,
		Tokens:       map[string]config.Token{},
		Audit:        config.AuditConfig{Path: filepath.Join(filepath.Dir(path), "audit.jsonl")},
	}
}

// PathToken returns the random URL path token; every route lives under
// "/"+PathToken+"/" and anything else 404s.
func (s *Server) PathToken() string { return s.pathToken }

// ConfigExisted reports whether the config file existed at startup.
func (s *Server) ConfigExisted() bool { return s.existed }

// triggerShutdown requests server shutdown with a reason ("saved", "idle").
func (s *Server) triggerShutdown(reason string) {
	s.shutdown.Do(func() {
		close(s.done)
		s.shutdownCh <- reason
	})
}

// Handler returns the root handler: only the tokened subtree exists,
// everything else is a 404.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/"+s.pathToken+"/", s.track(http.HandlerFunc(s.route)))
	return mux
}

// track records activity for the idle timeout and counts in-flight
// requests (the idle watcher never fires while one is running — the native
// folder dialog can stay open arbitrarily long).
func (s *Server) track(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.lastAct = time.Now()
		s.inflight++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.inflight--
			s.mu.Unlock()
		}()
		h.ServeHTTP(w, r)
	})
}

// idleDeadlineUnix returns the unix time at which the idle timeout fires if
// no further request arrives (lastAct + IdleTimeout). Every request moves it
// (track records activity) — that is what the page's Extend button relies on.
func (s *Server) idleDeadlineUnix() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastAct.Add(s.opts.IdleTimeout).Unix()
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/"+s.pathToken)
	if rest == "" {
		rest = "/"
	}
	switch rest {
	case "/":
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.handlePage(w, r)
	case "/api/scan":
		s.methodPost(w, r, s.handleScan)
	case "/api/pick-folder":
		s.methodPost(w, r, s.handlePickFolder)
	case "/api/reveal":
		s.methodPost(w, r, s.handleReveal)
	case "/api/extend":
		s.methodPost(w, r, s.handleExtend)
	case "/api/save":
		s.methodPost(w, r, s.handleSave)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) methodPost(w http.ResponseWriter, r *http.Request, h func(http.ResponseWriter, *http.Request)) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	h(w, r)
}

// decodeJSON reads a bounded JSON body, rejecting unknown fields.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("bad request body: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// Run serves on ln until the operator saves, the idle timeout fires, or ctx
// is cancelled (Ctrl-C). It returns the shutdown reason: "saved", "idle",
// or "interrupt".
func (s *Server) Run(ctx context.Context, ln net.Listener) (string, error) {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	go s.watchIdle()

	reason := "interrupt"
	select {
	case reason = <-s.shutdownCh:
	case <-ctx.Done():
		reason = "interrupt"
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return "", fmt.Errorf("serve: %w", err)
		}
		select {
		case reason = <-s.shutdownCh:
		default:
			reason = "closed"
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return reason, fmt.Errorf("shutdown: %w", err)
	}
	return reason, nil
}

// watchIdle fires the idle timeout when no request has been seen for
// IdleTimeout and none is in flight.
func (s *Server) watchIdle() {
	interval := s.opts.IdleTimeout / 10
	if interval > 15*time.Second {
		interval = 15 * time.Second
	}
	if interval < 20*time.Millisecond {
		interval = 20 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			s.mu.Lock()
			idle := s.inflight == 0 && time.Since(s.lastAct) >= s.opts.IdleTimeout
			s.mu.Unlock()
			if idle {
				s.triggerShutdown("idle")
				return
			}
		}
	}
}

// ---- state shared between the page render and the save request ----

// repoState is one discovered repository in the editor state.
type repoState struct {
	ID    string `json:"id"`
	Forge string `json:"forge"`
	Path  string `json:"path"`
}

// pushState is a token's push rules on the wire. Deny nil means "absent"
// (the main/master default applies); a non-nil empty list is explicit
// (protects nothing) — the distinction must survive the round-trip.
type pushState struct {
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny"`
}

// tokenState is one token in the editor state. Secret is only ever sent by
// the client on save (new tokens); the page render never includes it.
type tokenState struct {
	ID         string     `json:"id"`
	ExistingID string     `json:"existing_id,omitempty"` // id in the loaded config, for secret lookup across renames
	HasSecret  bool       `json:"has_secret,omitempty"`  // page render: a secret exists server-side
	Secret     string     `json:"secret,omitempty"`      // save only: new or rotated token's secret
	Push       *pushState `json:"push,omitempty"`
}

// advancedState carries the infrequently-changed fields (Advanced section).
type advancedState struct {
	Listen                  string   `json:"listen"`
	Endpoint                string   `json:"endpoint"`
	AllowedOrigins          []string `json:"allowed_origins,omitempty"`
	PublicURL               string   `json:"public_url,omitempty"`
	HostName                string   `json:"host_name"`
	HostEmail               string   `json:"host_email"`
	AuditPath               string   `json:"audit_path"`
	MaxDepth                int      `json:"max_depth"`
	Exclude                 []string `json:"exclude,omitempty"`
	GitBinary               string   `json:"git_binary,omitempty"`
	GitHomeDir              string   `json:"git_home_dir,omitempty"`
	GitTimeoutSeconds       int      `json:"git_timeout_seconds,omitempty"`
	GitFetchTimeoutSeconds  int      `json:"git_fetch_timeout_seconds,omitempty"`
	GitFetchThrottleSeconds int      `json:"git_fetch_throttle_seconds,omitempty"`
	GitFetchPrune           *bool    `json:"git_fetch_prune,omitempty"`
	GHBinary                string   `json:"gh_binary,omitempty"`
	GLABBinary              string   `json:"glab_binary,omitempty"`
	MergeMethod             string   `json:"merge_method,omitempty"`
	DeleteBranch            bool     `json:"delete_branch"`
	ForgeTimeoutSeconds     int      `json:"forge_timeout_seconds,omitempty"`
}

// generalState carries the broker-wide switches shown in the General card.
type generalState struct {
	IdentityToolsEnabled bool `json:"identity_tools_enabled"`
}

// pageState is embedded in the initial page render.
type pageState struct {
	ConfigExisted bool                         `json:"config_existed"`
	ConfigPath    string                       `json:"config_path"`
	Roots         []string                     `json:"roots"`
	Repos         []repoState                  `json:"repos"`
	Tokens        []tokenState                 `json:"tokens"`
	Grants        map[string]map[string]string `json:"grants"` // repo ID → token ID → tier
	Advanced      advancedState                `json:"advanced"`
	General       generalState                 `json:"general"`
	ScanError     string                       `json:"scan_error,omitempty"`
	// IdleTimeoutSeconds / IdleDeadlineUnix drive the page's idle countdown.
	// The deadline is lastAct+IdleTimeout and moves on every request.
	IdleTimeoutSeconds int   `json:"idle_timeout_seconds"`
	IdleDeadlineUnix   int64 `json:"idle_deadline_unix"`
}

// saveRequest is the full editor state POSTed on save.
type saveRequest struct {
	Roots    []string                     `json:"roots"`
	Tokens   []tokenState                 `json:"tokens"`
	Grants   map[string]map[string]string `json:"grants"`
	Advanced advancedState                `json:"advanced"`
	General  generalState                 `json:"general"`
}

func pushStateOf(p *config.PushRules) *pushState {
	if p == nil {
		return nil
	}
	return &pushState{Allow: p.Allow, Deny: p.Deny}
}

func advancedOf(cfg *config.Config) advancedState {
	fetchPrune := cfg.Git.FetchPruneOr()
	return advancedState{
		Listen:                  cfg.Server.Listen,
		Endpoint:                cfg.Server.Endpoint,
		AllowedOrigins:          cfg.Server.AllowedOrigins,
		PublicURL:               cfg.Server.PublicURL,
		HostName:                cfg.HostIdentity.Name,
		HostEmail:               cfg.HostIdentity.Email,
		AuditPath:               cfg.Audit.Path,
		MaxDepth:                cfg.Scan.MaxDepth,
		Exclude:                 cfg.Scan.Exclude,
		GitBinary:               cfg.Git.Binary,
		GitHomeDir:              cfg.Git.HomeDir,
		GitTimeoutSeconds:       cfg.Git.TimeoutSeconds,
		GitFetchTimeoutSeconds:  cfg.Git.FetchTimeoutSeconds,
		GitFetchThrottleSeconds: cfg.Git.FetchThrottleSeconds,
		GitFetchPrune:           &fetchPrune,
		GHBinary:                cfg.Forge.GHBinary,
		GLABBinary:              cfg.Forge.GLABBinary,
		MergeMethod:             cfg.Forge.MergeMethod,
		DeleteBranch:            cfg.Forge.DeleteBranch,
		ForgeTimeoutSeconds:     cfg.Forge.TimeoutSeconds,
	}
}

// scanRepos runs the repo scanner exactly like serve does and returns the
// discovered repos in editor form.
func (s *Server) scanRepos(roots []string, maxDepth int, exclude []string) ([]repoState, error) {
	if maxDepth < 0 || maxDepth > 20 {
		return nil, fmt.Errorf("max_depth must be between 0 and 20")
	}
	scanner, err := repos.NewScanner(roots, maxDepth, exclude, s.cfg.ForgeOverrides)
	if err != nil {
		return nil, err
	}
	if err := scanner.Rescan(); err != nil {
		return nil, err
	}
	found := scanner.Repos()
	out := make([]repoState, 0, len(found))
	for _, r := range found {
		out = append(out, repoState{ID: r.ID, Forge: string(r.Forge), Path: r.Path})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// grantsOf inverts the token-centric config into repo → token → tier.
func grantsOf(cfg *config.Config) map[string]map[string]string {
	grants := map[string]map[string]string{}
	for tokenID, tok := range cfg.Tokens {
		for repoID, tier := range tok.Repos {
			if grants[repoID] == nil {
				grants[repoID] = map[string]string{}
			}
			grants[repoID][tokenID] = tier
		}
	}
	return grants
}

// ---- handlers ----

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := s.cfg
	existed := s.existed
	s.mu.Unlock()

	st := pageState{
		ConfigExisted:      existed,
		ConfigPath:         s.opts.ConfigPath,
		Roots:              cfg.Scan.Roots,
		Tokens:             []tokenState{},
		Grants:             grantsOf(cfg),
		Advanced:           advancedOf(cfg),
		General:            generalState{IdentityToolsEnabled: cfg.IdentityTools.Enabled},
		IdleTimeoutSeconds: int(s.opts.IdleTimeout / time.Second),
		IdleDeadlineUnix:   s.idleDeadlineUnix(),
	}
	ids := make([]string, 0, len(cfg.Tokens))
	for id := range cfg.Tokens {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		tok := cfg.Tokens[id]
		st.Tokens = append(st.Tokens, tokenState{
			ID: id, ExistingID: id, HasSecret: tok.Secret != "", Push: pushStateOf(tok.Push),
		})
	}
	if len(cfg.Scan.Roots) > 0 {
		found, err := s.scanRepos(cfg.Scan.Roots, cfg.Scan.MaxDepth, cfg.Scan.Exclude)
		if err != nil {
			st.ScanError = err.Error()
		} else {
			st.Repos = found
		}
	}
	renderPage(w, st)
}

func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Roots    []string `json:"roots"`
		MaxDepth int      `json:"max_depth"`
		Exclude  []string `json:"exclude,omitempty"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	found, err := s.scanRepos(req.Roots, req.MaxDepth, req.Exclude)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": found, "idle_deadline_unix": s.idleDeadlineUnix()})
}

func (s *Server) handlePickFolder(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), pickerTimeout)
	defer cancel()
	path, cancelled, err := s.opts.PickFolder(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if cancelled {
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": true, "idle_deadline_unix": s.idleDeadlineUnix()})
		return
	}
	fi, statErr := os.Stat(path)
	if statErr != nil || !fi.IsDir() || !filepath.IsAbs(path) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("%q is not an existing absolute directory path", path)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "idle_deadline_unix": s.idleDeadlineUnix()})
}

func (s *Server) handleReveal(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TokenID string `json:"token_id"`
		Secret  string `json:"secret,omitempty"` // new or rotated tokens carry their secret client-side
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	secret := req.Secret
	if secret == "" {
		s.mu.Lock()
		if tok, ok := s.cfg.Tokens[req.TokenID]; ok {
			secret = tok.Secret
		}
		s.mu.Unlock()
	}
	if secret == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no secret known for token " + req.TokenID})
		return
	}
	// The reveal itself is an audit event.
	s.audit.Log(audit.Event{
		Tool:   "config_secret_reveal",
		Status: "ok",
		Params: map[string]any{"token_id": req.TokenID},
	})
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "idle_deadline_unix": s.idleDeadlineUnix()})
}

// handleExtend is the page's "Extend session" action: the POST itself resets
// the idle timer (track records every request), and the response carries the
// new deadline so the page countdown resynchronizes.
func (s *Server) handleExtend(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"idle_deadline_unix": s.idleDeadlineUnix()})
}

func (s *Server) handleSave(w http.ResponseWriter, r *http.Request) {
	var req saveRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	s.mu.Lock()
	base := s.cfg
	s.mu.Unlock()

	// Merge the editor state onto a copy of the loaded config: fields the
	// UI does not manage (forge_overrides, …) are preserved untouched.
	cfg := *base
	cfg.Scan.Roots = req.Roots
	cfg.Scan.MaxDepth = req.Advanced.MaxDepth
	cfg.Scan.Exclude = req.Advanced.Exclude
	cfg.Server.Listen = req.Advanced.Listen
	cfg.Server.Endpoint = req.Advanced.Endpoint
	cfg.Server.AllowedOrigins = req.Advanced.AllowedOrigins
	cfg.Server.PublicURL = req.Advanced.PublicURL
	cfg.HostIdentity.Name = req.Advanced.HostName
	cfg.HostIdentity.Email = req.Advanced.HostEmail
	cfg.Audit.Path = req.Advanced.AuditPath
	cfg.Git.Binary = req.Advanced.GitBinary
	cfg.Git.HomeDir = req.Advanced.GitHomeDir
	cfg.Git.TimeoutSeconds = req.Advanced.GitTimeoutSeconds
	cfg.Git.FetchTimeoutSeconds = req.Advanced.GitFetchTimeoutSeconds
	cfg.Git.FetchThrottleSeconds = req.Advanced.GitFetchThrottleSeconds
	// fetch_prune defaults to true: keep the file clean by omitting the key
	// when the editor's value is the default, and pin an explicit false only
	// when the operator opted out. A nil field (omitted from the save
	// request, e.g. a stale cached page) leaves the configured value
	// untouched rather than pinning the zero value.
	if req.Advanced.GitFetchPrune != nil {
		if *req.Advanced.GitFetchPrune {
			cfg.Git.FetchPrune = nil
		} else {
			v := false
			cfg.Git.FetchPrune = &v
		}
	}
	cfg.Forge.GHBinary = req.Advanced.GHBinary
	cfg.Forge.GLABBinary = req.Advanced.GLABBinary
	cfg.Forge.MergeMethod = req.Advanced.MergeMethod
	cfg.Forge.DeleteBranch = req.Advanced.DeleteBranch
	cfg.Forge.TimeoutSeconds = req.Advanced.ForgeTimeoutSeconds
	cfg.IdentityTools.Enabled = req.General.IdentityToolsEnabled

	// Tokens: repo-centric grants from the client are translated back into
	// the token-centric file schema. Secrets of unchanged existing tokens are
	// filled from the loaded config; a non-empty client secret replaces the
	// old one for a new or rotated token.
	tokens := make(map[string]config.Token, len(req.Tokens))
	var errs []string
	rotated := []string{}
	for _, t := range req.Tokens {
		if t.ID == "" {
			errs = append(errs, "token with empty id")
			continue
		}
		if _, dup := tokens[t.ID]; dup {
			errs = append(errs, fmt.Sprintf("duplicate token id %q", t.ID))
			continue
		}
		lookup := t.ExistingID
		if lookup == "" {
			lookup = t.ID
		}
		old, existed := base.Tokens[lookup]
		if t.Secret != "" && existed && old.Secret != t.Secret {
			rotated = append(rotated, t.ID)
		}
		secret := t.Secret
		if secret == "" && existed {
			secret = old.Secret
		}
		if secret == "" {
			errs = append(errs, fmt.Sprintf("token %q: no secret (new tokens must carry one)", t.ID))
			continue
		}
		repoGrants := map[string]string{}
		for repoID, perToken := range req.Grants {
			if tier, ok := perToken[t.ID]; ok && tier != "" {
				repoGrants[repoID] = tier
			}
		}
		tok := config.Token{Secret: secret, Repos: repoGrants}
		if t.Push != nil {
			p := t.Push
			// An all-defaults push section normalizes to absent —
			// semantically identical, and keeps the file clean.
			if len(p.Allow) > 0 || p.Deny != nil {
				tok.Push = &config.PushRules{Allow: p.Allow, Deny: p.Deny}
			}
		}
		tokens[t.ID] = tok
	}
	cfg.Tokens = tokens

	if len(errs) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": errs})
		return
	}
	if err := config.Validate(&cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []string{err.Error()}})
		return
	}
	if err := config.Save(s.opts.ConfigPath, &cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"errors": []string{err.Error()}})
		return
	}

	// Audit the change as a summary — never secrets, never file content.
	grantCount := func(c *config.Config) int {
		n := 0
		for _, tok := range c.Tokens {
			n += len(tok.Repos)
		}
		return n
	}
	added, removed := []string{}, []string{}
	for id := range cfg.Tokens {
		if _, ok := base.Tokens[id]; !ok {
			added = append(added, id)
		}
	}
	for id := range base.Tokens {
		if _, ok := cfg.Tokens[id]; !ok {
			removed = append(removed, id)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	sort.Strings(rotated)
	for _, tokenID := range rotated {
		s.audit.Log(audit.Event{
			Tool:   "config_token_rotate",
			Status: "ok",
			Params: map[string]any{"token_id": tokenID},
		})
	}
	s.audit.Log(audit.Event{
		Tool:   "config_save",
		Status: "ok",
		Params: map[string]any{
			"path":           s.opts.ConfigPath,
			"tokens_added":   added,
			"tokens_removed": removed,
			"grants_before":  grantCount(base),
			"grants_after":   grantCount(&cfg),
			"roots":          cfg.Scan.Roots,
		},
	})

	s.mu.Lock()
	s.cfg = &cfg
	s.existed = true
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	// Shut down after the response has flushed (Shutdown waits for
	// in-flight handlers, so it must run in its own goroutine).
	go s.triggerShutdown("saved")
}
