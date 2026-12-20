// Package acl implements the per-token permission tiers (read < read+write <
// read+write+merge) and the branch push-rule engine. Push-rule enforcement is
// wired into the write tools in phase 3; the engine itself is complete here.
package acl

import (
	"fmt"
	"sort"
	"strings"

	"github.com/giovdk21/git-broker-mcp/internal/glob"
)

// Tier is a permission level on a repo.
type Tier int

const (
	TierNone Tier = iota
	TierRead
	TierWrite
	TierMerge
)

// ParseTier parses a tier string from the config.
func ParseTier(s string) (Tier, error) {
	switch strings.TrimSpace(s) {
	case "read":
		return TierRead, nil
	case "read+write":
		return TierWrite, nil
	case "read+write+merge":
		return TierMerge, nil
	default:
		return TierNone, fmt.Errorf("invalid tier %q: must be read, read+write, or read+write+merge", s)
	}
}

func (t Tier) String() string {
	switch t {
	case TierRead:
		return "read"
	case TierWrite:
		return "read+write"
	case TierMerge:
		return "read+write+merge"
	default:
		return "none"
	}
}

// Allows reports whether t grants at least the required tier. Requiring
// TierNone is meaningless and always returns false.
func (t Tier) Allows(required Tier) bool {
	return required != TierNone && t >= required
}

// DefaultDenyBranches are protected when a token has no explicit push rules.
var DefaultDenyBranches = []string{"main", "master"}

// PushConfig is the raw (uncompiled) push-rule configuration for a token.
// Defaults apply per field: a nil *PushConfig, or a nil Deny list inside one,
// falls back to DefaultDenyBranches; an explicitly empty Deny list
// (\"deny\": []) protects nothing. Allow defaults to "everything allowed";
// ForcePush defaults to false.
type PushConfig struct {
	Allow     []string
	Deny      []string
	ForcePush bool
}

// PushRules is the compiled push-rule engine for one token.
type PushRules struct {
	Allow     []*glob.Glob
	Deny      []*glob.Glob
	ForcePush bool
}

func compilePush(cfg *PushConfig) (PushRules, error) {
	var r PushRules
	var allow, deny []string
	if cfg != nil {
		r.ForcePush = cfg.ForcePush
		allow = cfg.Allow
		deny = cfg.Deny
	}
	if deny == nil {
		deny = DefaultDenyBranches
	}
	for _, pat := range allow {
		g, err := glob.Compile(pat)
		if err != nil {
			return r, fmt.Errorf("push allow: %w", err)
		}
		r.Allow = append(r.Allow, g)
	}
	for _, pat := range deny {
		g, err := glob.Compile(pat)
		if err != nil {
			return r, fmt.Errorf("push deny: %w", err)
		}
		r.Deny = append(r.Deny, g)
	}
	return r, nil
}

// CheckPush validates pushing branch with the given force flag. Deny rules
// are checked first, then the allow list (if non-empty), then force-push.
func (r PushRules) CheckPush(branch string, force bool) error {
	for _, g := range r.Deny {
		if g.Match(branch) {
			return fmt.Errorf("branch %q is protected by a deny rule", branch)
		}
	}
	if len(r.Allow) > 0 {
		ok := false
		for _, g := range r.Allow {
			if g.Match(branch) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("branch %q does not match any allow rule", branch)
		}
	}
	if force && !r.ForcePush {
		return fmt.Errorf("force-push is not allowed for this token")
	}
	return nil
}

// TokenConfig is the raw per-token ACL configuration.
type TokenConfig struct {
	ID    string
	Repos map[string]string // repo ID -> tier string
	Push  *PushConfig
}

type token struct {
	id    string
	repos map[string]Tier
	push  PushRules
}

// ACL authorizes token IDs against repo IDs and tiers.
type ACL struct {
	tokens map[string]*token
}

// New builds an ACL from raw token configs, parsing tiers and compiling
// branch globs. Config validation should already have caught these errors.
func New(configs []TokenConfig) (*ACL, error) {
	a := &ACL{tokens: make(map[string]*token, len(configs))}
	for _, tc := range configs {
		if tc.ID == "" {
			return nil, fmt.Errorf("token with empty ID")
		}
		if _, dup := a.tokens[tc.ID]; dup {
			return nil, fmt.Errorf("duplicate token ID %q", tc.ID)
		}
		t := &token{id: tc.ID, repos: make(map[string]Tier, len(tc.Repos))}
		for repo, tierStr := range tc.Repos {
			tier, err := ParseTier(tierStr)
			if err != nil {
				return nil, fmt.Errorf("token %q repo %q: %w", tc.ID, repo, err)
			}
			t.repos[repo] = tier
		}
		push, err := compilePush(tc.Push)
		if err != nil {
			return nil, fmt.Errorf("token %q: %w", tc.ID, err)
		}
		t.push = push
		a.tokens[tc.ID] = t
	}
	return a, nil
}

// HasToken reports whether id is a configured token.
func (a *ACL) HasToken(id string) bool {
	_, ok := a.tokens[id]
	return ok
}

// TokenIDs returns the configured token IDs, sorted.
func (a *ACL) TokenIDs() []string {
	ids := make([]string, 0, len(a.tokens))
	for id := range a.tokens {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Tier returns the tier granted to tokenID on repoID (TierNone if the token
// or the repo grant is absent).
func (a *ACL) Tier(tokenID, repoID string) Tier {
	t, ok := a.tokens[tokenID]
	if !ok {
		return TierNone
	}
	return t.repos[repoID]
}

// Authorize reports whether tokenID holds at least the required tier on repoID.
func (a *ACL) Authorize(tokenID, repoID string, required Tier) bool {
	return a.Tier(tokenID, repoID).Allows(required)
}

// CheckPush validates a push of branch by tokenID against the token's push
// rules. Full enforcement in the push tool lands in phase 3.
func (a *ACL) CheckPush(tokenID, branch string, force bool) error {
	t, ok := a.tokens[tokenID]
	if !ok {
		return fmt.Errorf("unknown token %q", tokenID)
	}
	return t.push.CheckPush(branch, force)
}
