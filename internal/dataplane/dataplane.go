// Package dataplane implements the out-of-band data plane: bulk data
// (patches, file contents, diffs) never flows through MCP tool calls in
// either direction. Tools carry metadata only and return short-lived,
// single-use, random-unguessable capability URLs; the client harness streams
// the bytes over companion HTTP endpoints, outside JSON-RPC and outside the
// model's context.
//
// Shapes follow the draft extension io.modelcontextprotocol/files
// (metadata-first, upload_required, requestState, digest verification) so
// adopting the standard extension later is a transport swap, not a redesign.
//
// Security model:
//   - Capability URLs are the credential: 256-bit random tokens, single-use,
//     TTL-bound, and bound to token ID + repo + operation. The data-plane
//     endpoints sit behind Origin validation only (no bearer auth): the
//     capability URL in the path is the sole credential, so clients whose
//     MCP connector holds the bearer secret internally can still stream
//     transfers. The bound token ID is recorded in the audit log.
//   - The TTL bounds only the window between issuance and the START of the
//     transfer: a download capability is consumed before the first byte is
//     streamed, and an upload capability's expiry (and its pending
//     request's) is extended to maxUploadDuration when the PUT is claimed,
//     so a transfer already in progress never fails on TTL expiry.
//   - Upload byte caps are enforced at the HTTP layer: oversized
//     Content-Length is rejected up front and actual bytes read are capped,
//     so chunked encoding cannot bypass the limit. Uploaded bytes must
//     match the sha256 declared in the authenticated MCP call, so a stolen
//     upload URL cannot inject arbitrary content.
//   - Rate limiting is per client IP+token for requests carrying a live
//     capability, with a coarser per-IP budget for invalid requests, across
//     both endpoints.
//   - Artifacts live in a broker-owned temp dir outside the scan roots,
//     mode 0600, auto-reaped on use, TTL expiry, or invalidation.
//   - sha256 is verified against declared metadata before anything is
//     applied; audit logs record digests and sizes, never content, and
//     capability URLs by prefix only.
package dataplane

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/ratelimit"
)

// URL path prefixes for the companion endpoints. The capability token is the
// final path segment; nothing else is accepted (no path parameters).
const (
	UploadPath   = "/dp/upload/"
	DownloadPath = "/dp/download/"
)

// Default TTLs and sweep interval.
const (
	DefaultUploadTTL     = 5 * time.Minute
	DefaultDownloadTTL   = 60 * time.Second
	DefaultSweepInterval = 15 * time.Second
)

// Rate limits, sliding window, across both endpoints: a request carrying a
// live capability spends its token's budget (keyed client IP+token ID);
// every other request spends a coarser per-IP budget, so flood traffic
// cannot starve legitimate transfers sharing the same IP.
const (
	rateWindow     = time.Minute
	rateMax        = 120
	rateInvalidMax = 60
)

// Aggregate quotas bounding pending state and artifacts, on top of the
// per-call size caps the tools enforce.
const (
	// maxPendingPerToken caps how many metadata-first upload requests one
	// token may have outstanding at once.
	maxPendingPerToken = 32
	// maxTotalCaps caps all live capabilities (uploads + downloads) across
	// tokens, bounding memory and artifact-file count.
	maxTotalCaps = 4096
	// maxUploadDuration bounds how long a single PUT may take, so a
	// slow-trickle client cannot hold a goroutine and file descriptor
	// indefinitely.
	maxUploadDuration = 10 * time.Minute
	// maxConcurrentDownloads caps how many artifact streams may be in
	// flight at once, so a fleet of slow readers cannot pin unbounded
	// goroutines, file descriptors, and artifact files.
	maxConcurrentDownloads = 2
)

// maxCapsPerToken caps how many live capabilities (uploads + downloads) one
// token may hold, so a single token cannot hoard the global pool and starve
// other tokens. Var so tests can shrink it.
var maxCapsPerToken = maxTotalCaps / 4

// maxDownloadDuration bounds how long a single GET may stream an artifact,
// the download-side mirror of maxUploadDuration: a slow-trickle reader
// cannot pin the goroutine, file descriptor, and artifact file
// indefinitely. Var so tests can shrink it.
var maxDownloadDuration = 30 * time.Minute

// capabilityTokenBytes is the random size of capability tokens and request
// states: 32 bytes = 256 bits, well above the >=128-bit requirement.
const capabilityTokenBytes = 32

// Kind identifies what a capability authorizes.
type Kind int

const (
	KindUpload Kind = iota
	KindDownload
)

// PatchMeta is the declared metadata for one patch. The patch
// bytes themselves travel over the upload endpoint, never through MCP.
type PatchMeta struct {
	Name     string `json:"name"`
	MimeType string `json:"mimeType,omitempty"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

// CommitMeta is one commit's declared metadata in an apply_commits call.
type CommitMeta struct {
	Message string    `json:"message"`
	Patch   PatchMeta `json:"patch"`
}

// Capability is a single-use, TTL-bound URL credential.
type Capability struct {
	Token   string
	Kind    Kind
	TokenID string // bound MCP token ID
	Repo    string // bound repo ID
	Op      string // operation name, e.g. "apply_commits", "pull"
	Expires time.Time
	Used    bool
	// InProgress marks an upload capability whose PUT is currently
	// streaming; set atomically under the store lock so a capability can
	// never be consumed by two concurrent requests.
	InProgress bool

	// Upload-specific.
	RequestState string
	PatchIndex   int
	DeclaredSize int64
	DeclaredSHA  string

	// Server-side artifact (uploaded file or generated download content).
	filePath string
	SHA256   string
	Size     int64
}

// URL builds the absolute capability URL against publicURL.
func (c *Capability) URL(publicURL string) string {
	prefix := UploadPath
	if c.Kind == KindDownload {
		prefix = DownloadPath
	}
	return strings.TrimSuffix(publicURL, "/") + prefix + c.Token
}

// PendingUpload is a metadata-first apply_commits request awaiting its patch
// uploads. The retry carries only the opaque State.
type PendingUpload struct {
	State         string
	TokenID       string
	Repo          string
	Branch        string
	BaseSHA       string
	AllowNonempty bool
	Commits       []CommitMeta
	Caps          []*Capability
	Expires       time.Time
}

// UploadInstruction tells the harness where to stream one patch.
type UploadInstruction struct {
	PatchIndex int
	URL        string
	ExpiresAt  time.Time
}

// DownloadInstruction tells the harness where to stream generated content.
type DownloadInstruction struct {
	URL       string
	ExpiresAt time.Time
	SHA256    string
	Size      int64
}

// Options configures a Store.
type Options struct {
	// Dir is the broker-owned temp dir for artifacts (outside the scan
	// roots). Empty means a directory under the user cache dir. It must be
	// a dedicated directory: on POSIX the store tightens it to mode 0700
	// (MkdirAll alone would not fix up an existing dir's mode).
	Dir string
	// PublicURL is the base URL clients use to reach the broker, e.g.
	// "http://192.168.56.1:8765". Capability URLs are built from it.
	PublicURL     string
	UploadTTL     time.Duration    // default DefaultUploadTTL
	DownloadTTL   time.Duration    // default DefaultDownloadTTL
	SweepInterval time.Duration    // default DefaultSweepInterval
	Audit         *audit.Logger    // nil disables data-plane audit events
	Now           func() time.Time // tests; nil means time.Now
}

// Store holds capabilities, pending uploads, and the artifact dir.
type Store struct {
	mu             sync.Mutex
	caps           map[string]*Capability
	pending        map[string]*PendingUpload
	dir            string
	publicURL      string
	uploadTTL      time.Duration
	downloadTTL    time.Duration
	audit          *audit.Logger
	now            func() time.Time
	limiter        *ratelimit.Limiter
	invalidLimiter *ratelimit.Limiter
	downloadSem    chan struct{}

	stop chan struct{}
	wg   sync.WaitGroup
}

// NewStore creates the artifact dir and starts the expiry sweeper.
func NewStore(opts Options) (*Store, error) {
	dir := opts.Dir
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("dataplane: user cache dir: %w", err)
		}
		dir = filepath.Join(cache, "git-broker-mcp", "dp")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("dataplane: create artifact dir: %w", err)
	}
	if runtime.GOOS != "windows" {
		// MkdirAll does not change the mode of a directory that already
		// exists (e.g. one created earlier with a looser umask, or a
		// caller-provided Dir). Artifacts hold client patches and file
		// contents, so the dir is explicitly tightened to 0700.
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("dataplane: chmod artifact dir %s to 0700: %w", dir, err)
		}
	}
	// Startup sweep: after a restart no in-memory state references any
	// artifact file, so every leftover ul-*/dl-* file is an orphan from a
	// previous process (crash, kill, or unclean shutdown) and is safe to
	// remove.
	if n, err := sweepOrphanArtifacts(dir); err != nil {
		return nil, fmt.Errorf("dataplane: sweep orphaned artifacts: %w", err)
	} else if n > 0 {
		slog.Warn("dataplane: removed orphaned artifact files from a previous run", "count", n, "dir", dir)
	}
	uploadTTL := opts.UploadTTL
	if uploadTTL <= 0 {
		uploadTTL = DefaultUploadTTL
	}
	downloadTTL := opts.DownloadTTL
	if downloadTTL <= 0 {
		downloadTTL = DefaultDownloadTTL
	}
	sweepInterval := opts.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = DefaultSweepInterval
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	s := &Store{
		caps:           map[string]*Capability{},
		pending:        map[string]*PendingUpload{},
		dir:            dir,
		publicURL:      strings.TrimSuffix(opts.PublicURL, "/"),
		uploadTTL:      uploadTTL,
		downloadTTL:    downloadTTL,
		audit:          opts.Audit,
		now:            now,
		limiter:        ratelimit.New(rateWindow, rateMax),
		invalidLimiter: ratelimit.New(rateWindow, rateInvalidMax),
		downloadSem:    make(chan struct{}, maxConcurrentDownloads),
		stop:           make(chan struct{}),
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-ticker.C:
				s.Sweep()
			}
		}
	}()
	return s, nil
}

// Close stops the sweeper. Artifact files still on disk are removed by the
// next process start's orphan sweep, on use, or on expiry.
func (s *Store) Close() {
	close(s.stop)
	s.wg.Wait()
}

// sweepOrphanArtifacts removes every artifact file (ul-*/dl-*) and every
// dl-* directory (extraction dirs from a crashed archive import) in dir.
// Called at startup, when no live state can reference them. Returns the
// number of entries removed.
func sweepOrphanArtifacts(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "ul-") && !strings.HasPrefix(name, "dl-") {
			continue
		}
		path := filepath.Join(dir, name)
		if e.IsDir() {
			// Only dl-* directories exist (extraction dirs); ul-* entries
			// are always files. RemoveAll handles either.
			if err := os.RemoveAll(path); err != nil {
				return n, err
			}
			n++
			continue
		}
		if err := os.Remove(path); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// SetPublicURL updates the base URL used for capability URLs. Used by tests
// that bind the HTTP server after constructing the store.
func (s *Store) SetPublicURL(u string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publicURL = strings.TrimSuffix(u, "/")
}

// Dir returns the artifact directory (tests).
func (s *Store) Dir() string { return s.dir }

// randomToken returns a 256-bit random hex token.
func randomToken() (string, error) {
	b := make([]byte, capabilityTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("dataplane: random token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// BeginUpload creates a pending request and one single-use upload capability
// per patch. The client streams each patch to its URL, then retries the tool
// call with the returned request state.
func (s *Store) BeginUpload(tokenID, repo, branch, baseSHA string, allowNonempty bool, commits []CommitMeta) (state string, instructions []UploadInstruction, err error) {
	pend := &PendingUpload{
		TokenID:       tokenID,
		Repo:          repo,
		Branch:        branch,
		BaseSHA:       baseSHA,
		AllowNonempty: allowNonempty,
		Commits:       commits,
	}
	metas := make([]PatchMeta, len(commits))
	for i := range commits {
		metas[i] = commits[i].Patch
	}
	return s.beginUpload(tokenID, repo, "apply_commits", pend, metas)
}

// BeginArchiveUpload creates a pending single-artifact upload request for an
// archive operation (e.g. bootstrap_import): one upload capability whose
// declared metadata is the archive's size + sha256. The message and branch
// ride along in the pending request for the retry. The client streams the
// archive to the URL, then retries the tool call with the request state.
func (s *Store) BeginArchiveUpload(tokenID, repo, op, branch, message string, allowNonempty bool, meta PatchMeta) (state string, instr UploadInstruction, err error) {
	pend := &PendingUpload{
		TokenID:       tokenID,
		Repo:          repo,
		Branch:        branch,
		AllowNonempty: allowNonempty,
		Commits:       []CommitMeta{{Message: message, Patch: meta}},
	}
	state, instructions, err := s.beginUpload(tokenID, repo, op, pend, []PatchMeta{meta})
	if err != nil {
		return "", UploadInstruction{}, err
	}
	return state, instructions[0], nil
}

// beginUpload creates the pending request and one upload capability per
// declared artifact, enforcing the aggregate quotas.
func (s *Store) beginUpload(tokenID, repo, op string, pend *PendingUpload, metas []PatchMeta) (state string, instructions []UploadInstruction, err error) {
	state, err = randomToken()
	if err != nil {
		return "", nil, err
	}
	pend.State = state
	pend.Expires = s.now().Add(s.uploadTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Aggregate quotas: bound outstanding pending requests per token and
	// total live capabilities so a client cannot exhaust memory or the
	// artifact dir with metadata-only calls.
	pendingForToken := 0
	for _, p := range s.pending {
		if p.TokenID == tokenID {
			pendingForToken++
		}
	}
	if pendingForToken >= maxPendingPerToken {
		return "", nil, fmt.Errorf("too many outstanding upload requests for this token (%d); complete or let them expire first", pendingForToken)
	}
	capsForToken := 0
	for _, c := range s.caps {
		if c.TokenID == tokenID {
			capsForToken++
		}
	}
	if capsForToken+len(metas) > maxCapsPerToken {
		return "", nil, fmt.Errorf("too many live capabilities for this token (%d of %d); complete or let them expire first", capsForToken, maxCapsPerToken)
	}
	if len(s.caps)+len(metas) > maxTotalCaps {
		return "", nil, fmt.Errorf("data plane capability limit reached (%d); try again shortly", maxTotalCaps)
	}
	for i, meta := range metas {
		tok, err := randomToken()
		if err != nil {
			return "", nil, err
		}
		cap := &Capability{
			Token:        tok,
			Kind:         KindUpload,
			TokenID:      tokenID,
			Repo:         repo,
			Op:           op,
			Expires:      pend.Expires,
			RequestState: state,
			PatchIndex:   i,
			DeclaredSize: meta.Size,
			DeclaredSHA:  strings.ToLower(meta.SHA256),
		}
		s.caps[tok] = cap
		pend.Caps = append(pend.Caps, cap)
		instructions = append(instructions, UploadInstruction{
			PatchIndex: i,
			URL:        cap.URL(s.publicURL),
			ExpiresAt:  cap.Expires,
		})
	}
	s.pending[state] = pend
	return state, instructions, nil
}

// CompleteUpload verifies every uploaded patch for state (presence, size,
// sha256 against the declared metadata), consumes the pending request, and
// returns the stored pending metadata plus the patch bytes in order. Any
// failure invalidates the pending request: the client re-submits metadata
// for fresh upload URLs. The base_sha concurrency guard is intentionally NOT
// checked here — it is checked by the apply loop at retry time.
func (s *Store) CompleteUpload(tokenID, repo, state string) (*PendingUpload, [][]byte, error) {
	s.mu.Lock()
	pend, ok := s.pending[state]
	if !ok || pend.TokenID != tokenID || pend.Repo != repo {
		s.mu.Unlock()
		return nil, nil, fmt.Errorf("unknown request_state (expired, already consumed, or bound to a different token/repo)")
	}
	if s.now().After(pend.Expires) {
		s.mu.Unlock()
		s.invalidatePending(state)
		return nil, nil, fmt.Errorf("request_state expired; re-submit metadata for fresh upload URLs")
	}
	for i, cap := range pend.Caps {
		if !cap.Used || cap.filePath == "" {
			s.mu.Unlock()
			return nil, nil, fmt.Errorf("patch %d has not been uploaded yet", i)
		}
	}
	// Consume the pending request and its capabilities.
	delete(s.pending, state)
	for _, cap := range pend.Caps {
		delete(s.caps, cap.Token)
	}
	s.mu.Unlock()

	patches := make([][]byte, len(pend.Caps))
	for i, cap := range pend.Caps {
		data, err := os.ReadFile(cap.filePath)
		os.Remove(cap.filePath)
		if err != nil {
			return nil, nil, fmt.Errorf("patch %d: read uploaded artifact: %w", i, err)
		}
		sum := sha256.Sum256(data)
		if int64(len(data)) != cap.DeclaredSize || hex.EncodeToString(sum[:]) != cap.DeclaredSHA {
			return nil, nil, fmt.Errorf("patch %d: digest or size mismatch against declared metadata; re-submit for fresh upload URLs", i)
		}
		patches[i] = data
	}
	return pend, patches, nil
}

// CompleteUploadArtifact consumes a single-artifact pending request (e.g. an
// archive upload), verifying the artifact's size and sha256 by streaming the
// file rather than buffering it, and returns the pending metadata plus the
// artifact path. The caller owns the file and must remove it when done. Any
// failure consumes the pending request: the client re-submits metadata for
// fresh upload URLs.
func (s *Store) CompleteUploadArtifact(tokenID, repo, state string) (*PendingUpload, string, error) {
	s.mu.Lock()
	pend, ok := s.pending[state]
	if !ok || pend.TokenID != tokenID || pend.Repo != repo {
		s.mu.Unlock()
		return nil, "", fmt.Errorf("unknown request_state (expired, already consumed, or bound to a different token/repo)")
	}
	if s.now().After(pend.Expires) {
		s.mu.Unlock()
		s.invalidatePending(state)
		return nil, "", fmt.Errorf("request_state expired; re-submit metadata for fresh upload URLs")
	}
	if len(pend.Caps) != 1 {
		s.mu.Unlock()
		return nil, "", fmt.Errorf("request_state is not a single-artifact upload")
	}
	cap := pend.Caps[0]
	if !cap.Used || cap.filePath == "" {
		s.mu.Unlock()
		return nil, "", fmt.Errorf("artifact has not been uploaded yet")
	}
	path := cap.filePath
	declaredSize, declaredSHA := cap.DeclaredSize, cap.DeclaredSHA
	// Consume the pending request and its capabilities.
	delete(s.pending, state)
	for _, c := range pend.Caps {
		delete(s.caps, c.Token)
	}
	s.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		os.Remove(path)
		return nil, "", fmt.Errorf("read uploaded artifact: %w", err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	f.Close()
	if copyErr != nil {
		os.Remove(path)
		return nil, "", fmt.Errorf("read uploaded artifact: %w", copyErr)
	}
	if n != declaredSize || hex.EncodeToString(h.Sum(nil)) != declaredSHA {
		os.Remove(path)
		return nil, "", fmt.Errorf("digest or size mismatch against declared metadata; re-submit for fresh upload URLs")
	}
	return pend, path, nil
}

// BeginDownload stores generated content and returns a single-use download
// capability for it. Content is generated by the caller under the per-repo
// mutex, before this is called.
func (s *Store) BeginDownload(tokenID, repo, op string, content []byte) (*DownloadInstruction, error) {
	tok, err := randomToken()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(content)
	path := filepath.Join(s.dir, "dl-"+tok)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return nil, fmt.Errorf("dataplane: write download artifact: %w", err)
	}
	instr, err := s.finishDownload(tokenID, repo, op, path, int64(len(content)), hex.EncodeToString(sum[:]), tok)
	if err != nil {
		os.Remove(path) // the artifact was written before registration; do not leak it
		return nil, err
	}
	return instr, nil
}

// BeginDownloadFile registers an existing file as a single-use download
// artifact, renaming it to the capability's name. Use for content too large
// to buffer in memory: the caller spools it to a file inside the store's
// artifact dir (e.g. via gitx Executor.GitToFile with a dl-* name, so the
// startup orphan sweep reaps it after a crash), computing size and sha256
// during the write, then registers it here. On any error the caller still
// owns the file at its original path and must remove it.
func (s *Store) BeginDownloadFile(tokenID, repo, op, path string, size int64, sha256hex string) (*DownloadInstruction, error) {
	tok, err := randomToken()
	if err != nil {
		return nil, err
	}
	final := filepath.Join(s.dir, "dl-"+tok)
	if err := os.Rename(path, final); err != nil {
		return nil, fmt.Errorf("dataplane: register download artifact: %w", err)
	}
	instr, err := s.finishDownload(tokenID, repo, op, final, size, sha256hex, tok)
	if err != nil {
		os.Remove(final)
		return nil, err
	}
	return instr, nil
}

// finishDownload registers path (already named dl-<tok>) as a single-use
// download capability: it revokes any earlier unused download for the same
// token+repo+operation (removing its artifact too, so repeated calls cannot
// accumulate artifacts within the TTL) and enforces the aggregate capability
// quota.
func (s *Store) finishDownload(tokenID, repo, op, path string, size int64, sha256hex, tok string) (*DownloadInstruction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var stale []string
	for t, c := range s.caps {
		if c.Kind == KindDownload && !c.Used && c.TokenID == tokenID && c.Repo == repo && c.Op == op {
			delete(s.caps, t)
			if c.filePath != "" {
				stale = append(stale, c.filePath)
			}
		}
	}
	for _, p := range stale {
		os.Remove(p)
	}
	capsForToken := 0
	for _, c := range s.caps {
		if c.TokenID == tokenID {
			capsForToken++
		}
	}
	if capsForToken+1 > maxCapsPerToken {
		return nil, fmt.Errorf("too many live capabilities for this token (%d of %d); complete or let them expire first", capsForToken, maxCapsPerToken)
	}
	if len(s.caps) >= maxTotalCaps {
		return nil, fmt.Errorf("data plane capability limit reached (%d); try again shortly", maxTotalCaps)
	}
	cap := &Capability{
		Token:    tok,
		Kind:     KindDownload,
		TokenID:  tokenID,
		Repo:     repo,
		Op:       op,
		Expires:  s.now().Add(s.downloadTTL),
		filePath: path,
		SHA256:   sha256hex,
		Size:     size,
	}
	s.caps[tok] = cap
	return &DownloadInstruction{
		URL:       cap.URL(s.publicURL),
		ExpiresAt: cap.Expires,
		SHA256:    cap.SHA256,
		Size:      cap.Size,
	}, nil
}

// invalidatePending removes a pending request, its capabilities, and any
// uploaded artifacts. Used on digest mismatch and expiry.
func (s *Store) invalidatePending(state string) {
	s.mu.Lock()
	pend, ok := s.pending[state]
	if ok {
		delete(s.pending, state)
		for _, cap := range pend.Caps {
			delete(s.caps, cap.Token)
		}
	}
	s.mu.Unlock()
	if ok {
		for _, cap := range pend.Caps {
			if cap.filePath != "" {
				os.Remove(cap.filePath)
			}
		}
	}
}

// Sweep removes expired capabilities, pending requests, and their artifacts.
// Exported so tests can trigger it deterministically with a fake clock.
func (s *Store) Sweep() {
	now := s.now()
	var paths []string
	s.mu.Lock()
	for tok, cap := range s.caps {
		if now.After(cap.Expires) {
			delete(s.caps, tok)
			if cap.filePath != "" {
				paths = append(paths, cap.filePath)
			}
		}
	}
	for state, pend := range s.pending {
		if now.After(pend.Expires) {
			delete(s.pending, state)
			for _, cap := range pend.Caps {
				delete(s.caps, cap.Token)
				if cap.filePath != "" {
					paths = append(paths, cap.filePath)
				}
			}
		}
	}
	s.mu.Unlock()
	for _, p := range paths {
		os.Remove(p)
	}
}

// capabilityPrefix returns the logged prefix of a capability token (full
// URLs and tokens are never logged).
func capabilityPrefix(token string) string {
	if len(token) > 8 {
		return token[:8]
	}
	return token
}

// auditLog records a data-plane event if an audit logger is configured.
func (s *Store) auditLog(ev audit.Event) {
	if s.audit != nil {
		s.audit.Log(ev)
	}
}

// extractToken pulls the capability token from the URL path, rejecting
// anything that is not exactly one path segment.
func extractToken(path, prefix string) (string, bool) {
	token := strings.TrimPrefix(path, prefix)
	if token == "" || strings.Contains(token, "/") || token == path {
		return "", false
	}
	return token, true
}

// allowRequest applies the data-plane rate limit to one request and reports
// whether it may proceed. A request carrying a live capability spends its
// token's budget, keyed by client IP+token ID, so one token's flood cannot
// starve another token behind the same IP; every other request spends the
// coarser per-IP budget for invalid requests. The capability claim in the
// handlers revalidates everything under the store lock, so the lookup here
// only picks the budget key. An unparseable path (empty token) simply spends
// the invalid budget.
func (s *Store) allowRequest(r *http.Request, token string, kind Kind) bool {
	ip := ratelimit.ClientIP(r)
	s.mu.Lock()
	c, live := s.caps[token]
	live = live && c.Kind == kind && !c.Used && !s.now().After(c.Expires)
	if kind == KindUpload {
		live = live && !c.InProgress
	}
	limiter := s.invalidLimiter
	key := ip
	if live {
		limiter = s.limiter
		key = ip + "|" + c.TokenID
	}
	s.mu.Unlock()
	return limiter.Allow(key, s.now())
}

// UploadHandler serves PUT /dp/upload/<token>. The capability URL is the
// sole credential (Origin validation is applied by the mounting middleware;
// no bearer auth): the 256-bit single-use token in the path authorizes the
// upload, and the uploaded bytes must match the sha256 declared in the
// authenticated MCP call that minted the capability.
func (s *Store) UploadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, ok := extractToken(r.URL.Path, UploadPath)
	if !s.allowRequest(r, token, KindUpload) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	s.mu.Lock()
	cap, ok := s.caps[token]
	if !ok || cap.Kind != KindUpload || cap.Used || cap.InProgress || s.now().After(cap.Expires) {
		s.mu.Unlock()
		http.Error(w, "upload URL is unknown, expired, or already used", http.StatusNotFound)
		return
	}
	if _, ok := s.pending[cap.RequestState]; !ok {
		s.mu.Unlock()
		http.Error(w, "upload request is no longer pending", http.StatusNotFound)
		return
	}
	// Claim the capability atomically so no second PUT can pass this check
	// while this one streams; the claim is revalidated before the artifact
	// is published below. The claim also extends the capability's expiry
	// (and its pending request's) to maxUploadDuration: the TTL bounds only
	// the window before the transfer STARTS, so a stream already in
	// progress never fails on TTL expiry.
	origCapExpiry := cap.Expires
	var origPendExpiry time.Time
	cap.InProgress = true
	cap.Expires = s.now().Add(maxUploadDuration)
	if pend, ok := s.pending[cap.RequestState]; ok {
		origPendExpiry = pend.Expires
		pend.Expires = s.now().Add(maxUploadDuration)
	}
	s.mu.Unlock()
	// Release the claim on every failure path; the success path consumes
	// the capability instead. The expiry extension is rolled back so a
	// failed transfer does not outlive the original TTL. The pending
	// request's expiry is shared by all of its patch capabilities, so it
	// is restored only when no sibling upload is still streaming.
	claimed := true
	defer func() {
		if claimed {
			s.mu.Lock()
			cap.InProgress = false
			cap.Expires = origCapExpiry
			if pend, ok := s.pending[cap.RequestState]; ok && !origPendExpiry.IsZero() {
				busy := false
				for _, other := range pend.Caps {
					if other.InProgress {
						busy = true
						break
					}
				}
				if !busy {
					pend.Expires = origPendExpiry
				}
			}
			s.mu.Unlock()
		}
	}()

	// Byte cap at the HTTP layer: reject an oversized Content-Length up
	// front, then cap the bytes actually read so chunked encoding cannot
	// bypass the limit.
	if r.ContentLength > cap.DeclaredSize {
		http.Error(w, "body exceeds the declared patch size", http.StatusRequestEntityTooLarge)
		return
	}
	path := filepath.Join(s.dir, "ul-"+cap.Token)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		http.Error(w, "store artifact: "+err.Error(), http.StatusInternalServerError)
		return
	}
	h := sha256.New()
	// Bound the total upload duration so a slow-trickle client cannot hold
	// this goroutine and file descriptor indefinitely.
	type copyResult struct {
		n   int64
		err error
	}
	done := make(chan copyResult, 1)
	go func() {
		n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r.Body, cap.DeclaredSize+1))
		done <- copyResult{n, err}
	}()
	var n int64
	var copyErr error
	select {
	case res := <-done:
		n, copyErr = res.n, res.err
	case <-time.After(maxUploadDuration):
		r.Body.Close() // unblock the reader
		<-done         // wait for the copy goroutine before touching f
		f.Close()
		os.Remove(path)
		http.Error(w, "upload timed out", http.StatusRequestTimeout)
		return
	}
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		os.Remove(path)
		detail := "read body"
		if copyErr != nil {
			detail += ": " + copyErr.Error()
		}
		if closeErr != nil {
			detail += ": close artifact: " + closeErr.Error()
		}
		http.Error(w, detail, http.StatusInternalServerError)
		return
	}
	if n > cap.DeclaredSize {
		os.Remove(path)
		http.Error(w, "body exceeds the declared patch size", http.StatusRequestEntityTooLarge)
		return
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if n != cap.DeclaredSize || gotSHA != cap.DeclaredSHA {
		// Fail fast: digest mismatch invalidates the pending request; the
		// client re-submits metadata for fresh upload URLs.
		os.Remove(path)
		s.invalidatePending(cap.RequestState)
		s.auditLog(audit.Event{
			Token: cap.TokenID, Repo: cap.Repo, Tool: "dp_upload", Status: "error",
			Params: map[string]any{"op": cap.Op, "patch_index": cap.PatchIndex, "capability": capabilityPrefix(cap.Token)},
			Error:  "digest or size mismatch against declared metadata",
		})
		http.Error(w, "digest or size mismatch against declared metadata; re-submit for fresh upload URLs", http.StatusBadRequest)
		return
	}

	// Revalidate under the lock before publishing: the capability may have
	// expired, been consumed, or been invalidated (e.g. by another patch's
	// digest mismatch) while the body streamed.
	s.mu.Lock()
	stillValid := s.caps[token] == cap && !cap.Used && !s.now().After(cap.Expires)
	if stillValid {
		if _, ok := s.pending[cap.RequestState]; !ok {
			stillValid = false
		}
	}
	if !stillValid {
		s.mu.Unlock()
		os.Remove(path)
		http.Error(w, "upload URL expired or was invalidated while streaming; re-submit for fresh upload URLs", http.StatusNotFound)
		return
	}
	cap.Used = true
	cap.InProgress = false
	claimed = false
	cap.filePath = path
	cap.SHA256 = gotSHA
	cap.Size = n
	s.mu.Unlock()
	s.auditLog(audit.Event{
		Token: cap.TokenID, Repo: cap.Repo, Tool: "dp_upload", Status: "ok",
		Params: map[string]any{
			"op": cap.Op, "patch_index": cap.PatchIndex,
			"sha256": gotSHA, "bytes": n, "capability": capabilityPrefix(cap.Token),
		},
	})
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"status":"ok","bytes":`+strconv.FormatInt(n, 10)+`}`)
}

// DownloadHandler serves GET /dp/download/<token>, streaming a generated
// artifact exactly once. The capability URL is the sole credential (Origin
// validation is applied by the mounting middleware; no bearer auth). The
// capability is consumed before the first byte is streamed, so the TTL
// bounds only the window before the download STARTS.
func (s *Store) DownloadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, ok := extractToken(r.URL.Path, DownloadPath)
	if !s.allowRequest(r, token, KindDownload) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	s.mu.Lock()
	cap, ok := s.caps[token]
	if !ok || cap.Kind != KindDownload || cap.Used || s.now().After(cap.Expires) {
		s.mu.Unlock()
		http.Error(w, "download URL is unknown, expired, or already used", http.StatusNotFound)
		return
	}
	// Bound concurrent streams: reject instead of queueing, so a slow
	// reader cannot hold the only slot forever and waiters cannot pile
	// up. The capability is NOT consumed on rejection — the client can
	// retry the same URL once a slot frees.
	select {
	case s.downloadSem <- struct{}{}:
		defer func() { <-s.downloadSem }()
	default:
		s.mu.Unlock()
		http.Error(w, "too many concurrent downloads; retry the same URL shortly", http.StatusTooManyRequests)
		return
	}
	// Single-use: consume before streaming.
	cap.Used = true
	delete(s.caps, token)
	path := cap.filePath
	s.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "artifact unavailable", http.StatusNotFound)
		return
	}
	// Close before removing: on Windows an open file cannot be deleted.
	defer func() {
		f.Close()
		os.Remove(path)
	}()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", `attachment; filename="`+cap.Op+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(cap.Size, 10))
	w.Header().Set("X-Content-SHA256", cap.SHA256)
	// Bound the stream duration so a slow-trickle reader cannot pin the
	// goroutine, file descriptor, and artifact file indefinitely — the
	// download-side mirror of maxUploadDuration. On expiry io.Copy fails
	// and the deferred cleanup above removes the artifact.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(maxDownloadDuration)); err != nil {
		slog.Warn("dataplane: set download write deadline", "error", err)
	}
	n, copyErr := io.Copy(w, f)
	ev := audit.Event{
		Token: cap.TokenID, Repo: cap.Repo, Tool: "dp_download", Status: "ok",
		Params: map[string]any{
			"op": cap.Op, "sha256": cap.SHA256, "bytes": n,
			"capability": capabilityPrefix(cap.Token),
		},
	}
	if copyErr != nil {
		// A disconnected or partial download must not be audited as a
		// clean full-size success.
		ev.Status = "error"
		ev.Error = "stream interrupted: " + copyErr.Error()
	}
	s.auditLog(ev)
}
