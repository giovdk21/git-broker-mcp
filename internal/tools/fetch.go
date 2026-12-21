package tools

import (
	"context"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/giovdk21/git-broker-mcp/internal/gitx"
)

// FetchInput is the input for the fetch tool.
type FetchInput struct {
	repoInput
}

// FetchOutput is the result of the fetch tool.
type FetchOutput struct {
	Throttled         bool   `json:"throttled" jsonschema:"True when the call was answered from cached state because of the fetch throttle"`
	FetchedAt         string `json:"fetched_at,omitempty" jsonschema:"RFC 3339 timestamp of this fetch (or of the last fetch when throttled)"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty" jsonschema:"Seconds until another fetch of this repo is allowed (when throttled)"`
	Message           string `json:"message" jsonschema:"Human-readable summary"`
}

// FetchThrottle rate-limits fetches per repo to protect the forge from
// chatty clients. Throttled calls are answered from cached state (the
// remote-tracking refs as of the last fetch — visible via list_branches).
type FetchThrottle struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[string]time.Time
}

// NewFetchThrottle returns a throttle with the given minimum interval
// between fetches of the same repo.
func NewFetchThrottle(interval time.Duration) *FetchThrottle {
	return &FetchThrottle{interval: interval, last: map[string]time.Time{}}
}

// allow reports whether a fetch of repoID may proceed now, and if not, how
// long to wait and when the last fetch happened.
func (t *FetchThrottle) allow(repoID string) (allowed bool, retryAfter time.Duration, last time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	last = t.last[repoID]
	if last.IsZero() {
		return true, 0, last
	}
	elapsed := time.Since(last)
	if elapsed >= t.interval {
		return true, 0, last
	}
	return false, t.interval - elapsed, last
}

// record marks a successful fetch of repoID at time now.
func (t *FetchThrottle) record(repoID string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last[repoID] = now
}

// fetch runs git fetch origin (remote-tracking refs only — safe at read
// tier) under the per-repo throttle, with the longer fetch timeout.
func fetchTool(d *Deps, tokenID string) mcp.ToolHandlerFor[FetchInput, FetchOutput] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in FetchInput) (*mcp.CallToolResult, FetchOutput, error) {
		var out FetchOutput
		repo, err := d.findRepo(in.Repo)
		if err != nil {
			return nil, out, err
		}
		defer d.lock(repo.ID)()

		// A repo without an origin remote has nothing to fetch: fail with
		// a clear error instead of git's cryptic 'origin does not appear
		// to be a git repository'.
		if repo.Origin == "" {
			return nil, out, &gitx.Error{Code: CodeNoRemote, Message: "repo has no origin remote on the host; fetch is unavailable (add an origin remote to enable sync)"}
		}

		if d.Fetch != nil {
			allowed, retryAfter, last := d.Fetch.allow(repo.ID)
			if !allowed {
				out.Throttled = true
				out.RetryAfterSeconds = int(retryAfter.Seconds()) + 1
				if !last.IsZero() {
					out.FetchedAt = last.UTC().Format(time.RFC3339)
				}
				out.Message = "fetch throttled; remote-tracking refs are as of the last fetch (see list_branches)"
				return nil, out, nil
			}
		}

		// Fetch progress goes to stderr; it is deliberately not returned —
		// it can echo the origin URL, which may embed credentials.
		if _, err := d.gitTimeout(ctx, repo, d.Git.FetchTimeout, "fetch", "origin"); err != nil {
			return nil, out, err
		}
		now := time.Now()
		if d.Fetch != nil {
			d.Fetch.record(repo.ID, now)
		}
		out.FetchedAt = now.UTC().Format(time.RFC3339)
		out.Message = "fetched origin; remote-tracking refs updated"
		return nil, out, nil
	}
}
